package ipc

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yamstudio.unicorn/deploy/internal/jobs"
	"yamstudio.unicorn/deploy/internal/request"
)

type fakeRunner struct {
	got   atomic.Value
	calls atomic.Int32
	fn    func(j jobs.Job, p func(jobs.State, string)) error
}

func (f *fakeRunner) Run(_ context.Context, j jobs.Job, p func(jobs.State, string)) error {
	f.calls.Add(1)
	f.got.Store(j)
	return f.fn(j, p)
}

func start(t *testing.T, r Runner, allowed uint32, peer func(*net.UnixConn) (uint32, error)) string {
	t.Helper()
	dir, _ := os.MkdirTemp("", "ipc")
	t.Cleanup(func() { os.RemoveAll(dir) })
	p := filepath.Join(dir, "h.sock")
	l, err := Listen(p, "")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Runner: r, AllowedUID: allowed, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), peerUID: peer}
	go s.Serve(context.Background(), l)
	t.Cleanup(func() { l.Close() })
	return p
}

const ns = "12345678-1234-1234-1234-1234567890ab"

func job() jobs.Job {
	return jobs.Job{NS: ns, Request: request.Deployment{Blob: ns + "/a-" + strings.Repeat("a", 64) + ".tar.gz", SHA256: strings.Repeat("a", 64), Env: map[string]string{"APP_X": "1"}}}
}

func TestRoundTripRelaysProgressAndTheJob(t *testing.T) {
	r := &fakeRunner{fn: func(j jobs.Job, p func(jobs.State, string)) error {
		p(jobs.Loading, "")
		p(jobs.Healthy, "ok")
		return nil
	}}
	p := start(t, r, uint32(os.Getuid()), nil)
	var seen []string
	if err := (&Client{Path: p}).Run(context.Background(), job(), func(s jobs.State, reason string) { seen = append(seen, string(s)+":"+reason) }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(seen, ",") != "loading:,healthy:ok" {
		t.Fatalf("progress %v", seen)
	}
	got := r.got.Load().(jobs.Job)
	if got.NS != ns || got.Request.Env["APP_X"] != "1" || got.Rollback {
		t.Fatalf("job %+v", got)
	}
}

func TestRollbackAndFailureArePropagated(t *testing.T) {
	r := &fakeRunner{fn: func(j jobs.Job, p func(jobs.State, string)) error { return errors.New("secret detail") }}
	p := start(t, r, uint32(os.Getuid()), nil)
	j := job()
	j.Rollback = true
	err := (&Client{Path: p}).Run(context.Background(), j, func(jobs.State, string) {})
	if !errors.Is(err, ErrFailed) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err %v", err)
	}
	if !r.got.Load().(jobs.Job).Rollback {
		t.Fatal("rollback flag lost")
	}
}

func TestAPeerWithTheWrongUIDIsClosedBeforeAnythingIsRead(t *testing.T) {
	r := &fakeRunner{fn: func(jobs.Job, func(jobs.State, string)) error { return nil }}
	p := start(t, r, uint32(os.Getuid()), func(*net.UnixConn) (uint32, error) { return uint32(os.Getuid()) + 1, nil })
	err := (&Client{Path: p}).Run(context.Background(), job(), func(jobs.State, string) {})
	if err == nil {
		t.Fatal("served a stranger")
	}
	time.Sleep(50 * time.Millisecond)
	if r.calls.Load() != 0 {
		t.Fatal("ran a job for the wrong peer")
	}
	// A failing credential lookup is a refusal too.
	p = start(t, r, uint32(os.Getuid()), func(*net.UnixConn) (uint32, error) { return 0, errors.New("no cred") })
	if (&Client{Path: p}).Run(context.Background(), job(), func(jobs.State, string) {}) == nil || r.calls.Load() != 0 {
		t.Fatal("served without a credential")
	}
}

