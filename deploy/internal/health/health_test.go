package health

import (
	"context"
	"errors"
	"fmt"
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

func TestRebootRequired(t *testing.T) {
	now := time.Now()
	p := filepath.Join(t.TempDir(), "reboot-required")
	chk := RebootRequired("reboot", p, func() time.Time { return now }, 72*time.Hour)
	if r := chk(context.Background()); !r.OK || r.Fatal {
		t.Errorf("nothing pending: %+v", r)
	}
	os.WriteFile(p, nil, 0o644)
	os.Chtimes(p, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	if r := chk(context.Background()); !r.OK || r.Fatal {
		t.Errorf("a recent pending reboot is the night window's job: %+v", r)
	}
	os.Chtimes(p, now.Add(-80*time.Hour), now.Add(-80*time.Hour))
	if r := chk(context.Background()); r.OK || r.Fatal {
		t.Errorf("an overdue reboot must show, never as fatal: %+v", r)
	}
}

func TestConvergeVerified(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	p := filepath.Join(t.TempDir(), "v")
	chk := ConvergeVerified("verify", p, func() time.Time { return now }, 45*24*time.Hour)
	if r := chk(context.Background()); r.OK || r.Fatal {
		t.Errorf("never verified: %+v", r)
	}
	write := func(s string) { os.WriteFile(p, []byte(s), 0o644) }
	for body, wantOK := range map[string]bool{
		"1999990000 ok\n":                       true,
		"1999990000 failed\n":                   false,
		"1990000000 ok\n":                       false, // 115 days old
		"garbage\n":                             false,
		"abc ok\n":                              false,
		"0 ok\n":                                false,
		"1999990000 ok extra\n":                 false,
		"1999990000\n":                          false,
		fmt.Sprintf("%d ok\n", now.Unix()+9999): true, // clock skew into the future is not a failure
	} {
		write(body)
		if r := chk(context.Background()); r.OK != wantOK || r.Fatal {
			t.Errorf("%q: %+v", body, r)
		}
	}
}

func TestFailureBurst(t *testing.T) {
	count := func(n int, err error) func(context.Context) (int, error) {
		return func(context.Context) (int, error) { return n, err }
	}
	for _, c := range []struct {
		n    int
		err  error
		want bool
	}{{0, nil, true}, {9, nil, true}, {10, nil, false}, {500, nil, false}, {0, errors.New("x"), false}} {
		if r := FailureBurst("burst", count(c.n, c.err), 10)(context.Background()); r.OK != c.want || r.Fatal {
			t.Errorf("%d %v: %+v", c.n, c.err, r)
		}
	}
}

func TestQuotaHoldsAtTheCapAndReleasesWithHysteresis(t *testing.T) {
	var size int64
	var holds []bool
	c := Quota("db", func(context.Context) (int64, error) { return size, nil }, 100, 0.9, func(_ context.Context, h bool) error { holds = append(holds, h); return nil })
	for _, tc := range []struct {
		size  int64
		ok    bool
		holds string
	}{{50, true, "[false]"}, {95, true, "[false]"}, {100, false, "[false true]"}, {150, false, "[false true true]"}, {95, true, "[false true true]"}, {89, true, "[false true true false]"}} {
		size = tc.size
		r := c(context.Background())
		if r.OK != tc.ok || r.Fatal || fmt.Sprint(holds) != tc.holds {
			t.Fatalf("size %d: %+v holds %v", tc.size, r, holds)
		}
	}
}

func TestQuotaReportsAFailedHoldAndAFailedMeasure(t *testing.T) {
	c := Quota("db", func(context.Context) (int64, error) { return 200, nil }, 100, 0.9, func(context.Context, bool) error { return errors.New("no") })
	if r := c(context.Background()); r.OK || r.Fatal {
		t.Fatalf("%+v", r)
	}
	c = Quota("db", func(context.Context) (int64, error) { return 0, errors.New("no") }, 100, 0.9, nil)
	if r := c(context.Background()); r.OK || r.Fatal {
		t.Fatalf("%+v", r)
	}
}

func TestHeadroomReportsFromTheWarningLineAndIsNeverFatal(t *testing.T) {
	var size int64
	var fail error
	c := Headroom("image store web-a", func(context.Context) (int64, error) { return size, fail }, 100, 0.8)
	for _, tc := range []struct {
		size int64
		ok   bool
	}{{0, true}, {79, true}, {80, false}, {100, false}, {150, false}} {
		size = tc.size
		if r := c(context.Background()); r.OK != tc.ok || r.Fatal {
			t.Fatalf("size %d: %+v", tc.size, r)
		}
	}
	size, fail = 0, errors.New("walk")
	if r := c(context.Background()); r.OK || r.Fatal {
		t.Fatalf("a failed measure: %+v", r)
	}
}
