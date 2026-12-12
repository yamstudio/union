package helper

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"yamstudio.unicorn/deploy/internal/blob"
	"yamstudio.unicorn/deploy/internal/descriptor"
	"yamstudio.unicorn/deploy/internal/jobs"
	"yamstudio.unicorn/deploy/internal/request"
	"yamstudio.unicorn/deploy/internal/signer"
	"yamstudio.unicorn/deploy/internal/state"
)

const (
	nsA = "12345678-1234-1234-1234-1234567890ab"
	nsB = "abcdefab-1234-1234-1234-1234567890ab"
)

const cfgName = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.json"

func makeImage(t *testing.T, labels map[string]string, tag string) []byte {
	t.Helper()
	cfg, _ := json.Marshal(map[string]any{"config": map[string]any{"Labels": labels}, "tag": tag})
	man, _ := json.Marshal([]map[string]any{{"Config": cfgName}})
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range []struct {
		n string
		b []byte
	}{{cfgName, cfg}, {"manifest.json", man}} {
		tw.WriteHeader(&tar.Header{Name: e.n, Size: int64(len(e.b)), Mode: 0o644, Typeflag: tar.TypeReg})
		tw.Write(e.b)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func labels(label, db string) map[string]string {
	m := map[string]string{"union.label": label, "union.database": db}
	if db == "postgres" {
		m["union.migrate"] = "/app/migrate"
	}
	return m
}

type fakeSys struct {
	mu    sync.Mutex
	calls []string
	fail  map[string]error // by call name, or "Start:<image>" / "Probe:<image>"
	cur   string           // image most recently started
	live  int32
	peak  int32
	slow  time.Duration
	imgs  map[string]bool // images in the (fake) stores
	up    map[string]bool // labels whose service runs
	store int64           // reported image store bytes
	data  int64           // reported data directory bytes
	azure []signer.App    // the signer's list as last written
}

// wipe is a rebuilt OS disk: no image store, nothing running.
func (f *fakeSys) wipe() { f.mu.Lock(); f.imgs, f.up = nil, nil; f.mu.Unlock() }
func (f *fakeSys) Usage(_ context.Context, l string) (int64, int64, error) {
	f.rec("Usage")
	return f.store, f.data, f.err("Usage")
}
func (f *fakeSys) Prune(_ context.Context, l string, keep []string) error {
	f.rec("Prune:" + strings.Join(keep, ","))
	return f.err("Prune")
}
func (f *fakeSys) HasImage(_ context.Context, l, img string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.imgs[l+"/"+img]
}
func (f *fakeSys) Logs(_ context.Context, l string) string { f.rec("Logs"); return "app said: boom" }
func (f *fakeSys) ScratchReady(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fail["ScratchReady"]
}
func (f *fakeSys) AzureReady(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fail["AzureReady"]
}
func (f *fakeSys) SetAzureApps(_ context.Context, apps []signer.App) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	same := len(apps) == len(f.azure)
	for _, a := range apps { // the host writes nothing when the list is already what it should be, so the fake records nothing either
		found := false
		for _, b := range f.azure {
			found = found || a == b
		}
		same = same && found
	}
	if same {
		return nil
	}
	f.calls = append(f.calls, "SetAzureApps")
	if e := f.fail["SetAzureApps"]; e != nil {
		return e
	}
	f.azure = append([]signer.App(nil), apps...)
	return nil
}

// listed is the signer's list as label=namespace pairs, sorted.
func (f *fakeSys) listed() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, a := range f.azure {
		out = append(out, a.Label+"="+a.OID)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}
func (f *fakeSys) Active(_ context.Context, l string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.up[l]
}

func (f *fakeSys) rec(name string) { f.mu.Lock(); f.calls = append(f.calls, name); f.mu.Unlock() }
func (f *fakeSys) err(keys ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range keys {
		if e := f.fail[k]; e != nil {
			return e
		}
	}
	return nil
}
func (f *fakeSys) EnsureUser(_ context.Context, l string) error {
	f.rec("EnsureUser:" + l)
	return f.err("EnsureUser")
}
func (f *fakeSys) EnsureDatabase(_ context.Context, l string) error {
	f.rec("EnsureDatabase:" + l)
	return f.err("EnsureDatabase")
}
func (f *fakeSys) Dump(_ context.Context, l string) error { f.rec("Dump"); return f.err("Dump") }
func (f *fakeSys) Load(_ context.Context, l, a string) (string, error) {
	f.rec("Load")
	b := sha256.Sum256([]byte(filepath.Base(a)))
	id := "img-" + hex.EncodeToString(b[:3])
	f.mu.Lock()
	if f.imgs == nil {
		f.imgs = map[string]bool{}
	}
	f.imgs[l+"/"+id] = true
	f.mu.Unlock()
	return id, f.err("Load")
}
func (f *fakeSys) Migrate(_ context.Context, l, img string, d descriptor.Descriptor, env map[string]string) error {
	f.rec("Migrate:" + img)
	return f.err("Migrate")
}
func (f *fakeSys) Start(_ context.Context, l, img string, d descriptor.Descriptor, env map[string]string) error {
	n := atomic.AddInt32(&f.live, 1)
	for {
		p := atomic.LoadInt32(&f.peak)
		if n <= p || atomic.CompareAndSwapInt32(&f.peak, p, n) {
			break
		}
	}
	defer atomic.AddInt32(&f.live, -1)
	time.Sleep(f.slow)
	f.rec("Start:" + img + ":" + env["APP_V"])
	f.mu.Lock()
	f.cur = img
	if f.up == nil {
		f.up = map[string]bool{}
	}
	f.up[l] = true
	f.mu.Unlock()
	return f.err("Start", "Start:"+img)
}
func (f *fakeSys) Probe(_ context.Context, l string, d descriptor.Descriptor) error {
	f.mu.Lock()
	cur := f.cur
	f.mu.Unlock()
	f.rec("Probe:" + cur)
	return f.err("Probe", "Probe:"+cur)
}
func (f *fakeSys) Stop(_ context.Context, l string) error { f.rec("Stop"); return nil }
func (f *fakeSys) WriteEdge(_ context.Context, l string, d descriptor.Descriptor) error {
	f.rec("WriteEdge:" + l)
	return f.err("WriteEdge")
}
func (f *fakeSys) names() string { f.mu.Lock(); defer f.mu.Unlock(); return strings.Join(f.calls, " ") }
func (f *fakeSys) reset()        { f.mu.Lock(); f.calls = nil; f.mu.Unlock() }

type rig struct {
	h      *Helper
	sys    *fakeSys
	blobs  map[string][]byte
	srv    *httptest.Server
	prog   []jobs.State
	progMu sync.Mutex
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{sys: &fakeSys{fail: map[string]error{}}, blobs: map[string][]byte{}}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if b, ok := r.blobs[strings.TrimPrefix(q.URL.Path, "/")]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, q)
	}))
	t.Cleanup(r.srv.Close)
	st, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	r.h = &Helper{
		Sys:   r.sys,
		State: st,
		Cfg: Config{
			Blob:    &blob.Client{Base: r.srv.URL, Token: func(context.Context) (string, error) { return "t", nil }, MaxBytes: 1 << 20, AllowHTTP: true},
			WorkDir: t.TempDir(),
			Caps:    descriptor.Caps{WebMemoryMiB: 256, BatchMemoryMiB: 1024, ScratchGiB: 40},
			Scan:    descriptor.DefaultLimits,
		},
	}
	return r
}

