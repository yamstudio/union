// Command e2eapp is the fake tenant app for the converge container test, built into a scratch image. It serves HTTP on $APP_SOCKET:
// /health (200 only when its database check passes and APP_FAIL_HEALTH is unset), /version (APP_VERSION), /whoami (its uid), and, run
// as the image's migrate executable, applies "migrations" by authenticating to Postgres over the unix socket and writing a marker.
// Never installed on a host.
package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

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
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if os.Getenv("APP_FAIL_HEALTH") != "" || (os.Getenv("PGHOST") != "" && pgAuth() != nil) {
			w.WriteHeader(500)
			return
		}
	})
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s host=%s proto=%s", os.Getenv("APP_VERSION"), r.Host, r.Header.Get("X-Forwarded-Proto"))
	})
	mux.HandleFunc("/whoami", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, "uid=%d", os.Getuid()) })
	_ = http.Serve(l, mux)
}
