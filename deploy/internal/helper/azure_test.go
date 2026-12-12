package helper

import (
	"context"
	"errors"
	"strings"
	"testing"

	"yamstudio.unicorn/deploy/internal/jobs"
)

func azureLabels(label string) map[string]string {
	m := labels(label, "none")
	m["union.azure"] = "true"
	return m
}

func TestAnAzureAppIsListedBeforeItStartsAndAfterwards(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, azureLabels("web-a"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	names := r.sys.names()
	if list, start := strings.Index(names, "SetAzureApps"), strings.Index(names, "Start:"); list < 0 || list > start {
		t.Fatalf("the app was not listed before it started: %s", names)
	}
	if got := r.sys.listed(); got != "web-a="+nsA {
		t.Fatalf("list %q", got)
	}
	rec, _, _ := r.h.State.Load(nsA)
	if !rec.Desc.Azure {
		t.Error("the record does not remember the request")
	}
	// A neighbour that never asked does not appear, and does not remove the first.
	if err, _ := r.run(r.put(t, nsB, labels("budget", "none"), "b1", "1")); err != nil {
		t.Fatal(err)
	}
	if got := r.sys.listed(); got != "web-a="+nsA {
		t.Fatalf("list after another app's deployment: %q", got)
	}
}

func TestAnAppThatAsksOnAHostWithoutASignerIsRefusedBeforeAnythingHappens(t *testing.T) {
	r := newRig(t)
	r.sys.fail = map[string]error{"AzureReady": errors.New("no signer")}
	if err, _ := r.run(r.put(t, nsA, azureLabels("web-a"), "v1", "1")); err == nil {
		t.Fatal("deployed")
	}
	if n := r.sys.names(); strings.Contains(n, "Start:") || strings.Contains(n, "EnsureUser") || strings.Contains(n, "SetAzureApps") {
		t.Fatalf("changes before the refusal: %s", n)
	}
	if l, _ := r.h.State.Labels(); len(l) != 0 {
		t.Errorf("a label was claimed: %v", l)
	}
	// One that does not ask is untroubled.
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v2", "1")); err != nil {
		t.Fatal(err)
	}
}

func TestAFailedFirstStartLeavesNothingListed(t *testing.T) {
	r := newRig(t)
	r.sys.fail = map[string]error{"Start": errors.New("start failed")}
	if err, _ := r.run(r.put(t, nsA, azureLabels("web-a"), "v1", "1")); err == nil {
		t.Fatal("deployed")
	}
	if got := r.sys.listed(); got != "" {
		t.Fatalf("a failed app is still listed: %q", got)
	}
}