// put stores an image as a blob and returns the job for deploying it as ns.
func (r *rig) put(t *testing.T, ns string, lbl map[string]string, tag, appv string) jobs.Job {
	t.Helper()
	img := makeImage(t, lbl, tag)
	sum := sha256.Sum256(img)
	hexSum := hex.EncodeToString(sum[:])
	name := ns + "/" + tag + "-" + hexSum + ".tar.gz"
	r.blobs[name] = img
	return jobs.Job{ID: tag, NS: ns, Request: request.Deployment{Blob: name, SHA256: hexSum, Env: map[string]string{"APP_V": appv}}}
}

func (r *rig) run(j jobs.Job) (error, []jobs.State) {
	var seen []jobs.State
	var mu sync.Mutex
	err := r.h.Run(context.Background(), j, func(s jobs.State, _ string) { mu.Lock(); seen = append(seen, s); mu.Unlock() })
	return err, seen
}

func last(s []jobs.State) jobs.State {
	if len(s) == 0 {
		return ""
	}
	return s[len(s)-1]
}

func TestFirstDeployOrderAndRecord(t *testing.T) {
	r := newRig(t)
	j := r.put(t, nsA, labels("web-a", "postgres"), "v1", "1")
	err, seen := r.run(j)
	if err != nil || last(seen) != jobs.Healthy {
		t.Fatalf("%v %v", err, seen)
	}
	got := r.sys.names()
	img := r.sys.cur
	want := "EnsureUser:web-a EnsureDatabase:web-a Load Dump Migrate:" + img + " Start:" + img + ":1 Probe:" + img + " WriteEdge:web-a Prune:" + img
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	rec, ok, _ := r.h.State.Load(nsA)
	if !ok || rec.Current != img || rec.Previous != "" || rec.Label != "web-a" {
		t.Fatalf("%+v", rec)
	}
	if _, err := r.h.State.Labels(); err != nil {
		t.Fatal(err)
	}
}

