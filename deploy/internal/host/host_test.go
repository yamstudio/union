package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"yamstudio.unicorn/deploy/internal/descriptor"
	"yamstudio.unicorn/deploy/internal/jobs"
	"yamstudio.unicorn/deploy/internal/signer"
)

// fakeExec records every command and simulates the few that change files this package reads back (groupadd, useradd, usermod,
// the user manager's bus, pg_dump output). Anything else succeeds silently unless failOn matches.
type fakeExec struct {
	t       *testing.T
	mu      sync.Mutex
	calls   []string
	stdins  map[string]string
	cfg     *Config
	failOn  func(c Cmd) error
	chowns  []string
	listing string // output of `podman images`
	mount   string // output of `findmnt`: the data disk's mount options
	project string // output of `lsattr -d -p`
}

func (f *fakeExec) Run(ctx context.Context, c Cmd) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := c.Name + " " + strings.Join(c.Args, " ")
	f.calls = append(f.calls, line)
	if c.Stdin != nil {
		b, _ := io.ReadAll(c.Stdin)
		if f.stdins == nil {
			f.stdins = map[string]string{}
		}
		f.stdins[line] = string(b)
	}
	if f.failOn != nil {
		if err := f.failOn(c); err != nil {
			return nil, err
		}
	}
	switch c.Name {
	case "findmnt":
		return []byte(f.mount), nil
	case "lsattr":
		return []byte(f.project), nil
	case "useradd":
		uid := c.Args[1]
		name := c.Args[len(c.Args)-1]
		appendFile(f.t, f.cfg.PasswdFile, fmt.Sprintf("%s:x:%s:%s::/home/%s:/usr/sbin/nologin\n", name, uid, c.Args[3], name))
		n, _ := strconv.Atoi(uid)
		os.MkdirAll(filepath.Join(f.cfg.UserRunRoot, strconv.Itoa(n)), 0o755)
		os.WriteFile(filepath.Join(f.cfg.UserRunRoot, strconv.Itoa(n), "bus"), nil, 0o600)
	case "usermod":
		if c.Args[0] != "--add-subuids" {
			return nil, nil
		}
		name := c.Args[len(c.Args)-1]
		rng := c.Args[1]
		lo, _, _ := strings.Cut(rng, "-")
		appendFile(f.t, f.cfg.SubUIDFile, fmt.Sprintf("%s:%s:%d\n", name, lo, f.cfg.SubIDSize))
		appendFile(f.t, f.cfg.SubGIDFile, fmt.Sprintf("%s:%s:%d\n", name, lo, f.cfg.SubIDSize))
	case "runuser":
		if len(c.Args) > 3 && c.Args[3] == "pg_dump" && c.Stdout != nil {
			io.WriteString(c.Stdout, "DUMP")
		}
		if strings.Contains(line, "podman load") {
			return []byte("Loaded image: localhost/app:v1\n"), nil
		}
		if strings.Contains(line, "podman images") {
			return []byte(f.listing), nil
		}
		if strings.Contains(line, "podman image inspect") {
			return []byte(strings.Repeat("ab", 32) + "\n"), nil
		}
	}
	return nil, nil
}

func appendFile(t *testing.T, p, s string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString(s)
}

