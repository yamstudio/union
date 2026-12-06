package helper

import (
	"context"
	"errors"
	"strings"
	"testing"

	"yamstudio.unicorn/deploy/internal/jobs"
)

func deployTwice(t *testing.T, r *rig, ns, label, db string) (cur, prev string) {
	t.Helper()
	if err, _ := r.run(r.put(t, ns, labels(label, db), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	prev = r.sys.cur
	if err, seen := r.run(r.put(t, ns, labels(label, db), "v2", "2")); err != nil || last(seen) != jobs.Healthy {
		t.Fatalf("%v %v", err, seen)
	}
	return r.sys.cur, prev
}

func TestRecordKeepsTheArchiveOfCurrentAndPrevious(t *testing.T) {
	r := newRig(t)
	j1 := r.put(t, nsA, labels("tasks", "none"), "v1", "1")
	j2 := r.put(t, nsA, labels("tasks", "none"), "v2", "2")
	for _, j := range []jobs.Job{j1, j2} {
		if err, _ := r.run(j); err != nil {
			t.Fatal(err)
		}
	}
	rec, _, _ := r.h.State.Load(nsA)
	if rec.CurBlob != j2.Request.Blob || rec.CurSHA != j2.Request.SHA256 || rec.PrevBlob != j1.Request.Blob || rec.PrevSHA != j1.Request.SHA256 {
		t.Fatalf("%+v", rec)
	}
	// a rollback swaps them with the images
	if err, _ := r.run(jobs.Job{ID: "rb", NS: nsA, Rollback: true}); err != nil {
		t.Fatal(err)
	}
	rec, _, _ = r.h.State.Load(nsA)
	if rec.CurBlob != j1.Request.Blob || rec.PrevBlob != j2.Request.Blob || rec.CurSHA != j1.Request.SHA256 || rec.PrevSHA != j2.Request.SHA256 {
		t.Fatalf("after rollback: %+v", rec)
	}
}

func TestReconcileAfterARebuildBringsEverythingBack(t *testing.T) {
	r := newRig(t)
	cur, prev := deployTwice(t, r, nsA, "tasks", "postgres")
	if err, _ := r.run(r.put(t, nsB, labels("budget", "none"), "b1", "9")); err != nil {
		t.Fatal(err)
	}
	budget := r.sys.cur
	r.sys.wipe()
	r.sys.reset()
	if err := r.h.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := r.sys.names()
	// budget sorts before tasks; the previous image is loaded too (for a rollback) but never started
	want := "EnsureUser:budget Load Start:" + budget + ":9 Probe:" + budget + " WriteEdge:budget " +
		"EnsureUser:tasks EnsureDatabase:tasks Load Load Start:" + cur + ":2 Probe:" + cur + " WriteEdge:tasks"
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	if !r.sys.HasImage(context.Background(), "tasks", prev) || !r.sys.HasImage(context.Background(), "tasks", cur) {
		t.Fatal("images not back in the store")
	}
	// Nothing was dumped or migrated, and the record is untouched.
	if strings.Contains(got, "Dump") || strings.Contains(got, "Migrate") {
		t.Fatal(got)
	}
	rec, _, _ := r.h.State.Load(nsA)
	if rec.Current != cur || rec.Previous != prev {
		t.Fatalf("%+v", rec)
	}
	// and a rollback still works afterwards
	if err, seen := r.run(jobs.Job{ID: "rb", NS: nsA, Rollback: true}); err != nil || last(seen) != jobs.Healthy {
		t.Fatalf("%v %v", err, seen)
	}
}

func TestReconcileLeavesAHealthyHostAlone(t *testing.T) {
	r := newRig(t)
	deployTwice(t, r, nsA, "tasks", "none")
	r.sys.reset()
	if err := r.h.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.sys.names(); got != "EnsureUser:tasks WriteEdge:tasks" {
		t.Fatalf("a running app was touched: %s", got)
	}
}

func TestReconcileRestartsAStoppedServiceWithoutReloadingTheImage(t *testing.T) {
	r := newRig(t)
	cur, _ := deployTwice(t, r, nsA, "tasks", "none")
	r.sys.mu.Lock()
	r.sys.up = nil // a reboot that left the user manager's unit down
	r.sys.mu.Unlock()
	r.sys.reset()
	if err := r.h.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := r.sys.names(), "EnsureUser:tasks Start:"+cur+":2 Probe:"+cur+" WriteEdge:tasks"; got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestReconcileRefusesWhatTheStateDoesNotVouchFor(t *testing.T) {
	cases := map[string]func(r *rig, j jobs.Job){
		"archive gone from storage": func(r *rig, j jobs.Job) { delete(r.blobs, j.Request.Blob) },
		"archive replaced": func(r *rig, j jobs.Job) {
			r.blobs[j.Request.Blob] = makeImage(t, labels("tasks", "none"), "other")
		},
		"archive of another label": func(r *rig, j jobs.Job) {
			other := r.put(t, nsA, labels("budget", "none"), "x", "1") // a valid archive, stored under its own hash
			rec, _, _ := r.h.State.Load(nsA)
			rec.CurBlob, rec.CurSHA = other.Request.Blob, other.Request.SHA256
			// the id this archive loads to, so only the label check can refuse it
			rec.Current, _ = r.sys.Load(context.Background(), "tasks", "blob-"+other.Request.SHA256+".tar.gz")
			if err := r.h.State.Save(nsA, rec); err != nil {
				t.Fatal(err)
			}
		},
		"no archive recorded": func(r *rig, j jobs.Job) {
			rec, _, _ := r.h.State.Load(nsA)
			rec.CurBlob, rec.CurSHA = "", ""
			if err := r.h.State.Save(nsA, rec); err != nil {
				t.Fatal(err)
			}
		},
		"recorded blob under another prefix": func(r *rig, j jobs.Job) {
			rec, _, _ := r.h.State.Load(nsA)
			rec.CurBlob = strings.Replace(rec.CurBlob, nsA, nsB, 1)
			if err := r.h.State.Save(nsA, rec); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			if err, _ := r.run(r.put(t, nsA, labels("tasks", "none"), "v1", "1")); err != nil {
				t.Fatal(err)
			}
			j := r.put(t, nsA, labels("tasks", "none"), "v2", "2")
			if err, _ := r.run(j); err != nil {
				t.Fatal(err)
			}
			mutate(r, j)
			r.sys.wipe()
			r.sys.reset()
			err := r.h.Reconcile(context.Background())
			if err == nil || !strings.Contains(err.Error(), "tasks") {
				t.Fatalf("accepted: %v", err)
			}
			if got := r.sys.names(); strings.Contains(got, "Start") || strings.Contains(got, "WriteEdge") {
				t.Fatalf("started or exposed something unproven: %s", got)
			}
		})
	}
}

func TestReconcileLoadingADifferentImageIDIsRefused(t *testing.T) {
	r := newRig(t)
	deployTwice(t, r, nsA, "tasks", "none")
	rec, _, _ := r.h.State.Load(nsA)
	rec.Current = "img-000000" // the record names an id the archive will not produce
	if err := r.h.State.Save(nsA, rec); err != nil {
		t.Fatal(err)
	}
	r.sys.wipe()
	r.sys.reset()
	err := r.h.Reconcile(context.Background())
	if err == nil || !strings.Contains(err.Error(), "different image id") || strings.Contains(r.sys.names(), "Start") {
		t.Fatalf("%v / %s", err, r.sys.names())
	}
}

func TestReconcileOneBrokenLabelDoesNotStopTheOthers(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, labels("tasks", "none"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	if err, _ := r.run(r.put(t, nsB, labels("budget", "none"), "b1", "9")); err != nil {
		t.Fatal(err)
	}
	budget := r.sys.cur
	r.sys.wipe()
	r.sys.reset()
	// "budget" sorts first: make its start fail, tasks must still come back
	r.sys.fail["Start:"+budget] = errors.New("boom")
	err := r.h.Reconcile(context.Background())
	if err == nil || !strings.Contains(err.Error(), "budget") || strings.Contains(err.Error(), "tasks") {
		t.Fatalf("%v", err)
	}
	got := r.sys.names()
	if !strings.Contains(got, "WriteEdge:tasks") || strings.Contains(got, "WriteEdge:budget") {
		t.Fatalf("%s", got)
	}
}

func TestReconcileSkipsAClaimedLabelThatNeverDeployed(t *testing.T) {
	r := newRig(t)
	if err := r.h.State.Bind(nsA, "tasks"); err != nil {
		t.Fatal(err)
	}
	if err := r.h.Reconcile(context.Background()); err != nil || r.sys.names() != "" {
		t.Fatalf("%v / %s", err, r.sys.names())
	}
}

func TestReconcileRefusesARecordThatDisagreesWithItsLabel(t *testing.T) {
	r := newRig(t)
	deployTwice(t, r, nsA, "tasks", "none")
	rec, _, _ := r.h.State.Load(nsA)
	rec.Desc.Label = "budget"
	if err := r.h.State.Save(nsA, rec); err != nil {
		t.Fatal(err)
	}
	r.sys.reset()
	if err := r.h.Reconcile(context.Background()); err == nil || r.sys.names() != "" {
		t.Fatalf("%v / %s", err, r.sys.names())
	}
}