func TestNothingHappensBeforeTheImageIsProvenValid(t *testing.T) {
	r := newRig(t)
	good := r.put(t, nsA, labels("web-a", "none"), "v1", "1")
	badHash := good
	badHash.Request.SHA256 = strings.Repeat("0", 64)
	other := r.put(t, nsB, labels("budget", "none"), "v1", "1")
	other.NS = nsA // blob under another namespace's prefix
	cases := map[string]jobs.Job{
		"hash mismatch":          badHash,
		"another namespace blob": other,
		"unknown descriptor key": r.put(t, nsA, map[string]string{"union.label": "web-a", "union.database": "none", "union.privileged": "1"}, "v2", "1"),
		"reserved label":         r.put(t, nsA, labels("deploy", "none"), "v3", "1"),
		"bad database":           r.put(t, nsA, labels("web-a", "mysql"), "v4", "1"),
		"missing blob":           {ID: "x", NS: nsA, Request: request.Deployment{Blob: nsA + "/gone-" + strings.Repeat("a", 64) + ".tar.gz", SHA256: strings.Repeat("a", 64)}},
	}
	for name, j := range cases {
		err, seen := r.run(j)
		if err == nil || last(seen) == jobs.Healthy {
			t.Errorf("%s: accepted (%v)", name, err)
		}
		if c := r.sys.names(); c != "" {
			t.Errorf("%s: the system was touched: %s", name, c)
		}
	}
	if labels, _ := r.h.State.Labels(); len(labels) != 0 {
		t.Errorf("a label was bound by a refused job: %v", labels)
	}
}

func TestLabelTakenByAnotherNamespace(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	r.sys.reset()
	err, _ := r.run(r.put(t, nsB, labels("web-a", "none"), "v1", "1"))
	if !errors.Is(err, state.ErrTaken) || r.sys.names() != "" {
		t.Fatalf("%v / %s", err, r.sys.names())
	}
	// and a namespace cannot switch to a second label
	err, _ = r.run(r.put(t, nsA, labels("other", "none"), "v2", "1"))
	if !errors.Is(err, state.ErrChanged) || r.sys.names() != "" {
		t.Fatalf("%v / %s", err, r.sys.names())
	}
}

func TestNoDatabaseNoDump(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	if s := r.sys.names(); strings.Contains(s, "EnsureDatabase") || strings.Contains(s, "Dump") || strings.Contains(s, "Migrate") {
		t.Fatal(s)
	}
}

func TestSecondDeployKeepsPreviousAndFailureRestoresIt(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "postgres"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	old := r.sys.cur
	j2 := r.put(t, nsA, labels("web-a", "postgres"), "v2", "2")
	if err, seen := r.run(j2); err != nil || last(seen) != jobs.Healthy {
		t.Fatalf("%v %v", err, seen)
	}
	rec, _, _ := r.h.State.Load(nsA)
	if rec.Previous != old || rec.PrevEnv["APP_V"] != "1" || rec.Env["APP_V"] != "2" {
		t.Fatalf("%+v", rec)
	}
	newImg := rec.Current

	// A third deploy whose health check fails: the second version comes back with its own env, and the record is unchanged.
	j3 := r.put(t, nsA, labels("web-a", "postgres"), "v3", "3")
	r.sys.fail["Probe:img-"+hex.EncodeToString(func() []byte { b := sha256.Sum256([]byte("blob-" + j3.Request.SHA256 + ".tar.gz")); return b[:3] }())] = errors.New("unhealthy")
	r.sys.reset()
	err, seen := r.run(j3)
	if err != nil || last(seen) != jobs.RolledBack {
		t.Fatalf("%v %v", err, seen)
	}
	if !strings.Contains(r.sys.names(), "Start:"+newImg+":2") {
		t.Fatalf("previous not restarted with its env: %s", r.sys.names())
	}
	after, _, _ := r.h.State.Load(nsA)
	if after.Current != newImg || after.Env["APP_V"] != "2" {
		t.Fatalf("record changed by a failed deploy: %+v", after)
	}
}

