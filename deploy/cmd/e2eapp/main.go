// Command e2eapp is the fake tenant app for the converge container test, built into a scratch image. It serves HTTP on $APP_SOCKET:
// /health (200 only when its database check passes and APP_FAIL_HEALTH is unset), /version (APP_VERSION), /whoami (its uid), and, run
// as the image's migrate executable, applies "migrations" by authenticating to Postgres over the unix socket and writing a marker.
// For the connection caps, /dial opens many outgoing connections, and `sink ADDR` is the far end that echoes them. With
// APP_STOP_DELAY set to a number of seconds it takes that long to stop and then writes a marker. /azure reads the federated token file
// the platform mounts (it decodes the claims without checking them, and tries to write beside the file). Never installed on a host.
package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// sink echoes every TCP connection and UDP datagram sent to addr, and keeps connections open until the other end closes them.
func sink(addr string) error {
	u, err := net.ListenPacket("udp", addr)
	if err != nil {
		return err
	}
	go func() {
		b := make([]byte, 64)
		for {
			n, from, err := u.ReadFrom(b)
			if err != nil {
				return
			}
			_, _ = u.WriteTo(b[:n], from)
		}
	}()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go func() { _, _ = io.Copy(c, c); c.Close() }()
	}
}

// echo reports whether one byte makes the round trip: a connection that merely looked open does not count.
func echo(c net.Conn) bool {
	_ = c.SetDeadline(time.Now().Add(time.Second))
	if _, err := c.Write([]byte{'x'}); err != nil {
		return false
	}
	_, err := io.ReadFull(c, make([]byte, 1))
	return err == nil
}

// dial opens n connections one after another, keeping each, and reports how many worked and how many of those still work at the end.
func dial(network, addr string, n int) (opened, alive int) {
	var held []net.Conn
	defer func() {
		for _, c := range held {
			c.Close()
		}
	}()
	for range n {
		c, err := net.DialTimeout(network, addr, time.Second)
		if err != nil {
			continue
		}
		if !echo(c) {
			c.Close()
			continue
		}
		held = append(held, c)
	}
	for _, c := range held {
		if echo(c) {
			alive++
		}
	}
	return len(held), alive
}

// pgAuth sends a protocol 3.0 startup message and reports whether the server answered AuthenticationOk: with peer authentication
// that is the proof the kernel's peer uid matches the role.
func pgAuth() error {
	host, user, db := os.Getenv("PGHOST"), os.Getenv("PGUSER"), os.Getenv("PGDATABASE")
	c, err := net.Dial("unix", filepath.Join(host, ".s.PGSQL.5432"))
	if err != nil {
		return err
	}
	defer c.Close()
	body := []byte{0, 3, 0, 0}
	for _, kv := range [][2]string{{"user", user}, {"database", db}} {
		body = append(body, kv[0]...)
		body = append(body, 0)
		body = append(body, kv[1]...)
		body = append(body, 0)
	}
	body = append(body, 0)
	msg := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint32(msg, uint32(4+len(body)))
	if _, err := c.Write(append(msg, body...)); err != nil {
		return err
	}
	hdr := make([]byte, 9)
	if _, err := c.Read(hdr); err != nil {
		return err
	}
	if hdr[0] != 'R' || binary.BigEndian.Uint32(hdr[5:9]) != 0 {
		return fmt.Errorf("postgres refused")
	}
	return nil
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "sink" {
		fmt.Fprintln(os.Stderr, sink(os.Args[2]))
		os.Exit(1)
	}
	if strings.HasSuffix(os.Args[0], "migrate") {
		if err := pgAuth(); err != nil {
			fmt.Fprintln(os.Stderr, "migrate:", err)
			os.Exit(1)
		}
		if os.Getenv("APP_FAIL_MIGRATE") != "" {
			fmt.Fprintln(os.Stderr, "migrate: asked to fail")
			os.Exit(1)
		}
		if err := os.WriteFile(filepath.Join(os.Getenv("APP_DATA"), "migrated-"+os.Getenv("APP_VERSION")), nil, 0o660); err != nil {
			fmt.Fprintln(os.Stderr, "migrate:", err)
			os.Exit(1)
		}
		return
	}
	sock := os.Getenv("APP_SOCKET")
	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if secs, err := strconv.Atoi(os.Getenv("APP_STOP_DELAY")); err == nil {
		term := make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
		go func() {
			<-term
			time.Sleep(time.Duration(secs) * time.Second)
			_ = os.WriteFile(filepath.Join(os.Getenv("APP_DATA"), "stopped-cleanly"), nil, 0o660)
			os.Exit(0)
		}()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/dial", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		n, _ := strconv.Atoi(q.Get("n"))
		opened, alive := dial(q.Get("net"), q.Get("addr"), n)
		fmt.Fprintf(w, "opened=%d alive=%d", opened, alive)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if os.Getenv("APP_FAIL_HEALTH") != "" || (os.Getenv("PGHOST") != "" && pgAuth() != nil) {
			w.WriteHeader(500)
			return
		}
	})
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s host=%s proto=%s", os.Getenv("APP_VERSION"), r.Host, r.Header.Get("X-Forwarded-Proto"))
	})
	mux.HandleFunc("/azure", func(w http.ResponseWriter, r *http.Request) {
		path := os.Getenv("AZURE_FEDERATED_TOKEN_FILE")
		if path == "" {
			fmt.Fprint(w, "no token file")
			return
		}
		b, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(w, "unreadable: %v", err)
			return
		}
		parts := strings.Split(strings.TrimSpace(string(b)), ".")
		if len(parts) != 3 {
			fmt.Fprint(w, "malformed")
			return
		}
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		var c map[string]any
		if err != nil || json.Unmarshal(raw, &c) != nil {
			fmt.Fprint(w, "malformed claims")
			return
		}
		write := "denied"
		if f, err := os.Create(filepath.Join(filepath.Dir(path), "mine")); err == nil {
			f.Close()
			write = "allowed"
		}
		fmt.Fprintf(w, "sub=%v iss=%v aud=%v write=%s", c["sub"], c["iss"], c["aud"], write)
	})
	mux.HandleFunc("/whoami", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, "uid=%d", os.Getuid()) })
	_ = http.Serve(l, mux)
}