func (f *fakeExec) has(sub string) bool {
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

func newSys(t *testing.T, mods ...func(*Config)) (*System, *fakeExec, Config) {
	t.Helper()
	root := t.TempDir()
	j := func(p string) string { return filepath.Join(root, p) }
	fx := &fakeExec{t: t}
	cfg := Defaults("example.com", fx)
	cfg.AppsDir, cfg.RunDir, cfg.ConfDir, cfg.UnitDir, cfg.TmpfilesDir = j("srv"), j("run/apps"), j("etc/apps"), j("etc/user"), j("etc/tmpfiles.d")
	cfg.EdgeDir, cfg.DumpDir, cfg.UIDDir, cfg.PGSocketDir, cfg.HomeRoot, cfg.UserRunRoot = j("edge.d"), j("dumps"), j("uids"), j("pg"), j("home"), j("run/user")
	cfg.PasswdFile, cfg.SubUIDFile, cfg.SubGIDFile = j("passwd"), j("subuid"), j("subgid")
	cfg.NftDir, cfg.ScratchDir, cfg.QuotaMount = j("etc/nft.d"), j("scratch"), j("data")
	cfg.ProbeTimeout, cfg.StartTimeout = 1500*time.Millisecond, time.Second
	cfg.AzureDir, cfg.AzureListPath = j("run/azure"), j("etc/azure/apps.json") // never the real ones
	for _, m := range mods {
		m(&cfg)
	}
	for _, d := range []string{"etc/tmpfiles.d", "etc/user", "etc/apps", "srv", "run/apps", "edge.d"} {
		os.MkdirAll(j(d), 0o755)
	}
	os.WriteFile(cfg.PasswdFile, []byte("root:x:0:0:root:/root:/bin/bash\npostgres:x:106:110::/var/lib/postgresql:/bin/bash\nwww-data:x:33:33::/var/www:/usr/sbin/nologin\n"), 0o644)
	cfg.Chown = func(p string, uid, gid int) error {
		fx.chowns = append(fx.chowns, fmt.Sprintf("%s %d %d", filepath.Base(p), uid, gid))
		return nil
	}
	fx.cfg = &cfg
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s, fx, cfg
}

func desc(label string) descriptor.Descriptor {
	return descriptor.Descriptor{Label: label, HealthPath: "/health", MemoryMiB: 256, Database: "postgres", Migrate: "/app/migrate"}
}

var image = strings.Repeat("ab", 32)

func TestNewRefusesBadConfig(t *testing.T) {
	_, fx, cfg := newSys(t)
	for name, mut := range map[string]func(*Config){
		"no exec":         func(c *Config) { c.Exec = nil },
		"domain":          func(c *Config) { c.Domain = "a/b" },
		"uid range":       func(c *Config) { c.UIDMin = 0 },
		"subid overlap":   func(c *Config) { c.SubIDBase = 25000 },
		"subid overflow":  func(c *Config) { c.SubIDBase = 4_000_000_000 },
		"relative path":   func(c *Config) { c.EdgeDir = "edge.d" },
		"path with space": func(c *Config) { c.AppsDir = "/srv/my apps" },
		"unclean path":    func(c *Config) { c.RunDir = "/run/apps/../x" },
		"pids":            func(c *Config) { c.PidsLimit = 1 },
	} {
		c := cfg
		c.Exec = fx
		mut(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestEverythingRefusesBadLabelsBeforeRunningAnything(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	for _, l := range []string{"", "a", "Root", "x;rm", "../etc", "a b", "deploy", "1abc", "a\nb", strings.Repeat("a", 30), "x'y"} {
		d := desc("okname")
		d.Label = l
		errs := []error{
			s.EnsureUser(ctx, l), s.EnsureDatabase(ctx, l), s.Dump(ctx, l), s.Stop(ctx, l),
			s.Migrate(ctx, l, image, d, nil), s.Start(ctx, l, image, d, nil), s.WriteEdge(ctx, l, d), s.Probe(ctx, l, d),
		}
		_, err := s.Load(ctx, l, "/nonexistent")
		errs = append(errs, err)
		for i, e := range errs {
			if e == nil {
				t.Errorf("label %q: call %d accepted", l, i)
			}
		}
	}
	if len(fx.calls) != 0 {
		t.Fatalf("commands ran for bad labels: %v", fx.calls)
	}
}

func TestNoCommandEverRunsThroughAShell(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	d := desc("web-a")
	_ = s.EnsureUser(ctx, "web-a")
	_ = s.EnsureDatabase(ctx, "web-a")
	_ = s.Dump(ctx, "web-a")
	_, _ = s.Load(ctx, "web-a", writeTemp(t, "x"))
	_ = s.Migrate(ctx, "web-a", image, d, map[string]string{"APP_X": "1"})
	_ = s.Start(ctx, "web-a", image, d, nil)
	_ = s.Stop(ctx, "web-a")
	_ = s.WriteEdge(ctx, "web-a", d)
	for _, c := range fx.calls {
		f := strings.Fields(c)
		for i, w := range f {
			base := filepath.Base(w)
			if (i == 0 || (i > 0 && (f[i-1] == "--" || f[i-1] == "env"))) && (base == "sh" || base == "bash" || base == "zsh" || base == "dash") {
				t.Errorf("shell in %q", c)
			}
			if w == "-c" && i > 0 && strings.HasSuffix(f[i-1], "sh") {
				t.Errorf("shell -c in %q", c)
			}
		}
	}
}

func writeTemp(t *testing.T, s string) string {
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	os.WriteFile(p, []byte(s), 0o600)
	return p
}

func TestEnsureUserAllocatesStableUIDsAndSubIDs(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureUser(ctx, "budget"); err != nil {
		t.Fatal(err)
	}
	pw, _ := os.ReadFile(cfg.PasswdFile)
	if !strings.Contains(string(pw), "web-a:x:20000:20000:") || !strings.Contains(string(pw), "budget:x:20001:20001:") {
		t.Fatalf("passwd: %s", pw)
	}
	su, _ := os.ReadFile(cfg.SubUIDFile)
	if !strings.Contains(string(su), "web-a:1000000:65536") || !strings.Contains(string(su), "budget:1065536:65536") {
		t.Fatalf("subuid: %s", su)
	}
	// Idempotent: a second call neither creates nor re-adds anything.
	n := len(fx.calls)
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	for _, c := range fx.calls[n:] {
		if strings.HasPrefix(c, "useradd") || strings.HasPrefix(c, "groupadd") || strings.HasPrefix(c, "usermod") {
			t.Errorf("repeat created again: %s", c)
		}
	}
	// The tmpfiles drop-in gives the socket directory to the namespace user and the edge group.
	tf, _ := os.ReadFile(filepath.Join(cfg.TmpfilesDir, "union-web-a.conf"))
	if !strings.Contains(string(tf), "2750 web-a union-edge") {
		t.Fatalf("tmpfiles: %s", tf)
	}
	// A rebuilt OS disk (empty passwd, recorded uids kept) gives every label its old uid back, whatever order they return in.
	os.WriteFile(cfg.PasswdFile, []byte("root:x:0:0::/root:/bin/bash\n"), 0o644)
	os.Remove(cfg.SubUIDFile)
	os.Remove(cfg.SubGIDFile)
	if err := s.EnsureUser(ctx, "budget"); err != nil {
		t.Fatal(err)
	}
	pw, _ = os.ReadFile(cfg.PasswdFile)
	if !strings.Contains(string(pw), "budget:x:20001:20001:") {
		t.Fatalf("budget lost its uid: %s", pw)
	}
	if err := s.EnsureUser(ctx, "newer"); err != nil {
		t.Fatal(err)
	}
	pw, _ = os.ReadFile(cfg.PasswdFile)
	if !strings.Contains(string(pw), "newer:x:20002:") {
		t.Fatalf("a new label must not take a recorded uid: %s", pw)
	}
}

func TestEnsureUserNeverAdoptsASystemAccount(t *testing.T) {
	s, fx, _ := newSys(t)
	for _, l := range []string{"root", "postgres", "www-data"} {
		if err := s.EnsureUser(context.Background(), l); err == nil {
			t.Errorf("%s: adopted a system account", l)
		}
	}
	for _, c := range fx.calls {
		if strings.HasPrefix(c, "loginctl") || strings.HasPrefix(c, "install") {
			t.Errorf("acted on a system account: %s", c)
		}
	}
}

func TestEnsureUserExhaustion(t *testing.T) {
	s, _, cfg := newSys(t)
	cfg2 := cfg
	cfg2.UIDMax = cfg.UIDMin
	s2, err := New(cfg2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.EnsureUser(context.Background(), "first"); err != nil {
		t.Fatal(err)
	}
	if err := s2.EnsureUser(context.Background(), "second"); err == nil {
		t.Fatal("allocated past the range")
	}
	_ = s
}

func TestEnsureDatabasePassesTheLabelAsAVariable(t *testing.T) {
	s, fx, _ := newSys(t)
	if err := s.EnsureDatabase(context.Background(), "web-a"); err != nil {
		t.Fatal(err)
	}
	c := fx.calls[0]
	if !strings.HasPrefix(c, "runuser -u postgres -- psql") || !strings.Contains(c, "-v label=web-a") {
		t.Fatalf("call: %s", c)
	}
	sql := fx.stdins[c]
	for _, want := range []string{"%I", ":'label'", "REVOKE CONNECT", "FROM PUBLIC", `\gexec`} {
		if !strings.Contains(sql, want) {
			t.Errorf("sql lacks %q", want)
		}
	}
	if strings.Contains(sql, "web-a") {
		t.Error("the label is spliced into the SQL text")
	}
}

func TestDumpKeepsTheNewestAndDropsFailures(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if err := s.Dump(ctx, "web-a"); err != nil {
			t.Fatal(err)
		}
	}
	ents, _ := os.ReadDir(filepath.Join(cfg.DumpDir, "web-a"))
	if len(ents) != cfg.KeepDumps {
		t.Fatalf("kept %d dumps", len(ents))
	}
	fi, _ := ents[0].Info()
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("dump mode %v", fi.Mode().Perm())
	}
	b, _ := os.ReadFile(filepath.Join(cfg.DumpDir, "web-a", ents[0].Name()))
	if string(b) != "DUMP" {
		t.Errorf("dump content %q", b)
	}
	// pg_dump needs pg_roles, which is closed to app roles, so it runs as the superuser; --no-acl keeps the closed catalogs' ACLs out of
	// the dump so that the restore, which runs as the role, can replay it.
	if !fx.has("runuser -u postgres -- pg_dump --format=custom --no-password --no-acl --dbname web-a") {
		t.Errorf("unexpected dump command: %v", fx.calls)
	}
	fx.failOn = func(c Cmd) error {
		if len(c.Args) > 3 && c.Args[3] == "pg_dump" {
			return fmt.Errorf("boom")
		}
		return nil
	}
	if err := s.Dump(ctx, "web-a"); err == nil {
		t.Fatal("a failed dump succeeded")
	}
	after, _ := os.ReadDir(filepath.Join(cfg.DumpDir, "web-a"))
	if len(after) != cfg.KeepDumps {
		t.Fatalf("a failed dump left a file, or pruned: %d", len(after))
	}
}

func TestLoadReturnsTheImageIDAndFeedsTheArchiveOnStdin(t *testing.T) {
	s, fx, _ := newSys(t)
	if err := s.EnsureUser(context.Background(), "web-a"); err != nil {
		t.Fatal(err)
	}
	id, err := s.Load(context.Background(), "web-a", writeTemp(t, "archive-bytes"))
	if err != nil || id != image {
		t.Fatalf("id %q err %v", id, err)
	}
	var loadLine string
	for c := range fx.stdins {
		if strings.Contains(c, "podman load") {
			loadLine = c
		}
	}
	if fx.stdins[loadLine] != "archive-bytes" || strings.Contains(loadLine, "a.tar.gz") {
		t.Fatalf("the archive must arrive on stdin, not by path: %q", loadLine)
	}
	if !strings.Contains(loadLine, "runuser -u web-a -- env XDG_RUNTIME_DIR=") {
		t.Fatalf("load must run as the namespace user: %s", loadLine)
	}
}

func TestLoadRefusesStrangeOutput(t *testing.T) {
	s, fx, _ := newSys(t)
	s.EnsureUser(context.Background(), "web-a")
	for _, out := range []string{"", "Loaded image: -rf", "Loaded image: a b", "Loaded image: $(x)"} {
		out := out
		fx.failOn = nil
		s.cfg.Exec = execFunc(func(c Cmd) ([]byte, error) {
			if strings.Contains(strings.Join(c.Args, " "), "podman load") {
				return []byte(out), nil
			}
			return nil, nil
		})
		if _, err := s.Load(context.Background(), "web-a", writeTemp(t, "x")); err == nil {
			t.Errorf("accepted %q", out)
		}
	}
	// The id from `podman image inspect` must itself be a 64-hex id.
	s.cfg.Exec = execFunc(func(c Cmd) ([]byte, error) {
		j := strings.Join(c.Args, " ")
		if strings.Contains(j, "podman load") {
			return []byte("Loaded image: localhost/x:1"), nil
		}
		return []byte("not-an-id"), nil
	})
	if _, err := s.Load(context.Background(), "web-a", writeTemp(t, "x")); err == nil {
		t.Error("accepted a bad image id")
	}
}

type execFunc func(c Cmd) ([]byte, error)

func (f execFunc) Run(_ context.Context, c Cmd) ([]byte, error) { return f(c) }

func TestUnitIsHardenedAndBuiltFromValidatedValuesOnly(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	s.EnsureUser(ctx, "web-a")
	d := desc("web-a")
	d.MemoryMiB = 192
	if err := s.Start(ctx, "web-a", image, d, map[string]string{"APP_TENANT": "t-1", "ASPNETCORE_ENVIRONMENT": "Production"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(cfg.UnitDir, "union-web-a.service"))
	if err != nil {
		t.Fatal(err)
	}
	u := string(b)
	if !strings.Contains(u, "\nConditionUser=web-a\n") {
		t.Errorf("the unit is not pinned to its own user's manager\n%s", u)
	}
	for _, want := range []string{
		"--read-only", "--cap-drop=all", "--security-opt=no-new-privileges", "--userns=keep-id", "--umask=0007",
		"--memory=192m", "--memory-swap=192m", "--pids-limit=256", "--env-file=" + filepath.Join(cfg.ConfDir, "web-a.env"),
		"--volume=" + filepath.Join(cfg.AppsDir, "web-a") + ":/data:rw", "--volume=" + filepath.Join(cfg.RunDir, "web-a") + ":/run/app:rw",
		"--volume=" + cfg.PGSocketDir + ":" + cfg.PGSocketDir + ":ro", "--env=APP_SOCKET=/run/app/app.sock", "--env=PGUSER=web-a", "Restart=on-failure", " " + image + "\n",
	} {
		if strings.HasPrefix(want, "--") {
			// a flag must be a whole argument: "--read-only-off" is not "--read-only"
			if !slices.Contains(strings.Fields(u), want) {
				t.Errorf("unit lacks the argument %q\n%s", want, u)
			}
		} else if !strings.Contains(u, want) {
			t.Errorf("unit lacks %q\n%s", want, u)
		}
	}
	for _, bad := range []string{"--privileged", "--network=host", "--pid=", "--ipc=", "--cap-add", "--device", "--security-opt=seccomp", "--security-opt=label=disable"} {
		if strings.Contains(u, bad) {
			t.Errorf("unit has %q", bad)
		}
	}
	if strings.Count(u, "ExecStart=") != 1 || strings.Contains(u, "ExecStartPre") {
		t.Error("unit has more than one command")
	}
	if len(fx.chowns) == 0 || fx.chowns[0] != "web-a.env 0 20000" {
		t.Errorf("env file ownership: %v", fx.chowns)
	}
	env, _ := os.ReadFile(filepath.Join(cfg.ConfDir, "web-a.env"))
	if string(env) != "APP_TENANT=t-1\nASPNETCORE_ENVIRONMENT=Production\n" {
		t.Errorf("env file: %q", env)
	}
	if fi, _ := os.Stat(filepath.Join(cfg.ConfDir, "web-a.env")); fi.Mode().Perm() != 0o640 {
		t.Errorf("env mode %v", fi.Mode().Perm())
	}
	if _, err := os.Lstat(filepath.Join(cfg.UnitDir, "default.target.wants", "union-web-a.service")); err != nil {
		t.Errorf("not enabled: %v", err)
	}
}

func TestStartRefusesAnythingNotValidated(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	s.EnsureUser(ctx, "web-a")
	n := len(fx.calls)
	bad := map[string]func(*descriptor.Descriptor, *string, map[string]string){
		"image name":      func(d *descriptor.Descriptor, i *string, e map[string]string) { *i = "localhost/app:v1" },
		"image upper":     func(d *descriptor.Descriptor, i *string, e map[string]string) { *i = strings.ToUpper(image) },
		"image injection": func(d *descriptor.Descriptor, i *string, e map[string]string) { *i = image + " --privileged" },
		"label mismatch":  func(d *descriptor.Descriptor, i *string, e map[string]string) { d.Label = "other" },
		"memory low":      func(d *descriptor.Descriptor, i *string, e map[string]string) { d.MemoryMiB = 1 },
		"database":        func(d *descriptor.Descriptor, i *string, e map[string]string) { d.Database = "mysql" },
		"health path":     func(d *descriptor.Descriptor, i *string, e map[string]string) { d.HealthPath = "/a b" },
		"env newline":     func(d *descriptor.Descriptor, i *string, e map[string]string) { e["APP_X"] = "1\nPATH=/evil" },
		"env key":         func(d *descriptor.Descriptor, i *string, e map[string]string) { e["PATH"] = "/evil" },
		"env key lower":   func(d *descriptor.Descriptor, i *string, e map[string]string) { e["app_x"] = "1" },
		"env nonascii":    func(d *descriptor.Descriptor, i *string, e map[string]string) { e["APP_X"] = "é" },
	}
	for name, mut := range bad {
		d, i, e := desc("web-a"), image, map[string]string{}
		mut(&d, &i, e)
		if err := s.Start(ctx, "web-a", i, d, e); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if err := s.Migrate(ctx, "web-a", i, d, e); err == nil {
			t.Errorf("%s: migrate accepted", name)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.UnitDir, "union-web-a.service")); err == nil {
		t.Error("a unit was written for refused input")
	}
	for _, c := range fx.calls[n:] {
		if strings.Contains(c, "systemctl") || strings.Contains(c, "podman") {
			t.Errorf("ran after refusal: %s", c)
		}
	}
}

func TestMigrateRunsWithNoNetworkAsTheNamespaceUser(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	s.EnsureUser(ctx, "web-a")
	if err := s.Migrate(ctx, "web-a", image, desc("web-a"), map[string]string{"APP_FAIL_MIGRATE": "1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.cfg.ConfDir, "web-a.env")); err == nil {
		t.Error("a migration wrote the running app's environment file")
	}
	if b, _ := os.ReadFile(filepath.Join(s.cfg.ConfDir, "web-a.migrate.env")); string(b) != "APP_FAIL_MIGRATE=1\n" {
		t.Errorf("migrate env: %q", b)
	}
	var c string
	for _, x := range fx.calls {
		if strings.Contains(x, "podman run") {
			c = x
		}
	}
	for _, want := range []string{"runuser -u web-a --", "--network=none", "--read-only", "--cap-drop=all", "--entrypoint=/app/migrate", "--env-file=" + filepath.Join(s.cfg.ConfDir, "web-a.migrate.env"), "--memory=256m", " " + image} {
		if !strings.Contains(c, want) {
			t.Errorf("migrate call lacks %q: %s", want, c)
		}
	}
	d := desc("web-a")
	d.Migrate = ""
	if err := s.Migrate(ctx, "web-a", image, d, nil); err == nil {
		t.Error("migrate without a path")
	}
}

func TestStopDisablesAtBoot(t *testing.T) {
	s, _, cfg := newSys(t)
	ctx := context.Background()
	s.EnsureUser(ctx, "web-a")
	s.Start(ctx, "web-a", image, desc("web-a"), nil)
	if err := s.Stop(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(cfg.UnitDir, "default.target.wants", "union-web-a.service")); err == nil {
		t.Error("still enabled")
	}
	if err := s.Stop(ctx, "web-a"); err != nil {
		t.Errorf("stopping twice: %v", err)
	}
}

func serveSocket(t *testing.T, cfg Config, label string, h http.HandlerFunc) {
	t.Helper()
	dir := filepath.Join(cfg.RunDir, label)
	os.MkdirAll(dir, 0o755)
	l, err := net.Listen("unix", filepath.Join(dir, "app.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
}

func TestProbe(t *testing.T) {
	s, _, cfg := newSys(t)
	s.EnsureUser(context.Background(), "web-a")
	var host, proto atomicStr
	status := 200
	serveSocket(t, cfg, "web-a", func(w http.ResponseWriter, r *http.Request) {
		host.set(r.Host)
		proto.set(r.Header.Get("X-Forwarded-Proto"))
		if r.URL.Path == "/signin" {
			w.WriteHeader(200) // where a sign-in redirect would lead: reachable, and still not "healthy"
			return
		}
		if r.URL.Path != "/health" {
			w.WriteHeader(404)
			return
		}
		if status == 302 {
			w.Header().Set("Location", "/signin")
		}
		w.WriteHeader(status)
	})
	if err := s.Probe(context.Background(), "web-a", desc("web-a")); err != nil {
		t.Fatal(err)
	}
	if host.get() != "web-a.example.com" || proto.get() != "https" {
		t.Errorf("probe sent host %q proto %q", host.get(), proto.get())
	}
	status = 500
	start := time.Now()
	if err := s.Probe(context.Background(), "web-a", desc("web-a")); err == nil {
		t.Fatal("500 passed")
	}
	if time.Since(start) < time.Second {
		t.Error("gave up before the timeout")
	}
	status = 302
	if err := s.Probe(context.Background(), "web-a", desc("web-a")); err == nil {
		t.Fatal("a sign-in redirect counted as healthy")
	}
	if err := s.Probe(context.Background(), "gone", desc("gone")); err == nil {
		t.Fatal("no socket passed")
	}
}

type atomicStr struct {
	mu sync.Mutex
	v  string
}

func (a *atomicStr) set(s string) { a.mu.Lock(); a.v = s; a.mu.Unlock() }
func (a *atomicStr) get() string  { a.mu.Lock(); defer a.mu.Unlock(); return a.v }

func TestWriteEdgeValidatesBeforeReloadAndRestores(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	d := desc("web-a")
	path := filepath.Join(cfg.EdgeDir, "web-a.conf")
	if err := s.WriteEdge(ctx, "web-a", d); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	blk := string(b)
	for _, want := range []string{"server_name web-a.example.com;", "$ssl_client_verify != SUCCESS", "return 444", "proxy_pass http://unix:" + filepath.Join(cfg.RunDir, "web-a", "app.sock") + ";", "proxy_set_header Host $host;"} {
		if !strings.Contains(blk, want) {
			t.Errorf("block lacks %q\n%s", want, blk)
		}
	}
	// nginx -t ran before the reload.
	ti, ri := -1, -1
	for i, c := range fx.calls {
		if c == "nginx -t" && ti < 0 {
			ti = i
		}
		if c == "systemctl reload nginx" && ri < 0 {
			ri = i
		}
	}
	if ti < 0 || ri < 0 || ti > ri {
		t.Fatalf("order: %v", fx.calls)
	}
	// Unchanged: no second test, no second reload.
	n := len(fx.calls)
	if err := s.WriteEdge(ctx, "web-a", d); err != nil || len(fx.calls) != n {
		t.Errorf("repeat acted: %v %v", err, fx.calls[n:])
	}
	// A failing test restores the previous block and never reloads.
	fx.failOn = func(c Cmd) error {
		if c.Name == "nginx" {
			return fmt.Errorf("bad")
		}
		return nil
	}
	d2 := d
	d2.Label = "web-a"
	os.WriteFile(path, []byte("# old block\n"), 0o644)
	n = len(fx.calls)
	if err := s.WriteEdge(ctx, "web-a", d); err == nil {
		t.Fatal("invalid config accepted")
	}
	if b, _ := os.ReadFile(path); string(b) != "# old block\n" {
		t.Errorf("previous block not restored: %q", b)
	}
	for _, c := range fx.calls[n:] {
		if strings.Contains(c, "reload") {
			t.Errorf("reloaded an invalid config: %s", c)
		}
	}
	// A first block that fails leaves nothing behind.
	if err := s.WriteEdge(ctx, "budget", desc("budget")); err == nil {
		t.Fatal("accepted")
	}
	if _, err := os.Stat(filepath.Join(cfg.EdgeDir, "budget.conf")); err == nil {
		t.Error("failed first block left in place")
	}
	// A failing reload restores and reloads again.
	fx.failOn = func(c Cmd) error {
		if c.Name == "systemctl" && len(c.Args) > 0 && c.Args[0] == "reload" {
			return fmt.Errorf("bad")
		}
		return nil
	}
	n = len(fx.calls)
	if err := s.WriteEdge(ctx, "web-a", d); err == nil {
		t.Fatal("reload failure accepted")
	}
	if b, _ := os.ReadFile(path); string(b) != "# old block\n" {
		t.Errorf("not restored after reload failure: %q", b)
	}
	reloads := 0
	for _, c := range fx.calls[n:] {
		if strings.Contains(c, "reload") {
			reloads++
		}
	}
	if reloads != 2 {
		t.Errorf("reloads %d", reloads)
	}
}

func TestWriteEdgeBlockHasNothingFromTheCaller(t *testing.T) {
	s, _, cfg := newSys(t)
	d := desc("web-a")
	d.PublicPaths = []string{"/icon.png"}
	d.HealthPath = "/h"
	if err := s.WriteEdge(context.Background(), "web-a", d); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(cfg.EdgeDir, "web-a.conf"))
	if strings.Contains(string(b), "icon") || strings.Contains(string(b), "/h") {
		t.Errorf("descriptor text reached the edge block:\n%s", b)
	}
}

func TestHasImageAndActiveAskTheNamespaceUsersOwnManager(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	if s.HasImage(ctx, "web-a", image) || s.Active(ctx, "web-a") {
		t.Fatal("answered yes for a user that does not exist")
	}
	if len(fx.calls) != 0 {
		t.Fatalf("commands ran without a user: %v", fx.calls)
	}
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	fx.calls = nil
	if !s.HasImage(ctx, "web-a", image) || !s.Active(ctx, "web-a") {
		t.Fatal("no")
	}
	joined := strings.Join(fx.calls, "\n")
	for _, want := range []string{"runuser -u web-a -- env", "podman image exists -- " + image, "systemctl --user is-active --quiet -- union-web-a.service"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in\n%s", want, joined)
		}
	}
	// a failing command means "no", never a panic or a yes
	fx.failOn = func(Cmd) error { return fmt.Errorf("exit 1") }
	if s.HasImage(ctx, "web-a", image) || s.Active(ctx, "web-a") {
		t.Fatal("a failure counted as present")
	}
}

func TestHasImageRefusesNamesAndNonIDs(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	s.EnsureUser(ctx, "web-a")
	fx.calls = nil
	for _, img := range []string{"", "latest", "localhost/app:v1", "sha256:" + image, image[:63], "--all"} {
		if s.HasImage(ctx, "web-a", img) {
			t.Errorf("%q accepted", img)
		}
	}
	if s.HasImage(ctx, "Bad;Label", image) || s.Active(ctx, "Bad;Label") || len(fx.calls) != 0 {
		t.Fatalf("bad label reached the host: %v", fx.calls)
	}
}

func TestUsageSumsRegularFilesAndNeverFollowsLinks(t *testing.T) {
	s, _, cfg := newSys(t)
	ctx := context.Background()
	st := filepath.Join(cfg.HomeRoot, "web-a", ".local", "share", "containers")
	os.MkdirAll(filepath.Join(st, "a", "b"), 0o755)
	os.WriteFile(filepath.Join(st, "a", "b", "f"), make([]byte, 1000), 0o644)
	os.WriteFile(filepath.Join(st, "g"), make([]byte, 24), 0o644)
	big := filepath.Join(t.TempDir(), "big")
	os.WriteFile(big, make([]byte, 1<<20), 0o644)
	os.Symlink(big, filepath.Join(st, "link"))
	os.Symlink(filepath.Dir(big), filepath.Join(st, "dirlink"))
	os.MkdirAll(filepath.Join(cfg.AppsDir, "web-a"), 0o755)
	os.WriteFile(filepath.Join(cfg.AppsDir, "web-a", "d"), make([]byte, 77), 0o644)
	// More names for a file add nothing: in the same directory, in another one, and in the data directory.
	for _, l := range [][2]string{
		{filepath.Join(st, "a", "b", "f"), filepath.Join(st, "a", "b", "f2")},
		{filepath.Join(st, "a", "b", "f"), filepath.Join(st, "f3")},
		{filepath.Join(cfg.AppsDir, "web-a", "d"), filepath.Join(cfg.AppsDir, "web-a", "d2")},
	} {
		if err := os.Link(l[0], l[1]); err != nil {
			t.Fatal(err)
		}
	}
	store, data, err := s.Usage(ctx, "web-a")
	if err != nil || store != 1024 || data != 77 {
		t.Fatalf("%d %d %v", store, data, err)
	}
	if store, data, err = s.Usage(ctx, "nobody"); err != nil || store != 0 || data != 0 {
		t.Fatalf("missing trees: %d %d %v", store, data, err)
	}
	if _, _, err := s.Usage(ctx, "Bad;x"); err == nil {
		t.Fatal("bad label accepted")
	}
}

func TestPruneRemovesEverythingButTheKeptImagesAndNeverForces(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	s.EnsureUser(ctx, "web-a")
	keep := strings.Repeat("ab", 32)
	old := strings.Repeat("cd", 32)
	fx.failOn = nil
	fx.listing = "sha256:" + keep + "\n" + old + "\nnot-an-id\n"
	fx.calls = nil
	if err := s.Prune(ctx, "web-a", []string{keep}); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(fx.calls, "\n")
	if !strings.Contains(joined, "podman rmi -- "+old) || strings.Contains(joined, "rmi -- "+keep) || strings.Contains(joined, "not-an-id") {
		t.Fatalf("%s", joined)
	}
	// A kept image may be untagged (a newer load took its tag), so nothing may remove images by their being untagged.
	if strings.Contains(joined, "image prune") || strings.Contains(joined, "system prune") {
		t.Fatalf("a prune that does not honour keep: %s", joined)
	}
	if strings.Contains(joined, "rmi --force") || strings.Contains(joined, "rmi -f") {
		t.Fatalf("an image was forced out: %s", joined)
	}
	if err := s.Prune(ctx, "web-a", []string{"latest"}); err == nil {
		t.Fatal("a non-id keep entry accepted")
	}
	if err := s.Prune(ctx, "Bad;x", nil); err == nil {
		t.Fatal("bad label accepted")
	}
}

func TestEnsureUserRefusesInconsistentRecords(t *testing.T) {
	ctx := context.Background()
	t.Run("account uid differs from the record", func(t *testing.T) {
		s, _, cfg := newSys(t)
		os.MkdirAll(cfg.UIDDir, 0o700)
		os.WriteFile(filepath.Join(cfg.UIDDir, "web-a"), []byte("20001\n"), 0o600)
		appendFile(t, cfg.PasswdFile, "web-a:x:20005:20005::/home/web-a:/usr/sbin/nologin\n")
		// everything else about the account is in order, so only the record mismatch can refuse it
		os.MkdirAll(filepath.Join(cfg.UserRunRoot, "20005"), 0o755)
		os.WriteFile(filepath.Join(cfg.UserRunRoot, "20005", "bus"), nil, 0o600)
		if err := s.EnsureUser(ctx, "web-a"); err == nil {
			t.Fatal("an account whose uid differs from its record was adopted")
		}
	})
	for _, rec := range []string{"5\n", "29999999\n", "x\n", "19999\n", "30000\n"} {
		s, _, cfg := newSys(t)
		os.MkdirAll(cfg.UIDDir, 0o700)
		os.WriteFile(filepath.Join(cfg.UIDDir, "web-a"), []byte(rec), 0o600)
		if err := s.EnsureUser(ctx, "web-a"); err == nil || !strings.Contains(err.Error(), "bad uid record") {
			t.Errorf("record %q: %v", strings.TrimSpace(rec), err)
		}
	}
	for _, rec := range []string{"20000\n", "29999\n"} { // the range's own ends are valid
		s, _, cfg := newSys(t)
		os.MkdirAll(cfg.UIDDir, 0o700)
		os.WriteFile(filepath.Join(cfg.UIDDir, "web-a"), []byte(rec), 0o600)
		if err := s.EnsureUser(ctx, "web-a"); err != nil {
			t.Errorf("record %q: %v", strings.TrimSpace(rec), err)
		}
	}
}

func TestNewUIDSkipsAccountsAlreadyInTheRange(t *testing.T) {
	s, _, cfg := newSys(t)
	appendFile(t, cfg.PasswdFile, "stray:x:20000:20000::/home/stray:/usr/sbin/nologin\n") // unrecorded, but the uid is taken
	if err := s.EnsureUser(context.Background(), "web-a"); err != nil {
		t.Fatal(err)
	}
	pw, _ := os.ReadFile(cfg.PasswdFile)
	if !strings.Contains(string(pw), "web-a:x:20001:") {
		t.Fatalf("%s", pw)
	}
}

func TestEnsureUserRepairsAMissingSubGIDRange(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	s.EnsureUser(ctx, "web-a")
	os.Remove(cfg.SubGIDFile) // only the gid side lost
	fx.calls = nil
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	if !fx.has("usermod --add-subuids 1000000-1065535 --add-subgids 1000000-1065535 web-a") {
		t.Fatalf("not repaired: %v", fx.calls)
	}
}

func TestEnsureUserDirectories(t *testing.T) {
	s, fx, cfg := newSys(t)
	s.EnsureUser(context.Background(), "web-a")
	if !fx.has("install -d -m 0700 -o web-a -g web-a " + filepath.Join(cfg.AppsDir, "web-a")) {
		t.Fatalf("the data directory is not private to its user: %v", fx.calls)
	}
}

func TestEnsureUserRefusesAStorageDriverItDoesNotKnow(t *testing.T) {
	_, fx, cfg := newSys(t)
	cfg.Exec = fx
	cfg.StorageDriver = "zfs\n[storage.options]"
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureUser(context.Background(), "web-a"); err == nil || !strings.Contains(err.Error(), "storage driver") {
		t.Fatalf("%v", err)
	}
	for _, c := range fx.calls {
		if strings.Contains(c, "storage.conf") {
			t.Fatalf("a storage configuration was written: %s", c)
		}
	}
}

func TestHostRefusesATraversingHealthPath(t *testing.T) {
	s, fx, _ := newSys(t)
	s.EnsureUser(context.Background(), "web-a")
	fx.calls = nil
	d := desc("web-a")
	for _, p := range []string{"/..", "/a/../b", "//x"} {
		d.HealthPath = p
		if err := s.Probe(context.Background(), "web-a", d); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Errorf("%q: %v", p, err)
		}
		if err := s.Start(context.Background(), "web-a", image, d, nil); err == nil {
			t.Errorf("start accepted %q", p)
		}
	}
}

func TestMigrateArgumentsFollowTheImageAsSeparateWords(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	s.EnsureUser(ctx, "web-a")
	d := desc("web-a")
	d.MigrateArgs = []string{"up", "--target=latest"}
	if err := s.Migrate(ctx, "web-a", image, d, nil); err != nil {
		t.Fatal(err)
	}
	var c string
	for _, x := range fx.calls {
		if strings.Contains(x, "podman run") {
			c = x
		}
	}
	if !strings.HasSuffix(c, "--entrypoint=/app/migrate "+image+" up --target=latest") {
		t.Errorf("arguments are not after the image: %s", c)
	}
	for _, bad := range [][]string{{"a b"}, {"$(x)"}, {"a;b"}, {`"q"`}, {""}, {"1", "2", "3", "4", "5", "6", "7", "8", "9"}} {
		d.MigrateArgs = bad
		if err := s.Migrate(ctx, "web-a", image, d, nil); err == nil {
			t.Errorf("argument list %q accepted", bad)
		}
	}
	d.Migrate, d.MigrateArgs = "", []string{"up"}
	if err := okDesc(d); err == nil {
		t.Error("arguments without a migrate path accepted")
	}
}

func TestMigrateOutputReachesTheJobLogNotThePlatformWording(t *testing.T) {
	s, fx, _ := newSys(t)
	s.EnsureUser(context.Background(), "web-a")
	fx.failOn = func(c Cmd) error {
		if strings.Contains(strings.Join(c.Args, " "), "podman run") {
			return &ExecError{Name: "runuser", Err: errors.New("exit status 3"), Stderr: "relation \"x\" does not exist"}
		}
		return nil
	}
	var got []string
	ctx := jobs.WithLog(context.Background(), func(t string) { got = append(got, t) })
	if err := s.Migrate(ctx, "web-a", image, desc("web-a"), nil); err == nil {
		t.Fatal("a failing migration succeeded")
	}
	if len(got) != 1 || got[0] != `relation "x" does not exist` || strings.Contains(got[0], "exit status") || strings.Contains(got[0], "runuser") {
		t.Fatalf("log %q", got)
	}
}

func TestLogsReadTheNamespaceUsersOwnJournal(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	s.EnsureUser(ctx, "web-a")
	s.Logs(ctx, "web-a")
	if !fx.has("runuser -u web-a -- env") || !fx.has("journalctl --user --unit union-web-a.service --lines 60 --no-pager --output cat") {
		t.Errorf("%v", fx.calls)
	}
	if got := s.Logs(ctx, "Bad;Label"); got != "" {
		t.Errorf("bad label read a journal: %q", got)
	}
}

func TestAppLearnsItsPublicURLAndPassesNoClientChain(t *testing.T) {
	s, _, cfg := newSys(t)
	ca, err := s.containerArgs("web-a", image, desc("web-a"), "/x.env")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(ca, " "), "--env=APP_PUBLIC_URL=https://web-a."+cfg.Domain) {
		t.Errorf("no public url: %v", ca)
	}
	if err := s.WriteEdge(context.Background(), "web-a", desc("web-a")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(cfg.EdgeDir, "web-a.conf"))
	if strings.Contains(string(b), "$http_x_forwarded_for") || !strings.Contains(string(b), "X-Forwarded-For $union_client_ip") || !strings.Contains(string(b), "X-Real-IP $union_client_ip") {
		t.Errorf("the edge passes a client-supplied chain:\n%s", b)
	}
}

func TestEnvKeysMayBeMixedCaseAfterThePrefix(t *testing.T) {
	if err := okEnv(map[string]string{"DOTNET_gcConcurrent": "0", "DOTNET_TieredPGO": "0"}); err != nil {
		t.Fatal(err)
	}
	if err := okEnv(map[string]string{"FOO_bar": "1"}); err == nil {
		t.Fatal("an unprefixed key was accepted")
	}
}

func TestDatabaseSizeAndLoginHoldPassTheLabelAsAVariable(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	fx.failOn = func(c Cmd) error { return nil }
	if _, err := s.DatabaseSize(ctx, "web-a"); err == nil {
		t.Error("an empty answer was taken for a size") // the fake prints nothing
	}
	last := func() string { // the stdin of the most recent psql call (every call has the same command line, so the map holds only the latest)
		for line, in := range fx.stdins {
			if strings.Contains(line, "label=web-a") && !strings.Contains(line, "-A -t") {
				return line + "\n" + in
			}
		}
		return ""
	}
	if err := s.SetLogin(ctx, "web-a", false); err != nil {
		t.Fatal(err)
	}
	hold := last()
	if err := s.SetLogin(ctx, "web-a", true); err != nil {
		t.Fatal(err)
	}
	release := last()
	if !strings.Contains(hold, "NOLOGIN") || strings.Contains(release, "NOLOGIN") || !strings.Contains(release, "LOGIN") {
		t.Errorf("hold %q release %q", hold, release)
	}
	for _, x := range []string{hold, release} {
		if x == "" || !strings.Contains(x, "label=web-a") || !strings.Contains(x, "%I") || strings.Contains(strings.SplitN(x, "\n", 2)[1], "web-a") {
			t.Errorf("label spliced or call missing: %q", x)
		}
	}
	if !strings.Contains(hold, "pg_terminate_backend") {
		t.Error("a held role keeps its sessions")
	}
	if s.SetLogin(ctx, "Bad;Label", false) == nil {
		t.Error("bad label accepted")
	}
}

func TestRestoreRunsAsTheRoleInOneTransactionFromStdin(t *testing.T) {
	s, fx, cfg := newSys(t)
	dump := filepath.Join(t.TempDir(), "x.dump")
	os.WriteFile(dump, []byte("DUMP"), 0o600)
	if err := s.Restore(context.Background(), "web-a", dump); err != nil {
		t.Fatal(err)
	}
	want := "runuser -u web-a -- pg_restore --no-password --host " + cfg.PGSocketDir + " --dbname web-a --single-transaction --clean --if-exists --no-owner --exit-on-error"
	if !fx.has(want) || fx.has("-u postgres -- pg_restore") {
		t.Errorf("%v", fx.calls)
	}
	if fx.stdins[want] != "DUMP" {
		t.Errorf("the dump was not fed on stdin: %q", fx.stdins[want])
	}
	for _, bad := range []string{"relative.dump", "/a b.dump", "/a/../b.dump", "/x;y"} {
		if s.Restore(context.Background(), "web-a", bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if s.Restore(context.Background(), "web-a", filepath.Join(t.TempDir(), "missing")) == nil {
		t.Error("a missing dump was restored")
	}
}

func TestBatchClassLimitsAreSetByRootAndRemovedWithTheClass(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	member := filepath.Join(cfg.NftDir, "20000.nft")
	unit := func() string {
		b, err := os.ReadFile(s.unitPath("web-a"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// A web app: no limits file, no firewall change, the unit as it has always been.
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, desc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	if fx.has("nft ") || fx.has("set-property") {
		t.Errorf("a web app changed host limits: %v", fx.calls)
	}
	if u := unit(); !strings.Contains(u, "TimeoutStopSec=30\n") || strings.Contains(u, "LimitNOFILE") || strings.Contains(u, "oom-score") {
		t.Errorf("web unit: %s", u)
	}

	d := desc("web-a")
	d.Class, d.StopSeconds, d.MemoryMiB = descriptor.ClassBatch, 90, 1024
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, d, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(member); string(b) != "add element inet union batch_uids { 20000 }\n" {
		t.Errorf("set member file: %q", b)
	}
	if !fx.has("systemctl set-property user-20000.slice CPUWeight=50 CPUQuota=100%") || !fx.has("nft add element inet union batch_uids { 20000 }") {
		t.Errorf("limits not applied: %v", fx.calls)
	}
	for _, want := range []string{"TimeoutStopSec=90\n", "LimitNOFILE=16384\n", "--oom-score-adj=500", "--memory=1024m"} {
		if !strings.Contains(unit(), want) {
			t.Errorf("batch unit lacks %q: %s", want, unit())
		}
	}

	// Back to web (a rollback does this): both go away.
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, desc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(member); !os.IsNotExist(err) {
		t.Errorf("%s is still there", member)
	}
	reset := false
	for _, c := range fx.calls {
		reset = reset || c == "systemctl set-property user-20000.slice CPUWeight= CPUQuota="
	}
	if !reset || !fx.has("nft delete element inet union batch_uids { 20000 }") {
		t.Errorf("limits not removed: %v", fx.calls)
	}
}

func TestAFailedFirewallChangeStopsTheStart(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	fx.failOn = func(c Cmd) error {
		if c.Name == "nft" {
			return errors.New("no")
		}
		return nil
	}
	d := desc("web-a")
	d.Class = descriptor.ClassBatch
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, d, nil); err == nil {
		t.Fatal("started without its limits")
	}
	if fx.has("restart") {
		t.Error("the service was restarted anyway")
	}
}

func TestClassAndStopTimeoutAreCheckedAtTheHost(t *testing.T) {
	s, _, _ := newSys(t)
	for name, mut := range map[string]func(*descriptor.Descriptor){
		"class":         func(d *descriptor.Descriptor) { d.Class = "root" },
		"stop negative": func(d *descriptor.Descriptor) { d.StopSeconds = -1 },
		"stop too long": func(d *descriptor.Descriptor) { d.StopSeconds = 91 },
	} {
		d := desc("web-a")
		mut(&d)
		if _, err := s.ContainerArgs("web-a", image, d, "/etc/x.env"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func (f *fakeExec) index(sub string) int {
	for i, c := range f.calls {
		if strings.Contains(c, sub) {
			return i
		}
	}
	return -1
}

func TestScratchNeedsADiskWithQuotas(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	fx.mount = "rw,relatime,discard\n"
	d := desc("web-a")
	d.ScratchGiB = 40
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, d, nil); !errors.Is(err, ErrNoQuota) {
		t.Fatalf("%v", err)
	}
	if fx.has("restart") || fx.has("setquota") {
		t.Errorf("%v", fx.calls)
	}
	// An app that asks for none runs as it always did.
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, desc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	if fx.has("setquota") || fx.has("chattr") {
		t.Errorf("limits on a disk without quotas: %v", fx.calls)
	}
}

func TestDiskLimits(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	fx.mount = "rw,relatime,prjquota\n"
	fx.project = "    0 --------------e------- /x\n"
	data, scratch := filepath.Join(cfg.AppsDir, "web-a"), filepath.Join(cfg.ScratchDir, "web-a")
	d := desc("web-a")
	d.ScratchGiB = 40
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, d, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"find " + data + " -xdev -type f -exec chattr -p 120000 {} +",
		"find " + data + " -xdev -depth -type d -exec chattr -p 120000 +P {} +",
		"setquota -P 120000 0 5242880 0 500000 " + cfg.QuotaMount,
		"-o web-a -g web-a " + scratch,
		"find " + scratch + " -xdev -depth -type d -exec chattr -p 20000 +P {} +",
		"setquota -P 20000 0 41943040 0 1000000 " + cfg.QuotaMount,
	} {
		if !fx.has(want) {
			t.Errorf("missing %q in %v", want, fx.calls)
		}
	}
	if stop, tag := fx.index("systemctl --user stop"), fx.index("chattr"); stop < 0 || stop > tag {
		t.Error("existing files were tagged while the app could still be running")
	}
	unit, _ := os.ReadFile(s.unitPath("web-a"))
	for _, want := range []string{"--volume=" + scratch + ":/scratch:rw", "--env=APP_SCRATCH=/scratch"} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit lacks %q", want)
		}
	}

	// Already tagged: the limits are set again, nothing is stopped or walked.
	fx.project = "120000 --------------e----P-- " + data + "\n"
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, desc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	if fx.has("chattr") || !fx.has("setquota -P 120000 0 5242880") {
		t.Errorf("%v", fx.calls)
	}

	// A version without scratch gives the space back.
	if err := os.MkdirAll(filepath.Join(scratch, "left"), 0o700); err != nil {
		t.Fatal(err)
	}
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, desc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Error("scratch is still there")
	}
	if !fx.has("setquota -P 20000 0 0 0 0 " + cfg.QuotaMount) {
		t.Errorf("%v", fx.calls)
	}
}

func TestTheMigrationGetsNoScratch(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	d := desc("web-a")
	d.ScratchGiB = 5
	fx.calls = nil
	if err := s.Migrate(ctx, "web-a", image, d, nil); err != nil {
		t.Fatal(err)
	}
	if fx.has(":/scratch") {
		t.Errorf("%v", fx.calls)
	}
}

func TestTheOldVersionStopsFirstAndNothingOfItIsLeft(t *testing.T) {
	s, fx, _ := newSys(t)
	ctx := context.Background()
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, desc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	stop, reload := fx.index("systemctl --user stop"), fx.index("systemctl --user daemon-reload")
	if stop < 0 || reload < 0 || stop > reload {
		t.Errorf("the running version must stop under its own unit: %v", fx.calls)
	}
	unit, _ := os.ReadFile(s.unitPath("web-a"))
	if !strings.Contains(string(unit), "\nExecStopPost=-/usr/bin/podman rm --force --ignore --time=0 union-web-a\n") {
		t.Errorf("a container that outlives the stop would keep serving: %s", unit)
	}
}

// ---- token files for Azure access -------------------------------------------------------------------------------------------

const signerLine = "union-fed:x:995:995::/nonexistent:/usr/sbin/nologin\n"

func azureDesc(label string) descriptor.Descriptor {
	d := desc(label)
	d.Azure = true
	return d
}

func TestAnAppThatAsksGetsATokenDirectoryAndAReadOnlyMount(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	appendFile(t, cfg.PasswdFile, signerLine)
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.AzureDir, "web-a")
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, azureDesc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	tf, err := os.ReadFile(filepath.Join(cfg.TmpfilesDir, "union-web-a-azure.conf"))
	if err != nil || !strings.Contains(string(tf), "d "+dir+" 2750 union-fed web-a -\n") {
		t.Fatalf("tmpfiles entry %q %v", tf, err)
	}
	if !fx.has("systemd-tmpfiles --create "+filepath.Join(cfg.TmpfilesDir, "union-web-a-azure.conf")) || !fx.has("install -d -m 0755 -o root -g root "+cfg.AzureDir) {
		t.Errorf("%v", fx.calls)
	}
	// The directory exists before the app is (re)started, and after the old version has stopped.
	if stop, mk, restart := fx.index("systemctl --user stop"), fx.index("systemd-tmpfiles --create "+filepath.Join(cfg.TmpfilesDir, "union-web-a-azure")), fx.index("systemctl --user restart"); !(stop < mk && mk < restart) {
		t.Errorf("order: stop %d, token dir %d, restart %d", stop, mk, restart)
	}
	unit, _ := os.ReadFile(s.unitPath("web-a"))
	for _, want := range []string{"--volume=" + dir + ":/run/azure:ro", "--env=AZURE_FEDERATED_TOKEN_FILE=/run/azure/token"} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit lacks %q", want)
		}
	}
	// The app's own settings cannot name the file: only the platform sets it, and the env check refuses a key like it.
	if err := s.Start(ctx, "web-a", image, azureDesc("web-a"), map[string]string{"AZURE_FEDERATED_TOKEN_FILE": "/data/x"}); err == nil {
		t.Error("the app could set the token file path")
	}
}

func TestAnAppThatStopsAskingLosesTheDirectoryAndItsToken(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	appendFile(t, cfg.PasswdFile, signerLine)
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx, "web-a", image, azureDesc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.AzureDir, "web-a")
	if err := os.MkdirAll(dir, 0o750); err != nil { // the signer's side: the real tmpfiles run is faked
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(cfg.AzureDir, "web-b")
	if err := os.MkdirAll(other, 0o750); err != nil {
		t.Fatal(err)
	}
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, desc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("the token directory is still there")
	}
	if _, err := os.Stat(filepath.Join(cfg.TmpfilesDir, "union-web-a-azure.conf")); !os.IsNotExist(err) {
		t.Error("the tmpfiles entry is still there, so the directory would return at boot")
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("another app's directory was removed")
	}
	unit, _ := os.ReadFile(s.unitPath("web-a"))
	if strings.Contains(string(unit), "azure") || strings.Contains(string(unit), "AZURE") {
		t.Errorf("the unit still mentions Azure:\n%s", unit)
	}
	// An app that never asked is not troubled either way.
	if err := s.Start(ctx, "web-a", image, desc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
}

func TestAHostWithoutASignerRefusesBeforeChangingAnything(t *testing.T) {
	s, fx, cfg := newSys(t) // no signer user in passwd
	ctx := context.Background()
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	fx.calls = nil
	if err := s.Start(ctx, "web-a", image, azureDesc("web-a"), nil); !errors.Is(err, ErrNoAzure) {
		t.Fatalf("%v", err)
	}
	if fx.has("restart") || fx.has("tmpfiles") {
		t.Errorf("%v", fx.calls)
	}
	if _, err := os.Stat(s.unitPath("web-a")); !os.IsNotExist(err) {
		t.Error("a unit was written")
	}
	if err := s.AzureReady(ctx); !errors.Is(err, ErrNoAzure) {
		t.Errorf("ready: %v", err)
	}
	// An app that does not ask runs as before.
	if err := s.Start(ctx, "web-a", image, desc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	_ = cfg
}

func TestTheSignersUserCannotBeANamespaceAccount(t *testing.T) {
	s, _, cfg := newSys(t)
	appendFile(t, cfg.PasswdFile, "union-fed:x:20500:20500::/home/union-fed:/bin/bash\n")
	if err := s.AzureReady(context.Background()); err == nil || errors.Is(err, ErrNoAzure) {
		t.Fatalf("a namespace uid was taken for the signer: %v", err)
	}
}

func TestTheMigrationGetsNoTokenFile(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	appendFile(t, cfg.PasswdFile, signerLine)
	if err := s.EnsureUser(ctx, "web-a"); err != nil {
		t.Fatal(err)
	}
	fx.calls = nil
	if err := s.Migrate(ctx, "web-a", image, azureDesc("web-a"), nil); err != nil {
		t.Fatal(err)
	}
	if fx.has("/run/azure") || fx.has("AZURE_") {
		t.Errorf("%v", fx.calls)
	}
}

func TestTheSignersListIsWrittenAsRootsFileWithTheSignersGroup(t *testing.T) {
	s, fx, cfg := newSys(t)
	ctx := context.Background()
	oid := "11111111-1111-4111-8111-111111111111"
	// No signer: an empty list is nothing to do, a list with an app is an error.
	if err := s.SetAzureApps(ctx, nil); err != nil {
		t.Fatalf("empty list on a host without a signer: %v", err)
	}
	if err := s.SetAzureApps(ctx, []signer.App{{Label: "web-a", OID: oid}}); !errors.Is(err, ErrNoAzure) {
		t.Fatalf("%v", err)
	}
	appendFile(t, cfg.PasswdFile, signerLine)
	if err := os.MkdirAll(filepath.Dir(cfg.AzureListPath), 0o750); err != nil { // `install -d` is faked
		t.Fatal(err)
	}
	if err := s.SetAzureApps(ctx, []signer.App{{Label: "web-a", OID: oid}}); err != nil {
		t.Fatal(err)
	}
	if !fx.has("install -d -m 0750 -o root -g union-fed " + filepath.Dir(cfg.AzureListPath)) {
		t.Errorf("%v", fx.calls)
	}
	var owned bool
	for _, c := range fx.chowns {
		owned = owned || strings.HasSuffix(c, " 0 995")
	}
	if !owned {
		t.Errorf("the list was not given to root with the signer's group: %v", fx.chowns)
	}
	apps, err := signer.ReadList(cfg.AzureListPath, os.Geteuid())
	if err != nil || len(apps) != 1 || apps[0].Label != "web-a" || apps[0].OID != oid {
		t.Fatalf("%v %v", apps, err)
	}
}

func TestNewRefusesABadSignerUserOrPath(t *testing.T) {
	_, _, cfg := newSys(t)
	cfg.AzureUser = "Union Fed"
	if _, err := New(cfg); err == nil {
		t.Error("a bad signer user was accepted")
	}
	cfg.AzureUser = "union-fed"
	cfg.AzureDir = "relative/run"
	if _, err := New(cfg); err == nil {
		t.Error("a relative token directory was accepted")
	}
	cfg.AzureDir = ""
	if _, err := New(cfg); err != nil {
		t.Errorf("no token directory means no signer, which is allowed: %v", err)
	}
}