func TestFirstDeployFailureStopsAndKeepsNoRecordImage(t *testing.T) {
	r := newRig(t)
	r.sys.fail["Probe"] = errors.New("unhealthy")
	err, seen := r.run(r.put(t, nsA, labels("web-a", "none"), "v1", "1"))
	if err == nil || last(seen) == jobs.RolledBack || !strings.Contains(r.sys.names(), "Stop") {
		t.Fatalf("%v %v %s", err, seen, r.sys.names())
	}
	if strings.Contains(r.sys.names(), "WriteEdge") {
		t.Fatal("the edge was pointed at an unhealthy app")
	}
	if rec, _, _ := r.h.State.Load(nsA); rec.Current != "" {
		t.Fatalf("%+v", rec)
	}
}

func TestMigrationFailureNeverStartsTheNewImage(t *testing.T) {
	r := newRig(t)
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "postgres"), "v1", "1")); err != nil {
		t.Fatal(err)
	}
	r.sys.reset()
	r.sys.fail["Migrate"] = errors.New("boom")
	err, _ := r.run(r.put(t, nsA, labels("web-a", "postgres"), "v2", "2"))
	if err == nil || strings.Contains(r.sys.names(), "Start") || strings.Contains(r.sys.names(), "Stop") {
		t.Fatalf("%v %s", err, r.sys.names())
	}
}

func TestRollbackVerb(t *testing.T) {
	r := newRig(t)
	rb := jobs.Job{ID: "r", NS: nsA, Rollback: true}
	if err, _ := r.run(rb); err == nil {
		t.Fatal("rollback with no history accepted")
	}
	r.run(r.put(t, nsA, labels("web-a", "none"), "v1", "1"))
	first := r.sys.cur
	r.run(r.put(t, nsA, labels("web-a", "none"), "v2", "2"))
	second := r.sys.cur
	r.sys.reset()
	err, seen := r.run(rb)
	if err != nil || last(seen) != jobs.Healthy {
		t.Fatalf("%v %v", err, seen)
	}
	rec, _, _ := r.h.State.Load(nsA)
	if rec.Current != first || rec.Previous != second || rec.Env["APP_V"] != "1" {
		t.Fatalf("%+v", rec)
	}
	if !strings.Contains(r.sys.names(), "Start:"+first+":1") || strings.Contains(r.sys.names(), "Dump") || strings.Contains(r.sys.names(), "Migrate") {
		t.Fatalf("%s", r.sys.names())
	}
	// a rollback whose start fails restores the version that was current
	r.sys.fail["Start:"+second] = errors.New("cannot start")
	r.sys.reset()
	err, seen = r.run(rb)
	if err != nil || last(seen) != jobs.RolledBack {
		t.Fatalf("%v %v", err, seen)
	}
}

func TestSameNamespaceIsSerialised(t *testing.T) {
	r := newRig(t)
	r.sys.slow = 30 * time.Millisecond
	j1 := r.put(t, nsA, labels("web-a", "none"), "v1", "1")
	j2 := r.put(t, nsA, labels("web-a", "none"), "v2", "2")
	var wg sync.WaitGroup
	for _, j := range []jobs.Job{j1, j2} {
		wg.Add(1)
		go func() { defer wg.Done(); r.run(j) }()
	}
	wg.Wait()
	if atomic.LoadInt32(&r.sys.peak) != 1 {
		t.Fatalf("two jobs of one namespace ran at once (peak %d)", r.sys.peak)
	}
}

func TestDownloadsAreCleanedUp(t *testing.T) {
	r := newRig(t)
	r.run(r.put(t, nsA, labels("web-a", "none"), "v1", "1"))
	bad := r.put(t, nsA, labels("deploy", "none"), "v2", "1")
	r.run(bad)
	if ents, _ := filepath.Glob(filepath.Join(r.h.Cfg.WorkDir, "*")); len(ents) != 0 {
		t.Fatalf("leftover downloads: %v", ents)
	}
}