func TestMalformedOversizedAndUnknownInputRunNothing(t *testing.T) {
	r := &fakeRunner{fn: func(jobs.Job, func(jobs.State, string)) error { return nil }}
	p := start(t, r, uint32(os.Getuid()), nil)
	for name, in := range map[string]string{
		"garbage":       "not json\n",
		"unknown field": `{"ns":"` + ns + `","deploy":{},"root":true}` + "\n",
		"trailing":      `{"ns":"` + ns + `"} {"ns":"x"}` + "\n",
		"oversized":     strings.Repeat("a", maxLine+10) + "\n",
		"empty":         "\n",
	} {
		c, err := net.Dial("unix", p)
		if err != nil {
			t.Fatal(err)
		}
		c.Write([]byte(in))
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		b, _ := io.ReadAll(c)
		c.Close()
		if strings.Contains(string(b), `"done":true`) && !strings.Contains(string(b), `"failed":true`) {
			t.Errorf("%s: reported success: %s", name, b)
		}
	}
	if r.calls.Load() != 0 {
		t.Fatalf("a malformed request ran a job")
	}
}

func TestAPanickingRunnerEndsAsAFailure(t *testing.T) {
	r := &fakeRunner{fn: func(jobs.Job, func(jobs.State, string)) error { panic("boom") }}
	p := start(t, r, uint32(os.Getuid()), nil)
	if err := (&Client{Path: p}).Run(context.Background(), job(), func(jobs.State, string) {}); !errors.Is(err, ErrFailed) {
		t.Fatalf("err %v", err)
	}
}

func TestClientWithoutHelperAndUnknownStates(t *testing.T) {
	if err := (&Client{Path: "/nonexistent/h.sock"}).Run(context.Background(), job(), func(jobs.State, string) {}); err == nil {
		t.Fatal("no helper, no error")
	}
	r := &fakeRunner{fn: func(j jobs.Job, p func(jobs.State, string)) error {
		p("root-shell", "x")
		p(jobs.Healthy, "")
		return nil
	}}
	p := start(t, r, uint32(os.Getuid()), nil)
	var seen []string
	(&Client{Path: p}).Run(context.Background(), job(), func(s jobs.State, _ string) { seen = append(seen, string(s)) })
	if strings.Join(seen, ",") != "healthy" {
		t.Fatalf("an unknown state was relayed: %v", seen)
	}
}

func TestTheSocketIsNotWorldAccessible(t *testing.T) {
	r := &fakeRunner{fn: func(jobs.Job, func(jobs.State, string)) error { return nil }}
	p := start(t, r, 0, nil)
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm()&0o007 != 0 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
}

type statusRunner struct {
	fakeRunner
	st  jobs.Status
	err error
}

func (s *statusRunner) Status(_ context.Context, n string) (jobs.Status, error) {
	if n != ns {
		return jobs.Status{}, nil
	}
	return s.st, s.err
}

func TestStatusRoundTripAndRefusals(t *testing.T) {
	r := &statusRunner{st: jobs.Status{Current: &jobs.Version{SHA256: strings.Repeat("a", 64)}, Running: true}}
	p := start(t, r, uint32(os.Getuid()), nil)
	got, err := (&Client{Path: p}).Status(context.Background(), ns)
	if err != nil || got.Current == nil || got.Current.SHA256 != strings.Repeat("a", 64) || !got.Running {
		t.Fatalf("%+v %v", got, err)
	}
	r.err = errors.New("secret detail")
	if _, err := (&Client{Path: p}).Status(context.Background(), ns); !errors.Is(err, ErrFailed) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("%v", err)
	}
	// A runner that cannot answer a status question refuses it rather than running it as a job.
	plain := &fakeRunner{fn: func(jobs.Job, func(jobs.State, string)) error { return nil }}
	p = start(t, plain, uint32(os.Getuid()), nil)
	if _, err := (&Client{Path: p}).Status(context.Background(), ns); err == nil || plain.calls.Load() != 0 {
		t.Fatalf("status ran as a job: %v", err)
	}
}

func TestJobOutputIsRelayedAndCleaned(t *testing.T) {
	var got []string
	// The helper side logs through its context; the client side hands it to the caller's sink, cleaned again.
	rr := &logRunner{text: "line one\x1b[0m\nline two"}
	p := start(t, rr, uint32(os.Getuid()), nil)
	ctx := jobs.WithLog(context.Background(), func(s string) { got = append(got, s) })
	if err := (&Client{Path: p}).Run(ctx, job(), func(jobs.State, string) {}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "line one?[0m\nline two" {
		t.Fatalf("%q", got)
	}
}

type logRunner struct{ text string }

func (l *logRunner) Run(ctx context.Context, j jobs.Job, p func(jobs.State, string)) error {
	jobs.Log(ctx, l.text)
	return nil
}
