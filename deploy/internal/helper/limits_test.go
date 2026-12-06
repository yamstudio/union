package helper

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"yamstudio.unicorn/deploy/internal/audit"
	"yamstudio.unicorn/deploy/internal/jobs"
)

func TestOldImagesArePrunedKeepingCurrentAndPrevious(t *testing.T) {
	r := newRig(t)
	deployTwice(t, r, nsA, "web-a", "none")
	r.sys.reset()
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v3", "3")); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := r.h.State.Load(nsA)
	names := strings.Fields(r.sys.names())
	var prunes []string
	for _, n := range names {
		if strings.HasPrefix(n, "Prune:") {
			prunes = append(prunes, n)
		}
	}
	// Prune only runs before the load when caps are on; after the switch it always keeps exactly the new current and previous.
	want := "Prune:" + rec.Current + "," + rec.Previous
	if len(prunes) == 0 || prunes[len(prunes)-1] != want {
		t.Fatalf("prunes %v, want last %s", prunes, want)
	}
	if rec.Previous == rec.Current || rec.Previous == "" {
		t.Fatalf("%+v", rec)
	}
}

func TestAFailedDeploymentPrunesNothingAfterwards(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	j := r.put(t, nsA, labels("web-a", "none"), "v2", "2")
	r.sys.fail["Start"] = errors.New("boom")
	r.sys.reset()
	r.run(j)
	if strings.Contains(r.sys.names(), "Prune") {
		t.Fatal("pruned after a failure: " + r.sys.names())
	}
}

func TestStoreAndDataCapsRefuseOnlyTheDeployment(t *testing.T) {
	r := newRig(t)
	r.h.Cfg.StoreCapMiB, r.h.Cfg.DataCapMiB = 10, 20
	if err, seen := r.run(r.put(t, nsA, labels("web-a", "none"), "v1", "1")); err != nil || last(seen) != jobs.Healthy {
		t.Fatalf("%v %v", err, seen)
	}
	before, _, _ := r.h.State.Load(nsA)
	for name, c := range map[string]struct{ store, data int64 }{
		"store full": {10 << 20, 0},
		"data full":  {0, 21 << 20},
	} {
		r.sys.store, r.sys.data = c.store, c.data
		r.sys.reset()
		err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v2"+name[:1], "2"))
		if !errors.Is(err, ErrLimit) {
			t.Errorf("%s: %v", name, err)
		}
		if got := r.sys.names(); strings.Contains(got, "Load") || strings.Contains(got, "Start") || strings.Contains(got, "Migrate") {
			t.Errorf("%s: the deployment went on: %s", name, got)
		}
		after, _, _ := r.h.State.Load(nsA)
		if after.Current != before.Current {
			t.Errorf("%s: record changed", name)
		}
	}
	// just under the caps is fine
	r.sys.store, r.sys.data = 9<<20, 20<<20
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v3", "3")); err != nil {
		t.Fatalf("under the caps: %v", err)
	}
}

func TestUsageErrorRefusesTheDeployment(t *testing.T) {
	r := newRig(t)
	r.h.Cfg.StoreCapMiB = 10
	r.sys.fail["Usage"] = errors.New("walk")
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v1", "1")); err == nil || strings.Contains(r.sys.names(), "Load") {
		t.Fatalf("%v %s", err, r.sys.names())
	}
}

func TestNamespaceCap(t *testing.T) {
	r := newRig(t)
	r.h.Cfg.MaxNamespaces = 1
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	r.sys.reset()
	err, _ := r.run(r.put(t, nsB, labels("budget", "none"), "b1", "1"))
	if !errors.Is(err, ErrLimit) || strings.Contains(r.sys.names(), "EnsureUser") {
		t.Fatalf("%v / %s", err, r.sys.names())
	}
	if l, _ := r.h.State.Labels(); len(l) != 1 {
		t.Fatalf("a label was bound past the cap: %v", l)
	}
	// the namespace that is already bound keeps deploying
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v2", "2")); err != nil {
		t.Fatalf("existing namespace refused: %v", err)
	}
}

func TestEveryStepIsAuditedWithNamespaceStepAndHash(t *testing.T) {
	r := newRig(t)
	var buf bytes.Buffer
	r.h.Log = slog.New(slog.NewTextHandler(&buf, nil))
	j := r.put(t, nsA, labels("web-a", "postgres"), "v1", "s3cr3t-value")
	if err, _ := r.run(j); err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, ln := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if !strings.Contains(ln, "audit=1 event=step ns="+nsA+" job="+j.ID+" step=") || !strings.Contains(ln, " sha256="+j.Request.SHA256+" outcome=ok") {
			t.Errorf("line without namespace, step and hash: %s", ln)
		}
		_, after, _ := strings.Cut(ln, " step=")
		steps = append(steps, strings.Fields(after)[0])
	}
	if got, want := strings.Join(steps, " "), "validate download scan bind user database limits load dump migrate switch record prune"; got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	if strings.Contains(buf.String(), "s3cr3t") {
		t.Fatal("an environment value reached the audit trail")
	}
}

func TestAFailedStepIsAuditedAsFailed(t *testing.T) {
	r := newRig(t)
	var buf bytes.Buffer
	r.h.Log = slog.New(slog.NewTextHandler(&buf, nil))
	r.sys.fail["Dump"] = errors.New("disk full")
	j := r.put(t, nsA, labels("web-a", "postgres"), "v1", "1")
	r.run(j)
	out := buf.String()
	if !strings.Contains(out, "step=dump sha256="+j.Request.SHA256+" outcome=failed") || audit.CountFailures(strings.NewReader(out)) != 1 {
		t.Fatalf("%s", out)
	}
}