func TestStatusReportsCurrentAndPreviousByHash(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if st, err := r.h.Status(ctx, nsA); err != nil || st.Current != nil || st.Running {
		t.Fatalf("unknown namespace: %+v %v", st, err)
	}
	j1 := r.put(t, nsA, labels("web-a", "none"), "v1", "1")
	if err, _ := r.run(j1); err != nil {
		t.Fatal(err)
	}
	st, err := r.h.Status(ctx, nsA)
	if err != nil || st.Current == nil || st.Current.SHA256 != j1.Request.SHA256 || st.Previous != nil || !st.Running {
		t.Fatalf("after one deploy: %+v %v", st, err)
	}
	j2 := r.put(t, nsA, labels("web-a", "none"), "v2", "2")
	if err, _ := r.run(j2); err != nil {
		t.Fatal(err)
	}
	st, _ = r.h.Status(ctx, nsA)
	if st.Current.SHA256 != j2.Request.SHA256 || st.Previous == nil || st.Previous.SHA256 != j1.Request.SHA256 {
		t.Fatalf("after two: %+v", st)
	}
	// A rollback with no job id swaps them, and the status says so.
	if err, seen := r.run(jobs.Job{ID: "rb", NS: nsA, Rollback: true}); err != nil || last(seen) != jobs.Healthy {
		t.Fatalf("%v %v", err, seen)
	}
	st, _ = r.h.Status(ctx, nsA)
	if st.Current.SHA256 != j1.Request.SHA256 || st.Previous.SHA256 != j2.Request.SHA256 {
		t.Fatalf("after rollback: %+v", st)
	}
	// Another namespace sees nothing of it.
	if other, _ := r.h.Status(ctx, nsB); other.Current != nil {
		t.Fatalf("leaked: %+v", other)
	}
}

func TestAFailedStartHandsTheAppOutputToTheJobLog(t *testing.T) {
	r := newRig(t)
	j := r.put(t, nsA, labels("web-a", "none"), "v1", "1")
	r.sys.fail["Start"] = errors.New("start failed")
	var got []string
	ctx := jobs.WithLog(context.Background(), func(s string) { got = append(got, s) })
	if err := r.h.Run(ctx, j, func(jobs.State, string) {}); err == nil {
		t.Fatal("a failed first start must fail the job")
	}
	if strings.Join(got, "|") != "app said: boom" {
		t.Fatalf("log %v", got)
	}
}

func TestScratchIsRefusedWithoutQuotasAndPastTheTotal(t *testing.T) {
	r := newRig(t)
	r.h.Cfg.ScratchTotalGiB = 45
	asking := func(label, gib string) map[string]string {
		m := labels(label, "none")
		m["union.scratch"] = gib
		return m
	}

	r.sys.fail = map[string]error{"ScratchReady": errors.New("no quotas")}
	if err, _ := r.run(r.put(t, nsA, asking("web-a", "30"), "v1", "1")); err == nil {
		t.Fatal("deployed scratch space the host cannot limit")
	}
	if strings.Contains(r.sys.names(), "Start:") {
		t.Fatal("started anyway")
	}

	r.sys.fail = nil
	if err, _ := r.run(r.put(t, nsA, asking("web-a", "30"), "v2", "1")); err != nil {
		t.Fatal(err)
	}
	// Its own earlier share does not count against it.
	if err, _ := r.run(r.put(t, nsA, asking("web-a", "40"), "v3", "1")); err != nil {
		t.Fatal(err)
	}
	if err, _ := r.run(r.put(t, nsB, asking("web-b", "6"), "v4", "1")); !errors.Is(err, ErrLimit) {
		t.Fatalf("40 + 6 GiB passed a total of 45: %v", err)
	}
	if err, _ := r.run(r.put(t, nsB, asking("web-b", "5"), "v5", "1")); err != nil {
		t.Fatal(err)
	}
	// The previous version of web-a asked for 30 and the current one for nothing: a rollback could still bring the 30 back.
	if err, _ := r.run(r.put(t, nsA, labels("web-a", "none"), "v6", "1")); err != nil {
		t.Fatal(err)
	}
	if err, _ := r.run(r.put(t, nsB, asking("web-b", "10"), "v7", "1")); !errors.Is(err, ErrLimit) {
		t.Fatalf("the previous version's share was forgotten: %v", err)
	}
}