func TestAFailedUpgradeThatDropsTheLabelNeverUnlistsTheApp(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, azureLabels("web-a"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	// v2 does not ask and is unhealthy: v1 comes back, and its listing was never taken away.
	j := r.put(t, nsA, labels("web-a", "none"), "v2", "2")
	r.sys.reset()
	r.sys.fail = map[string]error{"Probe": errors.New("unhealthy")}
	err, seen := r.run(j)
	r.sys.fail = nil
	if err == nil && last(seen) != jobs.RolledBack {
		t.Fatalf("the unhealthy version was kept: %v %v", err, seen)
	}
	if got := r.sys.listed(); got != "web-a="+nsA {
		t.Fatalf("the restored version lost its listing: %q", got)
	}
	if strings.Contains(r.sys.names(), "SetAzureApps") {
		t.Errorf("the list was rewritten for a job that changed nothing in it: %s", r.sys.names())
	}
}

func TestAFailedUpgradeThatKeepsAskingEndsListedAsTheRecordsSay(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, azureLabels("web-a"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	j := r.put(t, nsA, azureLabels("web-a"), "v2", "2")
	r.sys.fail = map[string]error{"Probe": errors.New("unhealthy")}
	r.sys.reset()
	if err, _ := r.run(j); err == nil {
		t.Log("rolled back")
	}
	r.sys.fail = nil
	if got := r.sys.listed(); got != "web-a="+nsA {
		t.Fatalf("list %q", got)
	}
}

func TestDroppingTheLabelUnlistsTheAppAndRollbackListsItAgain(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, azureLabels("web-a"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v2", "2")); err != nil {
		t.Fatal(err)
	}
	if got := r.sys.listed(); got != "" {
		t.Fatalf("still listed after the version that stopped asking: %q", got)
	}
	r.sys.reset()
	if err, _ := r.run(jobs.Job{ID: "rb", NS: nsA, Rollback: true}); err != nil {
		t.Fatal(err)
	}
	if got := r.sys.listed(); got != "web-a="+nsA {
		t.Fatalf("the rolled-back version asked for a token and has none: %q", got)
	}
	n := r.sys.names()
	if list, start := strings.Index(n, "SetAzureApps"), strings.Index(n, "Start:"); list < 0 || list > start {
		t.Errorf("listed after the start: %s", n)
	}
	// And forward again.
	if err, _ := r.run(jobs.Job{ID: "rb2", NS: nsA, Rollback: true}); err != nil {
		t.Fatal(err)
	}
	if got := r.sys.listed(); got != "" {
		t.Fatalf("listed after rolling back to a version that does not ask: %q", got)
	}
}

func TestAnotherJobsRewriteCannotDropAnEntryThatIsStillStarting(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	// nsA is mid-deployment: expected, not yet recorded.
	if err := r.h.azureExpect(ctx, nsA, "web-a"); err != nil {
		t.Fatal(err)
	}
	if err, _ := r.run(r.put(t, nsB, azureLabels("budget"), "b1", "1")); err != nil {
		t.Fatal(err)
	}
	if got := r.sys.listed(); got != "budget="+nsB+",web-a="+nsA {
		t.Fatalf("list %q", got)
	}
	// It is settled by the records, which hold nothing for it.
	if err := r.h.azureSettle(ctx, nsA); err != nil {
		t.Fatal(err)
	}
	if got := r.sys.listed(); got != "budget="+nsB {
		t.Fatalf("list %q", got)
	}
}

func TestAListThatCannotBeWrittenStopsTheStartAndLeavesOtherAppsAlone(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, azureLabels("web-a"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	r.sys.fail = map[string]error{"SetAzureApps": errors.New("disk full")}
	r.sys.reset()
	// A second app asks: the list would change, cannot be written, and so the app does not start.
	if err, _ := r.run(r.put(t, nsB, azureLabels("budget"), "b1", "1")); err == nil {
		t.Fatal("deployed without a list")
	}
	if strings.Contains(r.sys.names(), "Start:") {
		t.Errorf("started anyway: %s", r.sys.names())
	}
	if rec, _, _ := r.h.State.Load(nsB); rec.Current != "" {
		t.Error("the refused app was recorded")
	}
	r.sys.fail = nil
	if got := r.sys.listed(); got != "web-a="+nsA {
		t.Fatalf("the first app's listing changed: %q", got)
	}
	// The refused app is not left pending: a later write by anyone does not list it.
	if err, _ := r.run(r.put(t, nsA, azureLabels("web-a"), "v2", "2")); err != nil {
		t.Fatal(err)
	}
	if got := r.sys.listed(); got != "web-a="+nsA {
		t.Fatalf("list %q", got)
	}
}

func TestReconcileRebuildsTheListFromTheRecords(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, azureLabels("web-a"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	if err, _ := r.run(r.put(t, nsB, labels("budget", "none"), "b1", "1")); err != nil {
		t.Fatal(err)
	}
	r.sys.wipe()
	r.sys.azure = nil // the host's list is gone with the rebuilt disk
	r.sys.reset()
	if err := r.h.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.sys.listed(); got != "web-a="+nsA {
		t.Fatalf("list %q", got)
	}
	n := r.sys.names()
	if list, start := strings.Index(n, "SetAzureApps"), strings.Index(n, "Start:"); list < 0 || list > start {
		t.Errorf("the list came after the first start: %s", n)
	}
	// A failure to write it is reported, and does not stop the apps coming back.
	r.sys.wipe()
	r.sys.azure = nil
	r.sys.fail = map[string]error{"SetAzureApps": errors.New("disk full")}
	r.sys.reset()
	err := r.h.Reconcile(context.Background())
	if err == nil || !strings.Contains(err.Error(), "azure list") {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(r.sys.names(), "Start:") {
		t.Error("apps were not brought back")
	}
}
