// Package ipc is the channel between the unprivileged deploy parser and the privileged helper: one unix socket, newline-delimited JSON.
// The helper accepts a connection only from the parser's uid, read from the kernel (SO_PEERCRED) before a byte is read; everything it
// then reads is still untrusted and is validated again by the helper itself.
package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/user"
	"strconv"
	"syscall"
	"time"
	"yamstudio.unicorn/deploy/internal/audit"

	"yamstudio.unicorn/deploy/internal/jobs"
	"yamstudio.unicorn/deploy/internal/request"
)

// maxLine bounds one message in either direction (a request body is at most request.MaxBodyBytes).
const maxLine = request.MaxBodyBytes + 1024

// Request is what the parser sends. The namespace is the validated token's object id; the rest is the validated deployment.
type Request struct {
	NS       string             `json:"ns"`
	Deploy   request.Deployment `json:"deploy"`
	Rollback bool               `json:"rollback"`
}

// Message is what the helper sends back: progress lines, then one final line with Done set.
type Message struct {
	State  string `json:"state,omitempty"`
	Reason string `json:"reason,omitempty"`
	Done   bool   `json:"done,omitempty"`
	Failed bool   `json:"failed,omitempty"`
}

// Runner is the helper's job entry (helper.Helper implements it).
type Runner interface {
	Run(ctx context.Context, j jobs.Job, progress func(jobs.State, string)) error
}

// Server listens on a unix socket and runs jobs for the one allowed peer uid.
type Server struct {
	Runner     Runner
	AllowedUID uint32
	Log        *slog.Logger
	JobTimeout time.Duration
	// peerUID is replaceable for tests that cannot connect as another user; nil means the kernel's answer.
	peerUID func(*net.UnixConn) (uint32, error)
}

// Listen creates the socket with mode 0660 owned by root and group (when given), removing a stale one first.
func Listen(path, group string) (*net.UnixListener, error) {
	_ = os.Remove(path)
	old := syscall.Umask(0o117)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if group != "" {
		g, err := user.LookupGroup(group)
		if err != nil {
			l.Close()
			return nil, err
		}
		gid, _ := strconv.Atoi(g.Gid)
		if err := os.Chown(path, 0, gid); err != nil {
			l.Close()
			return nil, err
		}
	}
	return l, nil
}

func kernelPeerUID(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, serr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if serr != nil {
		return 0, serr
	}
	return cred.Uid, nil
}

// Serve accepts until the listener closes. ctx is the base context of every job: a dropped connection does not cancel a job.
func (s *Server) Serve(ctx context.Context, l *net.UnixListener) error {
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go s.handle(ctx, c)
	}
}

func (s *Server) handle(ctx context.Context, c *net.UnixConn) {
	defer c.Close()
	peer := s.peerUID
	if peer == nil {
		peer = kernelPeerUID
	}
	uid, err := peer(c)
	if err != nil || uid != s.AllowedUID {
		audit.Log(s.Log, audit.Entry{Event: audit.Connection, Outcome: audit.Refused, Detail: "peer_uid=" + strconv.FormatUint(uint64(uid), 10)}) // before reading anything
		return
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := readLine(bufio.NewReaderSize(c, maxLine+1))
	if err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	var req Request
	dec := json.NewDecoder(bytesReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		send(c, Message{Done: true, Failed: true})
		return
	}
	enc := json.NewEncoder(c)
	timeout := s.JobTimeout
	if timeout == 0 {
		timeout = 15 * time.Minute
	}
	jctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	j := jobs.Job{NS: req.NS, Request: req.Deploy, Rollback: req.Rollback}
	var panicked bool
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				audit.Log(s.Log, audit.Entry{Event: audit.Panic, NS: req.NS, Outcome: audit.Failed})
			}
		}()
		runErr := s.Runner.Run(jctx, j, func(st jobs.State, reason string) { _ = enc.Encode(Message{State: string(st), Reason: reason}) })
		if runErr != nil {
			audit.Log(s.Log, audit.Entry{Event: audit.Job, NS: req.NS, SHA256: req.Deploy.SHA256, Outcome: audit.Failed, Detail: runErr.Error()})
		}
		_ = enc.Encode(Message{Done: true, Failed: runErr != nil})
	}()
	if panicked {
		_ = enc.Encode(Message{Done: true, Failed: true})
	}
}

func send(c net.Conn, m Message) { _ = json.NewEncoder(c).Encode(m) }

func readLine(r *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
		if len(out) > maxLine {
			return nil, errors.New("line too long")
		}
		if !isPrefix {
			return out, nil
		}
	}
}

// Client is the parser's side. It implements api.Helper.
type Client struct {
	Path string
}

// ErrFailed is returned when the helper reports a failed job.
var ErrFailed = errors.New("helper reported failure")

// Run sends the job and relays progress until the helper's final message. Detail of a failure stays in the helper's own log.
func (cl *Client) Run(ctx context.Context, j jobs.Job, progress func(jobs.State, string)) error {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", cl.Path)
	if err != nil {
		return fmt.Errorf("helper unreachable")
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	b, err := json.Marshal(Request{NS: j.NS, Deploy: j.Request, Rollback: j.Rollback})
	if err != nil {
		return err
	}
	if _, err := c.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("helper unreachable")
	}
	r := bufio.NewReaderSize(c, maxLine+1)
	for {
		line, err := readLine(r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("helper closed the connection")
			}
			return fmt.Errorf("helper read: %w", err)
		}
		var m Message
		if err := json.Unmarshal(line, &m); err != nil {
			return errors.New("helper sent garbage")
		}
		if m.Done {
			if m.Failed {
				return ErrFailed
			}
			return nil
		}
		if st := jobs.State(m.State); st.Valid() {
			progress(st, m.Reason)
		}
	}
}
