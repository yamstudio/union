package health

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunIsUnhealthyOnlyForFatalFailures(t *testing.T) {
	ok := func(context.Context) Result { return Result{Name: "a", OK: true, Fatal: true} }
	soft := func(context.Context) Result { return Result{Name: "b", OK: false} }
	hard := func(context.Context) Result { return Result{Name: "c", OK: false, Fatal: true} }
	if h, _ := Run(context.Background(), []Check{ok, soft}); !h {
		t.Error("a degraded app made the host unhealthy")
	}
	if h, _ := Run(context.Background(), []Check{ok, soft, hard}); h {
		t.Error("a fatal failure was ignored")
	}
	if h, _ := Run(context.Background(), nil); !h {
		t.Error("no checks must be healthy")
	}
}

func TestWriteAndReader(t *testing.T) {
	p := filepath.Join(t.TempDir(), "health")
	now := time.Now()
	r := &Reader{Path: p, MaxAge: 10 * time.Minute, Now: func() time.Time { return now }}
	if r.Healthy() {
		t.Error("missing file is healthy")
	}
	if err := Write(p, true); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o644 {
		t.Errorf("mode %v", fi.Mode())
	}
	if !r.Healthy() {
		t.Error("ok file not healthy")
	}
	now = now.Add(11 * time.Minute)
	if r.Healthy() {
		t.Error("a stale file counts as healthy")
	}
	now = time.Now()
	Write(p, false)
	if r.Healthy() {
		t.Error("unhealthy file counts as healthy")
	}
	os.WriteFile(p, []byte("ok please\n"), 0o644)
	if r.Healthy() {
		t.Error("only the exact word ok counts")
	}
}

func TestChecks(t *testing.T) {
	stat := func(free, total uint64) func(string) (uint64, uint64, error) {
		return func(string) (uint64, uint64, error) { return free, total, nil }
	}
	if r := FreeSpace("d", "/", 10, stat(5, 100))(context.Background()); r.OK || !r.Fatal {
		t.Errorf("full disk: %+v", r)
	}
	if r := FreeSpace("d", "/", 10, stat(50, 100))(context.Background()); !r.OK {
		t.Errorf("free disk: %+v", r)
	}
	if r := FreeSpace("d", "/", 10, func(string) (uint64, uint64, error) { return 0, 0, errors.New("x") })(context.Background()); r.OK {
		t.Error("stat error passed")
	}
	if r := FreeSpace("d", "/", 10, stat(0, 0))(context.Background()); r.OK || !r.Fatal || r.Detail != "cannot stat" {
		t.Errorf("a filesystem reporting no size: %+v", r)
	}
	if r := CertDays("c", func() (int, error) { return 3, nil }, 7)(context.Background()); r.OK {
		t.Error("expiring cert passed")
	}
	if r := CertDays("c", func() (int, error) { return 0, errors.New("x") }, 7)(context.Background()); r.OK {
		t.Error("missing cert passed")
	}
	if r := Command("pg", true, func(context.Context) error { return errors.New("down") })(context.Background()); r.OK {
		t.Error("failed command passed")
	}
}

func TestAppCheckIsNeverFatalAndFollowsStatus(t *testing.T) {
	dir, _ := os.MkdirTemp("", "h")
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "a.sock")
	l, _ := net.Listen("unix", sock)
	status := 200
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
	defer l.Close()
	if r := App("x", sock, "/health", "x.example.com")(context.Background()); !r.OK || r.Fatal {
		t.Errorf("%+v", r)
	}
	status = 302
	if r := App("x", sock, "/health", "x.example.com")(context.Background()); r.OK || r.Fatal {
		t.Errorf("redirect: %+v", r)
	}
	if r := App("x", filepath.Join(dir, "none"), "/health", "h")(context.Background()); r.OK || r.Fatal {
		t.Errorf("missing socket: %+v", r)
	}
}
