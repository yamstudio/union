package descriptor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

var testCaps = Caps{WebMemoryMiB: 256, BatchMemoryMiB: 1024, ScratchGiB: 40}

func good() map[string]string {
	return map[string]string{"union.label": "web-a", "union.database": "postgres", "union.health-path": "/health", "union.memory": "512",
		"union.migrate": "/app/migrate", "union.public-paths": "/icon.png,/manifest.webmanifest", "org.example.other": "ignored"}
}

func TestAcceptsAndClamps(t *testing.T) {
	d, err := FromLabels(good(), testCaps)
	if err != nil || d.Label != "web-a" || d.MemoryMiB != 256 || d.Database != "postgres" || len(d.PublicPaths) != 2 || d.Migrate != "/app/migrate" {
		t.Fatalf("%+v %v", d, err)
	}
	d, err = FromLabels(map[string]string{"union.label": "ab", "union.database": "none"}, testCaps)
	if err != nil || d.HealthPath != "/health" || d.MemoryMiB != 256 {
		t.Fatalf("defaults: %+v %v", d, err)
	}
}

func TestClassAndStopTimeout(t *testing.T) {
	d, err := FromLabels(good(), testCaps)
	if err != nil || d.Batch() || d.StopTimeout() != DefaultStopSeconds {
		t.Fatalf("an image without the labels is a web app with the default stop timeout: %+v %v", d, err)
	}
	for _, c := range []struct {
		class, memory, stop string
		batch               bool
		wantMem, wantStop   int
	}{
		{"web", "1024", "10", false, 256, 10},
		{"batch", "1024", "90", true, 1024, 90},
		{"batch", "4096", "600", true, 1024, MaxStopSeconds},
		{"batch", "64", "31", true, 64, 31},
	} {
		l := good()
		l["union.class"], l["union.memory"], l["union.stop-timeout"] = c.class, c.memory, c.stop
		d, err := FromLabels(l, testCaps)
		if err != nil || d.Batch() != c.batch || d.MemoryMiB != c.wantMem || d.StopTimeout() != c.wantStop {
			t.Errorf("%+v: %+v %v", c, d, err)
		}
	}
	// A batch app that names no memory gets the ordinary default, not the class maximum.
	d, err = FromLabels(map[string]string{"union.label": "ab", "union.database": "none", "union.class": "batch"}, testCaps)
	if err != nil || d.MemoryMiB != DefaultMemoryMiB {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestScratch(t *testing.T) {
	for in, want := range map[string]int{"1": 1, "40": 40, "500": 40} {
		l := good()
		l["union.scratch"] = in
		if d, err := FromLabels(l, testCaps); err != nil || d.ScratchGiB != want {
			t.Errorf("%s: %+v %v", in, d, err)
		}
	}
	if d, err := FromLabels(good(), testCaps); err != nil || d.ScratchGiB != 0 {
		t.Fatalf("an image without the label has no scratch space: %+v %v", d, err)
	}
}

func TestAzure(t *testing.T) {
	for in, want := range map[string]bool{"true": true, "false": false} {
		l := good()
		l["union.azure"] = in
		if d, err := FromLabels(l, testCaps); err != nil || d.Azure != want {
			t.Errorf("%s: %+v %v", in, d, err)
		}
	}
	if d, err := FromLabels(good(), testCaps); err != nil || d.Azure {
		t.Fatalf("an image without the label gets no token file: %+v %v", d, err)
	}
}

func TestRefuses(t *testing.T) {
	mod := func(k, v string) map[string]string {
		m := good()
		if v == "-" {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	cases := map[string]map[string]string{
		"no label":             mod("union.label", "-"),
		"reserved label":       mod("union.label", "deploy"),
		"label with dot":       mod("union.label", "a.b"),
		"unknown union key":    mod("union.privileged", "true"),
		"port kind tcp":        mod("union.port-kind", "tcp"),
		"health with query":    mod("union.health-path", "/h?x=1"),
		"health traversal-ish": mod("union.health-path", "/a b"),
		"memory text":          mod("union.memory", "lots"),
		"memory tiny":          mod("union.memory", "1"),
		"database other":       mod("union.database", "mysql"),
		"no database":          mod("union.database", "-"),
		"class other":          mod("union.class", "privileged"),
		"class empty":          mod("union.class", ""),
		"stop timeout zero":    mod("union.stop-timeout", "0"),
		"stop timeout text":    mod("union.stop-timeout", "30s"),
		"stop timeout huge":    mod("union.stop-timeout", "99999999"),
		"azure yes":            mod("union.azure", "yes"),
		"azure one":            mod("union.azure", "1"),
		"azure capitalised":    mod("union.azure", "True"),
		"azure empty":          mod("union.azure", ""),
		"scratch zero":         mod("union.scratch", "0"),
		"scratch with a unit":  mod("union.scratch", "40G"),
		"migrate relative":     mod("union.migrate", "app/migrate"),
		"migrate dotdot":       mod("union.migrate", "/app/../bin/sh"),
		"migrate with space":   mod("union.migrate", "/app/migrate --x"),
		"public html":          mod("union.public-paths", "/admin.html"),
		"public root":          mod("union.public-paths", "/"),
		"public api":           mod("union.public-paths", "/api/data.png"),
		"public too many":      mod("union.public-paths", strings.Repeat("/a.png,", 9)+"/a.png"),
	}
	for name, l := range cases {
		if _, err := FromLabels(l, testCaps); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

type ent struct {
	name string
	body []byte
	typ  byte
}

func archive(t *testing.T, ents []ent) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range ents {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Size: int64(len(e.body)), Mode: 0644, Typeflag: typ}); err != nil {
			t.Fatal(err)
		}
		tw.Write(e.body)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

const cfgName = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.json"

func image(labels map[string]string) []ent {
	cfg, _ := json.Marshal(map[string]any{"config": map[string]any{"Labels": labels}})
	man, _ := json.Marshal([]map[string]any{{"Config": cfgName, "RepoTags": []string{"x"}, "Layers": []string{"l/layer.tar"}}})
	return []ent{{name: "l/layer.tar", body: bytes.Repeat([]byte("x"), 4096)}, {name: cfgName, body: cfg}, {name: "manifest.json", body: man}}
}

func TestScanReadsLabels(t *testing.T) {
	got, err := ScanArchive(bytes.NewReader(archive(t, image(good()))), DefaultLimits)
	if err != nil || got["union.label"] != "web-a" {
		t.Fatalf("%v %v", got, err)
	}
	// manifest before config also works
	e := image(good())
	e[1], e[2] = e[2], e[1]
	if _, err := ScanArchive(bytes.NewReader(archive(t, e)), DefaultLimits); err != nil {
		t.Fatal(err)
	}
}

func TestScanRefusesHostileArchives(t *testing.T) {
	lim := DefaultLimits
	lim.MaxEntries = 50
	lim.MaxDecompressed = 1 << 20
	lim.MaxSmallEntry = 4096
	many := []ent{}
	for i := 0; i < 60; i++ {
		many = append(many, ent{name: "f" + string(rune('a'+i%26)) + string(rune('a'+i/26)), body: []byte("x")})
	}
	bomb := append(image(good()), ent{name: "l/bomb.tar", body: bytes.Repeat([]byte{0}, 2<<20)})
	dup := append(image(good()), ent{name: "manifest.json", body: []byte("[]")})
	twoImages := image(good())
	twoImages[2].body = []byte(`[{"Config":"` + cfgName + `"},{"Config":"` + cfgName + `"}]`)
	wrongCfg := image(good())
	wrongCfg[2].body = []byte(`[{"Config":"../../etc/passwd"}]`)
	noMan := image(good())[:2]
	bigMan := image(good())
	bigMan[2].body = bytes.Repeat([]byte(" "), 8000)
	cases := map[string][]byte{
		"not gzip":           []byte("plain"),
		"too many entries":   archive(t, append(many, image(good())...)),
		"decompression bomb": archive(t, bomb),
		"duplicate manifest": archive(t, dup),
		"two images":         archive(t, twoImages),
		"config by path":     archive(t, wrongCfg),
		"no manifest":        archive(t, noMan),
		"oversized manifest": archive(t, bigMan),
		"truncated":          archive(t, image(good()))[:60],
	}
	for name, b := range cases {
		if _, err := ScanArchive(bytes.NewReader(b), lim); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestScanIgnoresSymlinksAndOddNames(t *testing.T) {
	e := append(image(good()), ent{name: "../../etc/shadow", typ: tar.TypeSymlink}, ent{name: "/abs/path", body: []byte("x")})
	got, err := ScanArchive(bytes.NewReader(archive(t, e)), DefaultLimits)
	if err != nil || got["union.label"] != "web-a" {
		t.Fatalf("%v %v", got, err)
	}
}

func FuzzScanArchive(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("not gzip"))
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	cfg, _ := json.Marshal(map[string]any{"config": map[string]any{"Labels": map[string]string{"union.label": "web-a"}}})
	man := []byte(`[{"Config":"` + strings.Repeat("0", 64) + `.json"}]`)
	for _, e := range []struct {
		n string
		b []byte
	}{{strings.Repeat("0", 64) + ".json", cfg}, {"manifest.json", man}} {
		tw.WriteHeader(&tar.Header{Name: e.n, Size: int64(len(e.b)), Mode: 0o644, Typeflag: tar.TypeReg})
		tw.Write(e.b)
	}
	tw.Close()
	gz.Close()
	f.Add(buf.Bytes())
	lim := Limits{MaxEntries: 50, MaxDecompressed: 1 << 20, MaxSmallEntry: 1 << 16, MaxKept: 1 << 17}
	f.Fuzz(func(t *testing.T, in []byte) {
		labels, err := ScanArchive(bytes.NewReader(in), lim)
		if err != nil {
			return
		}
		if len(labels) > 1000 {
			t.Fatalf("unbounded label set: %d", len(labels))
		}
		// Whatever the archive carried, the labels either become a descriptor or are refused; never a panic, never an unvalidated value.
		if d, err := FromLabels(labels, testCaps); err == nil {
			if d.MemoryMiB < 32 || d.MemoryMiB > 256 || d.Label == "" {
				t.Fatalf("%+v", d)
			}
		}
	})
}

func FuzzFromLabels(f *testing.F) {
	f.Add("web-a", "postgres", "/health", "512", "/app/migrate", "/icon.png")
	f.Add("../x", "mysql", "health", "-1", "migrate", "/etc/passwd")
	f.Fuzz(func(t *testing.T, label, db, health, mem, migrate, public string) {
		d, err := FromLabels(map[string]string{"union.label": label, "union.database": db, "union.health-path": health, "union.memory": mem,
			"union.migrate": migrate, "union.public-paths": public}, testCaps)
		if err != nil {
			return
		}
		if d.MemoryMiB < 32 || d.MemoryMiB > 256 || (d.Database != "postgres" && d.Database != "none") || strings.Contains(d.Migrate, "..") || strings.Contains(d.HealthPath, "..") {
			t.Fatalf("%+v", d)
		}
		for _, p := range d.PublicPaths {
			// a segment of exactly ".." would traverse; "..png" is only a file name
			if slices.Contains(strings.Split(p, "/"), "..") || !strings.HasPrefix(p, "/") {
				t.Fatalf("public path %q", p)
			}
		}
	})
}

// Found by the fuzzer in CI: a health path of "/.." was accepted.
func TestHealthPathCannotTraverse(t *testing.T) {
	for _, p := range []string{"/..", "/../x", "/a/../b", "//x", "/a//b", "/..png"} { // any ".." is refused, as for the migrate path
		l := good()
		l["union.health-path"] = p
		if _, err := FromLabels(l, testCaps); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
	for _, p := range []string{"/health", "/", "/a/b.c", "/a-b_c~d"} {
		l := good()
		l["union.health-path"] = p
		if _, err := FromLabels(l, testCaps); err != nil {
			t.Errorf("%q refused: %v", p, err)
		}
	}
}

func TestMigrateArgvForms(t *testing.T) {
	with := func(v string) (Descriptor, error) {
		m := good()
		m["union.migrate"] = v
		return FromLabels(m, testCaps)
	}
	d, err := with(`["/app/migrate","up","--target=latest"]`)
	if err != nil || d.Migrate != "/app/migrate" || !slices.Equal(d.MigrateArgs, []string{"up", "--target=latest"}) {
		t.Fatalf("%+v %v", d, err)
	}
	if d, err = with(`/app/migrate`); err != nil || d.Migrate != "/app/migrate" || len(d.MigrateArgs) != 0 {
		t.Fatalf("plain path: %+v %v", d, err)
	}
	for name, v := range map[string]string{
		"empty array":      `[]`,
		"not strings":      `["/app/migrate", 5]`,
		"relative path":    `["migrate","up"]`,
		"traversal":        `["/app/../x"]`,
		"space in arg":     `["/app/migrate","a b"]`,
		"shell in arg":     `["/app/migrate","$(id)"]`,
		"quote in arg":     `["/app/migrate","\"x\""]`,
		"empty arg":        `["/app/migrate",""]`,
		"too many args":    `["/app/migrate","1","2","3","4","5","6","7","8","9"]`,
		"trailing data":    `["/app/migrate"] x`,
		"object":           `{"a":1}`,
		"long arg":         `["/app/migrate","` + strings.Repeat("a", 129) + `"]`,
		"path with a flag": `/app/migrate up`,
	} {
		if _, err := with(v); err == nil {
			t.Errorf("%s accepted: %s", name, v)
		}
	}
}
