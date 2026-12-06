package audit

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

const (
	ns  = "12345678-1234-1234-1234-1234567890ab"
	sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func logTo(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{ReplaceAttr: func(g []string, a slog.Attr) slog.Attr {
		if len(g) == 0 && (a.Key == slog.TimeKey || a.Key == slog.LevelKey || a.Key == slog.MessageKey) {
			return slog.Attr{}
		}
		return a
	}}))
}

func TestEveryLineCarriesTheSameKeysInTheSameOrder(t *testing.T) {
	var b bytes.Buffer
	l := logTo(&b)
	Log(l, Entry{Event: Step, NS: ns, Job: "j-1", Step: "load", SHA256: sha, Outcome: OK})
	Log(l, Entry{Event: AuthRefused, Outcome: Refused, Reason: "expired"})
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	if lines[0] != "audit=1 event=step ns="+ns+" job=j-1 step=load sha256="+sha+" outcome=ok" {
		t.Fatalf("%q", lines[0])
	}
	if lines[1] != "audit=1 event=auth-refused ns=- job=- step=- sha256=- outcome=refused reason=expired" {
		t.Fatalf("%q", lines[1])
	}
}

func TestNothingACallerSendsCanForgeAKeyOrALine(t *testing.T) {
	var b bytes.Buffer
	Log(logTo(&b), Entry{Event: "x outcome=ok", NS: ns + " outcome=ok", Job: "a b", Step: "load\naudit=1", SHA256: "zz", Outcome: Failed,
		Reason: "r outcome=ok", Detail: "boom\naudit=1 event=job outcome=ok " + strings.Repeat("x", 1000)})
	out := b.String()
	if strings.Count(out, "\n") != 1 {
		t.Fatalf("one entry must be one line: %q", out)
	}
	// the forged "outcome=ok" and "audit=1" inside the detail change nothing: this is one failure
	if got := CountFailures(strings.NewReader(out)); got != 1 {
		t.Fatalf("counted %d in %q", got, out)
	}
	for _, bad := range []string{"event=x", "job=a", "sha256=zz", "reason=r"} {
		if strings.Contains(out, bad) {
			t.Errorf("unvalidated value written: %s in %q", bad, out)
		}
	}
	if len(out) > 700 {
		t.Errorf("detail not truncated: %d bytes", len(out))
	}
}

func TestCountFailures(t *testing.T) {
	var b bytes.Buffer
	l := logTo(&b)
	Log(l, Entry{Event: Job, NS: ns, Outcome: OK})
	Log(l, Entry{Event: Job, NS: ns, Outcome: Failed})
	Log(l, Entry{Event: AuthRefused, Outcome: Refused})
	Log(l, Entry{Event: Job, NS: ns, Outcome: RolledBack})
	Log(l, Entry{Event: Job, NS: ns, Outcome: OK, Detail: "x outcome=failed audit=1 event=job outcome=failed"})
	b.WriteString("time=2026 level=INFO msg=job audit=1 event=job ns=- job=- step=- sha256=- outcome=failed\n")
	b.WriteString("unrelated outcome=failed\n")
	b.WriteString("msg=\"detail mentions audit=1 outcome=failed\" other=1\n")
	if n := CountFailures(&b); n != 3 {
		t.Fatalf("got %d", n)
	}
}

func TestNilLoggerIsANoOp(t *testing.T) { Log(nil, Entry{Event: Job}) }
