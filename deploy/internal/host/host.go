// Package host is the real implementation of helper.System. Every host change is a fixed argument list run without a shell, either as
// root (user and unit management), as the namespace user (rootless podman through runuser) or as postgres. Caller-influenced values
// are validated again here, at the point of use, whoever called: a label, an image reference, a number, an environment entry.
package host

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"yamstudio.unicorn/deploy/internal/descriptor"
	"yamstudio.unicorn/deploy/internal/jobs"
	"yamstudio.unicorn/deploy/internal/request"
	"yamstudio.unicorn/deploy/internal/signer"
)

// Cmd is one command: a program and its argument list. There is no shell anywhere in this package.
type Cmd struct {
	Name   string
	Args   []string
	Stdin  io.Reader
	Stdout io.Writer // nil: captured and returned
}

// Exec runs a command to completion. The real one is OSExec; tests record the calls.
type Exec interface {
	Run(ctx context.Context, c Cmd) ([]byte, error)
}

// Config holds the host layout and limits. Every path is a root-owned location; the zero value is not usable, use Defaults.
type Config struct {
	Domain string // public wildcard domain, for example example.com

	UIDMin, UIDMax int    // namespace uids, one per label
	SubIDBase      uint32 // first sub-uid and sub-gid handed out; must lie above UIDMax
	SubIDSize      uint32 // sub-ids per namespace (65536 on a real host)
	PidsLimit      int
	KeepDumps      int // pre-migration dumps kept per namespace
	DataQuotaMiB   int // hard limit on one namespace's data directory, where the disk can enforce it

	AppsDir       string // /srv/apps: per-namespace data directories
	ScratchDir    string // /srv/scratch: per-namespace temporary space, on the data disk, never backed up
	QuotaMount    string // /var/lib/union-data: the data disk's mount; disk limits apply when it is mounted with project quotas
	RunDir        string // /run/apps: per-namespace socket directories (recreated at boot by tmpfiles.d)
	ConfDir       string // /etc/union/apps: per-namespace environment files, root-owned
	UnitDir       string // /etc/systemd/user: unit files read by every user manager
	TmpfilesDir   string // /etc/tmpfiles.d
	NftDir        string // /etc/union/nft.d: set members the firewall includes (converge's rules), so they survive a reload and a reboot
	AzureDir      string // /run/union-azure: one token directory per app that asked for one (recreated at boot by tmpfiles.d)
	AzureUser     string // union-fed: the signer's user, which owns each token directory; a host without it has no signer
	AzureListPath string // /etc/union/azure/apps.json: the apps the signer writes tokens for, root's file with the signer's group
	EdgeDir       string // /etc/union/edge.d
	DumpDir       string // pre-migration dumps, root only, on the data disk
	UIDDir        string // label to uid records, root only, on the data disk: a rebuilt OS disk gives every label its old uid back
	PGSocketDir   string // /var/run/postgresql
	PasswdFile    string // /etc/passwd
	SubUIDFile    string // /etc/subuid
	SubGIDFile    string // /etc/subgid
	HomeRoot      string // /home
	UserRunRoot   string // /run/user

	StorageDriver string // "" for the distro default, "vfs" in the nested container test
	EdgeGroup     string // group that may connect to app sockets
	ProbeTimeout  time.Duration
	StartTimeout  time.Duration // waiting for a user manager after enable-linger
	MigrateLimit  time.Duration
	LoadLimit     time.Duration

	Exec  Exec
	Chown func(path string, uid, gid int) error // nil means os.Chown; tests record instead (they do not run as root)
}

// Defaults returns the production layout for a Debian host.
func Defaults(domain string, ex Exec) Config {
	return Config{
		Domain: domain, UIDMin: 20000, UIDMax: 29999, SubIDBase: 1_000_000, SubIDSize: 65536, PidsLimit: 256, KeepDumps: 3, DataQuotaMiB: 5120,
		AppsDir: "/srv/apps", RunDir: "/run/apps", ConfDir: "/etc/union/apps", UnitDir: "/etc/systemd/user", TmpfilesDir: "/etc/tmpfiles.d",
		NftDir: "/etc/union/nft.d", ScratchDir: "/srv/scratch", QuotaMount: "/var/lib/union-data",
		AzureDir: "/run/union-azure", AzureUser: "union-fed", AzureListPath: "/etc/union/azure/apps.json",
		EdgeDir: "/etc/union/edge.d", DumpDir: "/var/lib/union/dumps", UIDDir: "/var/lib/union/uids", PGSocketDir: "/var/run/postgresql",
		PasswdFile: "/etc/passwd", SubUIDFile: "/etc/subuid", SubGIDFile: "/etc/subgid", HomeRoot: "/home", UserRunRoot: "/run/user",
		EdgeGroup: "union-edge", ProbeTimeout: 60 * time.Second, StartTimeout: 30 * time.Second, MigrateLimit: 10 * time.Minute,
		LoadLimit: 10 * time.Minute, Exec: ex,
	}
}

// System implements helper.System.
type System struct {
	cfg Config
	mu  sync.Mutex // serialises uid allocation and the shared edge directory
}

// New validates the configuration.
func New(cfg Config) (*System, error) {
	switch {
	case cfg.Exec == nil:
		return nil, errors.New("host: no executor")
	case !domainRE.MatchString(cfg.Domain):
		return nil, errors.New("host: domain")
	case cfg.UIDMin < 1000 || cfg.UIDMax < cfg.UIDMin:
		return nil, errors.New("host: uid range")
	case uint64(cfg.SubIDBase) <= uint64(cfg.UIDMax) || cfg.SubIDSize < 1000:
		return nil, errors.New("host: sub-id range")
	case uint64(cfg.SubIDBase)+uint64(cfg.UIDMax-cfg.UIDMin+1)*uint64(cfg.SubIDSize) > 1<<32-2:
		return nil, errors.New("host: sub-id range does not fit")
	case cfg.PidsLimit < 16 || cfg.KeepDumps < 1 || cfg.DataQuotaMiB < 1:
		return nil, errors.New("host: limits")
	case !groupRE.MatchString(cfg.EdgeGroup):
		return nil, errors.New("host: edge group")
	}
	if !groupRE.MatchString(cfg.AzureUser) {
		return nil, errors.New("host: signer user")
	}
	for _, p := range []string{cfg.AzureDir, cfg.AzureListPath} {
		if p != "" && (!filepath.IsAbs(p) || p != filepath.Clean(p) || strings.ContainsAny(p, " \t\n\"'\\$%;")) {
			return nil, errors.New("host: path")
		}
	}
	for _, p := range []string{cfg.AppsDir, cfg.RunDir, cfg.ConfDir, cfg.UnitDir, cfg.TmpfilesDir, cfg.NftDir, cfg.ScratchDir, cfg.QuotaMount, cfg.EdgeDir, cfg.DumpDir, cfg.UIDDir, cfg.PGSocketDir, cfg.PasswdFile, cfg.SubUIDFile, cfg.SubGIDFile, cfg.HomeRoot, cfg.UserRunRoot} {
		if !filepath.IsAbs(p) || p != filepath.Clean(p) || strings.ContainsAny(p, " \t\n\"'\\$%;") {
			return nil, errors.New("host: path")
		}
	}
	if cfg.Chown == nil {
		cfg.Chown = os.Chown
	}
	return &System{cfg: cfg}, nil
}

var (
	domainRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)
	groupRE  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	// An image is always addressed by its full id, never by a name an archive chose.
	imageIDRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// What `podman load` may print as a reference: used only to ask podman for the id.
	loadedRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,254}$`)
	// Absolute path inside the image, as the descriptor validated it.
	inImageRE = regexp.MustCompile(`^/[A-Za-z0-9._/-]{1,128}$`)
	healthRE  = regexp.MustCompile(`^/[A-Za-z0-9._~/-]{0,64}$`)
	// Mixed case after the prefix: some runtime settings are spelled that way (for example DOTNET_gcConcurrent).
	envKeyRE = regexp.MustCompile(`^(APP|ASPNETCORE|DOTNET)_[A-Za-z0-9_]{1,64}$`)
	envValRE = regexp.MustCompile(`^[\x20-\x7e]*$`)
)

// ErrInvalid is returned when a value fails the check at the point of use.
var ErrInvalid = errors.New("host: invalid value")

func invalid(what string) error { return fmt.Errorf("%w: %s", ErrInvalid, what) }

func okLabel(l string) error {
	if !request.ValidLabel(l) {
		return invalid("label")
	}
	return nil
}

func okDesc(d descriptor.Descriptor) error {
	if err := okLabel(d.Label); err != nil {
		return err
	}
	if !healthRE.MatchString(d.HealthPath) || strings.Contains(d.HealthPath, "..") || strings.Contains(d.HealthPath, "//") {
		return invalid("health path")
	}
	if d.MemoryMiB < 32 || d.MemoryMiB > 1<<20 {
		return invalid("memory")
	}
	if d.Class != "" && d.Class != descriptor.ClassWeb && d.Class != descriptor.ClassBatch {
		return invalid("class")
	}
	if d.StopSeconds < 0 || d.StopSeconds > descriptor.MaxStopSeconds {
		return invalid("stop timeout")
	}
	if d.ScratchGiB < 0 || d.ScratchGiB > 1<<20 {
		return invalid("scratch")
	}
	if d.Database != "postgres" && d.Database != "none" {
		return invalid("database")
	}
	if d.Migrate != "" && (!inImageRE.MatchString(d.Migrate) || strings.Contains(d.Migrate, "..") || strings.Contains(d.Migrate, "//")) {
		return invalid("migrate path")
	}
	if len(d.MigrateArgs) > descriptor.MaxMigrateArgs || (d.Migrate == "" && len(d.MigrateArgs) > 0) {
		return invalid("migrate args")
	}
	for _, a := range d.MigrateArgs {
		if !descriptor.MigrateArgRE.MatchString(a) {
			return invalid("migrate arg")
		}
	}
	return nil
}

func okEnv(env map[string]string) error {
	for k, v := range env {
		if !envKeyRE.MatchString(k) || len(v) > 1024 || !envValRE.MatchString(v) {
			return invalid("env entry")
		}
	}
	return nil
}

// ---- users -------------------------------------------------------------------------------------------------------------------

type account struct {
	name     string
	uid, gid int
}

// accounts reads the passwd file (not nsswitch: only local accounts count, and the file is what useradd writes).
func (s *System) accounts() ([]account, error) {
	b, err := os.ReadFile(s.cfg.PasswdFile)
	if err != nil {
		return nil, err
	}
	var out []account
	for _, ln := range strings.Split(string(b), "\n") {
		f := strings.Split(ln, ":")
		if len(f) < 4 {
			continue
		}
		uid, e1 := strconv.Atoi(f[2])
		gid, e2 := strconv.Atoi(f[3])
		if e1 == nil && e2 == nil {
			out = append(out, account{f[0], uid, gid})
		}
	}
	return out, nil
}

// lookup finds the namespace account. An account outside the namespace uid range is never a namespace, whatever its name: a label that
// equals a system account (root, postgres, www-data) must not be mistaken for one.
func (s *System) lookup(label string) (account, bool, error) {
	as, err := s.accounts()
	if err != nil {
		return account{}, false, err
	}
	for _, a := range as {
		if a.name == label {
			if a.uid < s.cfg.UIDMin || a.uid > s.cfg.UIDMax || a.gid != a.uid {
				return account{}, false, errors.New("host: label is a system account")
			}
			return a, true, nil
		}
	}
	return account{}, false, nil
}

// recordedUID returns the uid stored for label, if any.
func (s *System) recordedUID(label string) (int, bool, error) {
	b, err := os.ReadFile(filepath.Join(s.cfg.UIDDir, label))
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	u, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || u < s.cfg.UIDMin || u > s.cfg.UIDMax {
		return 0, false, errors.New("host: bad uid record")
	}
	return u, true, nil
}

// pickUID returns the uid for a new namespace: the lowest one neither in use by an account nor recorded for another label.
func (s *System) pickUID(as []account) (int, error) {
	used := map[int]bool{}
	for _, a := range as {
		used[a.uid] = true
	}
	ents, err := os.ReadDir(s.cfg.UIDDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(s.cfg.UIDDir, e.Name()))
		if err != nil {
			return 0, err
		}
		if u, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			used[u] = true
		}
	}
	for u := s.cfg.UIDMin; u <= s.cfg.UIDMax; u++ {
		if !used[u] {
			return u, nil
		}
	}
	return 0, errors.New("host: no free namespace uid")
}

func (s *System) subRange(uid int) (first, last uint32) {
	first = s.cfg.SubIDBase + uint32(uid-s.cfg.UIDMin)*s.cfg.SubIDSize
	return first, first + s.cfg.SubIDSize - 1
}

func (s *System) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return s.cfg.Exec.Run(ctx, Cmd{Name: name, Args: args})
}

// asUser runs argv as the namespace user with the environment a rootless podman and `systemctl --user` need.
func (s *System) asUser(ctx context.Context, a account, stdin io.Reader, argv ...string) ([]byte, error) {
	rt := filepath.Join(s.cfg.UserRunRoot, strconv.Itoa(a.uid))
	args := append([]string{"-u", a.name, "--", "env", "XDG_RUNTIME_DIR=" + rt, "DBUS_SESSION_BUS_ADDRESS=unix:path=" + rt + "/bus", "HOME=" + filepath.Join(s.cfg.HomeRoot, a.name)}, argv...)
	return s.cfg.Exec.Run(ctx, Cmd{Name: "runuser", Args: args, Stdin: stdin})
}

// EnsureUser creates the namespace's unix user, sub-id ranges, directories, lingering user manager and image storage settings.
func (s *System) EnsureUser(ctx context.Context, label string) error {
	if err := okLabel(label); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, found, err := s.lookup(label)
	if err != nil {
		return err
	}
	rec, haveRec, err := s.recordedUID(label)
	if err != nil {
		return err
	}
	if found && haveRec && rec != a.uid {
		return errors.New("host: account uid differs from its record")
	}
	if !found {
		uid := rec
		if !haveRec {
			as, err := s.accounts()
			if err != nil {
				return err
			}
			if uid, err = s.pickUID(as); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(s.cfg.UIDDir, 0o700); err != nil {
			return err
		}
		if err := writeIfChanged(filepath.Join(s.cfg.UIDDir, label), []byte(strconv.Itoa(uid)+"\n"), 0o600); err != nil {
			return err
		}
		if _, err := s.run(ctx, "groupadd", "--gid", strconv.Itoa(uid), label); err != nil {
			return fmt.Errorf("groupadd: %w", err)
		}
		if _, err := s.run(ctx, "useradd", "--uid", strconv.Itoa(uid), "--gid", strconv.Itoa(uid), "--create-home", "--home-dir", filepath.Join(s.cfg.HomeRoot, label),
			"--shell", "/usr/sbin/nologin", "--comment", "union namespace", label); err != nil {
			return fmt.Errorf("useradd: %w", err)
		}
		if a, found, err = s.lookup(label); err != nil || !found {
			return errors.New("host: user not created")
		}
		// useradd hands out its own default sub-id range; the namespace gets exactly the deterministic one below, so a rebuilt host
		// maps the same ids again.
		if _, err := s.run(ctx, "usermod", "--del-subuids", "0-4294967294", "--del-subgids", "0-4294967294", label); err != nil {
			return fmt.Errorf("sub-ids: %w", err)
		}
	} else if !haveRec {
		if err := os.MkdirAll(s.cfg.UIDDir, 0o700); err != nil {
			return err
		}
		if err := writeIfChanged(filepath.Join(s.cfg.UIDDir, label), []byte(strconv.Itoa(a.uid)+"\n"), 0o600); err != nil {
			return err
		}
	}
	if err := s.ensureSubIDs(ctx, a); err != nil {
		return err
	}
	home := filepath.Join(s.cfg.HomeRoot, label)
	data := filepath.Join(s.cfg.AppsDir, label)
	for _, d := range []struct {
		path string
		args []string
	}{
		{data, []string{"-d", "-m", "0700", "-o", label, "-g", label, data}},
		{filepath.Join(s.cfg.ConfDir), []string{"-d", "-m", "0755", "-o", "root", "-g", "root", s.cfg.ConfDir}},
	} {
		if _, err := s.run(ctx, "install", d.args...); err != nil {
			return fmt.Errorf("install %s: %w", filepath.Base(d.path), err)
		}
	}
	// The socket directory is recreated at boot from tmpfiles.d (a root-owned drop-in the user cannot alter): the namespace user owns
	// it, the edge group may traverse it, and the setgid bit gives the app's socket the edge group.
	tf := fmt.Sprintf("# managed by union\nd %s 2750 %s %s -\n", filepath.Join(s.cfg.RunDir, label), label, s.cfg.EdgeGroup)
	tfPath := filepath.Join(s.cfg.TmpfilesDir, "union-"+label+".conf")
	if err := writeIfChanged(tfPath, []byte(tf), 0o644); err != nil {
		return err
	}
	if _, err := s.run(ctx, "install", "-d", "-m", "0755", "-o", "root", "-g", "root", s.cfg.RunDir); err != nil {
		return fmt.Errorf("install run dir: %w", err)
	}
	if _, err := s.run(ctx, "systemd-tmpfiles", "--create", tfPath); err != nil {
		return fmt.Errorf("tmpfiles: %w", err)
	}
	if _, err := s.run(ctx, "loginctl", "enable-linger", label); err != nil {
		return fmt.Errorf("linger: %w", err)
	}
	if err := s.waitManager(ctx, a); err != nil {
		return err
	}
	if s.cfg.StorageDriver != "" {
		if s.cfg.StorageDriver != "vfs" {
			return invalid("storage driver")
		}
		conf := filepath.Join(home, ".config", "containers")
		if _, err := s.asUser(ctx, a, nil, "mkdir", "-p", "--", conf); err != nil {
			return fmt.Errorf("storage dir: %w", err)
		}
		if _, err := s.asUser(ctx, a, strings.NewReader("[storage]\ndriver=\""+s.cfg.StorageDriver+"\"\n"), "tee", "--", filepath.Join(conf, "storage.conf")); err != nil {
			return fmt.Errorf("storage conf: %w", err)
		}
	}
	return nil
}

func (s *System) ensureSubIDs(ctx context.Context, a account) error {
	first, last := s.subRange(a.uid)
	want := fmt.Sprintf("%s:%d:%d", a.name, first, s.cfg.SubIDSize)
	has := func(file string) (bool, error) {
		b, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		for _, ln := range strings.Split(string(b), "\n") {
			if ln == want {
				return true, nil
			}
		}
		return false, nil
	}
	u, err := has(s.cfg.SubUIDFile)
	if err != nil {
		return err
	}
	g, err := has(s.cfg.SubGIDFile)
	if err != nil {
		return err
	}
	if u && g {
		return nil
	}
	args := []string{"--add-subuids", fmt.Sprintf("%d-%d", first, last), "--add-subgids", fmt.Sprintf("%d-%d", first, last), a.name}
	if _, err := s.run(ctx, "usermod", args...); err != nil {
		return fmt.Errorf("sub-ids: %w", err)
	}
	return nil
}

// waitManager waits for the lingering user manager's runtime directory and bus.
func (s *System) waitManager(ctx context.Context, a account) error {
	bus := filepath.Join(s.cfg.UserRunRoot, strconv.Itoa(a.uid), "bus")
	deadline := time.Now().Add(s.cfg.StartTimeout)
	for {
		if _, err := os.Stat(bus); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("host: user manager did not start")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// ---- postgres ----------------------------------------------------------------------------------------------------------------

// EnsureDatabase creates the role and database named like the label and closes the database to everyone else. The label is passed as
// a psql variable and quoted by the server (format %I), never spliced into text.
func (s *System) EnsureDatabase(ctx context.Context, label string) error {
	if err := okLabel(label); err != nil {
		return err
	}
	const sql = `SELECT format('CREATE ROLE %I LOGIN', :'label') WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = :'label') \gexec
SELECT format('CREATE DATABASE %I OWNER %I', :'label', :'label') WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = :'label') \gexec
SELECT format('REVOKE CONNECT ON DATABASE %I FROM PUBLIC', :'label') \gexec
`
	_, err := s.cfg.Exec.Run(ctx, Cmd{Name: "runuser", Args: []string{"-u", "postgres", "--", "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-v", "label=" + label, "-f", "-"}, Stdin: strings.NewReader(sql)})
	if err != nil {
		return fmt.Errorf("psql: %w", err)
	}
	return nil
}

// DatabaseSize returns the bytes the namespace's database holds, as the server counts them.
func (s *System) DatabaseSize(ctx context.Context, label string) (int64, error) {
	if err := okLabel(label); err != nil {
		return 0, err
	}
	out, err := s.cfg.Exec.Run(ctx, Cmd{Name: "runuser", Args: []string{"-u", "postgres", "--", "psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-v", "label=" + label, "-f", "-"},
		Stdin: strings.NewReader("SELECT pg_database_size(:'label');\n")})
	if err != nil {
		return 0, fmt.Errorf("psql: %w", err)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New("host: unexpected database size")
	}
	return n, nil
}

// SetLogin lets the namespace's role log in (true) or stops it (false), ending its sessions. A role that cannot log in cannot write, so
// this is how a database over its cap is held until someone makes room; the data stays untouched.
func (s *System) SetLogin(ctx context.Context, label string, allow bool) error {
	if err := okLabel(label); err != nil {
		return err
	}
	sql := `SELECT format('ALTER ROLE %I NOLOGIN', :'label') WHERE EXISTS (SELECT FROM pg_roles WHERE rolname = :'label') \gexec
SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = :'label';
`
	if allow {
		sql = `SELECT format('ALTER ROLE %I LOGIN', :'label') WHERE EXISTS (SELECT FROM pg_roles WHERE rolname = :'label') \gexec
`
	}
	if _, err := s.cfg.Exec.Run(ctx, Cmd{Name: "runuser", Args: []string{"-u", "postgres", "--", "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-v", "label=" + label, "-f", "-"}, Stdin: strings.NewReader(sql)}); err != nil {
		return fmt.Errorf("psql: %w", err)
	}
	return nil
}

// Dump writes a custom-format pg_dump to a root-only file and keeps the newest few. The dump is the rollback point for a bad
// migration; it is not a backup (same disk, same host).
func (s *System) Dump(ctx context.Context, label string) error {
	_, err := s.DumpFile(ctx, label)
	return err
}

// DumpFile is Dump, and returns the path of the dump it wrote (root-only, under the dump directory).
func (s *System) DumpFile(ctx context.Context, label string) (string, error) {
	if err := okLabel(label); err != nil {
		return "", err
	}
	dir := filepath.Join(s.cfg.DumpDir, label)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	name := filepath.Join(dir, time.Now().UTC().Format(DumpTimeFormat)+".dump")
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	// As the superuser, not as the namespace's role: pg_dump reads pg_roles and pg_database, which are closed to app roles so that tenants
	// cannot list each other (DESIGN section 6), so a dump as the role fails. --no-acl leaves out the grants: a database made from
	// template1 carries the closed catalogs' changed ACLs, which a restore as the role could not replay, and an app's own database has no
	// grants beyond its owner. The restore (Restore) is the other way round: as the role, so replayed SQL never runs as the superuser.
	_, err = s.cfg.Exec.Run(ctx, Cmd{Name: "runuser", Args: []string{"-u", "postgres", "--", "pg_dump", "--format=custom", "--no-password", "--no-acl", "--dbname", label}, Stdout: f})
	cerr := f.Close()
	if err != nil || cerr != nil {
		os.Remove(name)
		return "", fmt.Errorf("pg_dump: %v %v", err, cerr)
	}
	return name, pruneDumps(dir, s.cfg.KeepDumps)
}

// DumpTimeFormat is the timestamp in a dump's file name (and so in its backup blob name).
const DumpTimeFormat = "20060102T150405.000000000Z"

// Restore loads a custom-format dump into the namespace's database as the namespace's own role, in one transaction: objects are
// dropped and recreated, and a failure leaves the database as it was. The app is not stopped; redeploy it afterwards so it starts from
// the restored state.
func (s *System) Restore(ctx context.Context, label, dump string) error {
	if err := okLabel(label); err != nil {
		return err
	}
	if !filepath.IsAbs(dump) || dump != filepath.Clean(dump) || strings.ContainsAny(dump, " \t\n\"'\\$%;") {
		return invalid("dump path")
	}
	f, err := os.Open(dump)
	if err != nil {
		return err
	}
	defer f.Close()
	// The dump is read by root and fed on stdin: the namespace role's user has no access to the root-only dump directory.
	if _, err := s.cfg.Exec.Run(ctx, Cmd{Name: "runuser", Args: []string{"-u", label, "--", "pg_restore", "--no-password", "--host", s.cfg.PGSocketDir, "--dbname", label,
		"--single-transaction", "--clean", "--if-exists", "--no-owner", "--exit-on-error"}, Stdin: f}); err != nil {
		return fmt.Errorf("pg_restore: %w", err)
	}
	return nil
}

func pruneDumps(dir string, keep int) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".dump") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names) // the timestamp sorts oldest first
	for len(names) > keep {
		if err := os.Remove(filepath.Join(dir, names[0])); err != nil {
			return err
		}
		names = names[1:]
	}
	return nil
}

// ---- images and containers ---------------------------------------------------------------------------------------------------

// Load streams the archive into the namespace user's own image store (a hostile archive can only harm its own namespace) and returns
// the image id. The archive is fed on stdin so the user needs no read access to the root-owned download.
func (s *System) Load(ctx context.Context, label, archive string) (string, error) {
	if err := okLabel(label); err != nil {
		return "", err
	}
	a, found, err := s.lookup(label)
	if err != nil || !found {
		return "", errors.New("host: no such user")
	}
	f, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	lctx, cancel := context.WithTimeout(ctx, s.cfg.LoadLimit)
	defer cancel()
	out, err := s.asUser(lctx, a, f, "podman", "load", "--quiet")
	if err != nil {
		return "", fmt.Errorf("podman load: %w", err)
	}
	ref := ""
	for _, ln := range strings.Split(string(out), "\n") {
		if r, ok := strings.CutPrefix(strings.TrimSpace(ln), "Loaded image: "); ok {
			ref = r
		} else if r, ok := strings.CutPrefix(strings.TrimSpace(ln), "Loaded image(s): "); ok {
			ref, _, _ = strings.Cut(r, ",")
		} else if strings.TrimSpace(ln) != "" {
			ref = strings.TrimSpace(ln) // --quiet prints the bare reference
		}
	}
	if !loadedRE.MatchString(ref) {
		return "", errors.New("host: unexpected load output")
	}
	if imageIDRE.MatchString(strings.TrimPrefix(ref, "sha256:")) {
		return strings.TrimPrefix(ref, "sha256:"), nil
	}
	id, err := s.asUser(ctx, a, nil, "podman", "image", "inspect", "--format", "{{.Id}}", "--", ref)
	if err != nil {
		return "", fmt.Errorf("podman inspect: %w", err)
	}
	got := strings.TrimSpace(string(id))
	if !imageIDRE.MatchString(got) {
		return "", errors.New("host: unexpected image id")
	}
	return got, nil
}

// containerArgs is the one argument list for `podman run`, used by the migration and by the unit, so the two cannot drift apart. Every
// token is built from validated values and contains no space, quote, backslash, dollar or percent sign (checked before use).
func (s *System) containerArgs(label, image string, d descriptor.Descriptor, envFile string) ([]string, error) {
	if err := okDesc(d); err != nil || d.Label != label {
		return nil, invalid("descriptor")
	}
	if !imageIDRE.MatchString(image) {
		return nil, invalid("image")
	}
	mem := strconv.Itoa(d.MemoryMiB) + "m"
	a := []string{
		"--read-only", "--cap-drop=all", "--security-opt=no-new-privileges", "--userns=keep-id", "--umask=0007",
		"--memory=" + mem, "--memory-swap=" + mem, "--pids-limit=" + strconv.Itoa(s.cfg.PidsLimit), "--tmpfs=/tmp:rw,nosuid,nodev,size=64m",
		"--volume=" + filepath.Join(s.cfg.AppsDir, label) + ":/data:rw",
		"--volume=" + filepath.Join(s.cfg.RunDir, label) + ":/run/app:rw",
		"--env-file=" + envFile,
		"--env=APP_SOCKET=/run/app/app.sock", "--env=APP_DATA=/data", "--env=APP_PUBLIC_URL=https://" + label + "." + s.cfg.Domain,
	}
	if d.ScratchGiB > 0 {
		a = append(a, "--volume="+filepath.Join(s.cfg.ScratchDir, label)+":/scratch:rw", "--env=APP_SCRATCH=/scratch")
	}
	if d.Azure {
		if s.cfg.AzureDir == "" {
			return nil, invalid("azure")
		}
		// The directory holds one file, the token, which the signer replaces by rename; the app may read it and nothing else.
		a = append(a, "--volume="+filepath.Join(s.cfg.AzureDir, label)+":/run/azure:ro", "--env=AZURE_FEDERATED_TOKEN_FILE=/run/azure/token")
	}
	if d.Batch() {
		a = append(a, "--oom-score-adj="+strconv.Itoa(batchOOMScore)) // when the host runs out of memory, batch goes first
	}
	if d.Database == "postgres" {
		a = append(a, "--volume="+s.cfg.PGSocketDir+":"+s.cfg.PGSocketDir+":ro", "--env=PGHOST="+s.cfg.PGSocketDir, "--env=PGUSER="+label, "--env=PGDATABASE="+label)
	}
	for _, t := range a {
		if strings.ContainsAny(t, " \t\n\"'\\$%;") {
			return nil, invalid("argument")
		}
	}
	return a, nil
}

// ContainerArgs returns the exact `podman run` flags the platform gives an app (the migration and the unit use the same list). It is
// exported so a tenant can run its image under them before deploying (cmd/union-contract); it runs nothing.
func (s *System) ContainerArgs(label, image string, d descriptor.Descriptor, envFile string) ([]string, error) {
	return s.containerArgs(label, image, d, envFile)
}

// writeEnv writes the caller's environment as a root-owned file the namespace group can read. Each value was validated to be printable
// ASCII, so one line holds one entry and nothing needs quoting.
func (s *System) writeEnv(a account, suffix string, env map[string]string) (string, error) {
	if err := okEnv(env); err != nil {
		return "", err
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b bytes.Buffer
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, env[k])
	}
	p := filepath.Join(s.cfg.ConfDir, a.name+suffix)
	if err := writeIfChanged(p, b.Bytes(), 0o640); err != nil {
		return "", err
	}
	if err := s.cfg.Chown(p, 0, a.gid); err != nil {
		return "", err
	}
	return p, nil
}

// Migrate runs the image's migrate executable once, with no network, as the namespace user, with the same limits as the app.
func (s *System) Migrate(ctx context.Context, label, image string, d descriptor.Descriptor, env map[string]string) error {
	a, found, err := s.lookup(label)
	if err != nil || !found {
		return errors.New("host: no such user")
	}
	// The migration has its own file: a migration that fails must not change what the running app restarts with.
	envFile, err := s.writeEnv(a, ".migrate.env", env)
	if err != nil {
		return err
	}
	// A migration gets no scratch space: it runs before the new version's storage is set up, and has nothing temporary to keep.
	md := d
	md.ScratchGiB = 0
	md.Azure = false // nor a token: a migration works on the database and needs nothing from Azure
	ca, err := s.containerArgs(label, image, md, envFile)
	if err != nil {
		return err
	}
	if d.Migrate == "" {
		return invalid("migrate path")
	}
	args := append([]string{"podman", "run", "--rm", "--replace", "--network=none", "--name=union-migrate-" + label}, ca...)
	// The arguments follow the image: podman hands them to the entrypoint as separate words, and no shell sees them.
	args = append(args, "--entrypoint="+d.Migrate, image)
	args = append(args, d.MigrateArgs...)
	mctx, cancel := context.WithTimeout(ctx, s.cfg.MigrateLimit)
	defer cancel()
	out, err := s.asUser(mctx, a, nil, args...)
	// What the migration printed goes to the caller of this job (and to nobody else), whether it passed or not.
	var ee *ExecError
	if errors.As(err, &ee) {
		jobs.Log(ctx, string(out)+"\n"+ee.Stderr)
	} else {
		jobs.Log(ctx, string(out))
	}
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

// unit renders the service file from a fixed skeleton. The only substituted values are the label, the validated argument list and
// the image id; ConditionUser keeps every other user's manager from ever starting it.
func (s *System) unit(label, image string, d descriptor.Descriptor, envFile string) (string, error) {
	ca, err := s.containerArgs(label, image, d, envFile)
	if err != nil {
		return "", err
	}
	cmd := "/usr/bin/podman run --rm --replace --name=union-" + label + " " + strings.Join(ca, " ") + " " + image
	limits := "TimeoutStopSec=" + strconv.Itoa(d.StopTimeout()) + "\n"
	if d.Batch() {
		// The rootless network helper holds a descriptor or more per connection; the default of 1024 is below the batch connection cap.
		limits += "LimitNOFILE=" + strconv.Itoa(batchNoFile) + "\n"
	}
	return "# managed by union\n[Unit]\nDescription=union app " + label + "\nConditionUser=" + label + "\n\n[Service]\nType=exec\n" +
		// The container runs in a cgroup of its own, so one that outlives the stop timeout survives systemd killing podman. It must not
		// go on serving: remove whatever is left.
		"Restart=on-failure\nRestartSec=3\n" + limits + "ExecStart=" + cmd + "\nExecStopPost=-/usr/bin/podman rm --force --ignore --time=0 union-" + label +
		"\n\n[Install]\nWantedBy=default.target\n", nil
}

// ---- resource classes --------------------------------------------------------------------------------------------------------

const (
	batchCPUWeight = 50  // half a web app's share when both want the CPU
	batchCPUQuota  = 100 // percent of one CPU: the hard cap
	batchOOMScore  = 500 // above what a user manager gives its services, so the kernel picks a batch app first
	batchNoFile    = 16384
)

// applyClass sets what the namespace user cannot set for itself: the CPU share and cap on its user slice, and its membership of the
// firewall's batch set (which gives it the higher connection cap). Both persist across a reboot. The member file also records that the
// slice has limits to take away again; a web namespace that never was batch has none, and nothing runs for it.
//
// The slice is changed with set-property, not a drop-in and a daemon-reload: a reload does not push new values to a running cgroup.
func (s *System) applyClass(ctx context.Context, a account, d descriptor.Descriptor) error {
	uid := strconv.Itoa(a.uid)
	slice := "user-" + uid + ".slice"
	member := filepath.Join(s.cfg.NftDir, uid+".nft")
	element := []string{"element", "inet", "union", "batch_uids", "{", uid, "}"}
	setSlice := func(weight, quota string) error {
		if _, err := s.run(ctx, "systemctl", "set-property", slice, "CPUWeight="+weight, "CPUQuota="+quota); err != nil {
			return fmt.Errorf("slice limits: %w", err)
		}
		return nil
	}
	nft := func(verb string) error {
		if _, err := s.run(ctx, "nft", append([]string{verb}, element...)...); err != nil {
			return fmt.Errorf("connection cap: %w", err)
		}
		return nil
	}
	if d.Batch() {
		if err := os.MkdirAll(s.cfg.NftDir, 0o755); err != nil {
			return err
		}
		if err := writeIfChanged(member, []byte("add "+strings.Join(element, " ")+"\n"), 0o644); err != nil {
			return err
		}
		if err := setSlice(strconv.Itoa(batchCPUWeight), strconv.Itoa(batchCPUQuota)+"%"); err != nil {
			return err
		}
		return nft("add")
	}
	if _, err := os.Lstat(member); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := setSlice("", ""); err != nil {
		return err
	}
	// Adding first makes the delete succeed whether or not the element is there.
	for _, verb := range []string{"add", "delete"} {
		if err := nft(verb); err != nil {
			return err
		}
	}
	return os.Remove(member)
}

// ---- disk limits -------------------------------------------------------------------------------------------------------------

// A directory's limit is an ext4 project quota: every file under it counts against one project id, whoever writes it, and a process in a
// container (its own user namespace) cannot change the id. Scratch uses the namespace uid as its id, the data directory the uid plus
// dataProject.
const (
	dataProject   = 100_000
	scratchInodes = 1_000_000
	dataInodes    = 500_000
)

// ErrNoQuota refuses an app that asks for scratch space on a host whose disk cannot limit it.
var ErrNoQuota = errors.New("host: this host has no disk quotas, so it cannot give scratch space")

// ScratchReady reports whether scratch space can be given: the data disk is mounted with project quotas.
func (s *System) ScratchReady(ctx context.Context) error {
	out, err := s.run(ctx, "findmnt", "--noheadings", "--output", "OPTIONS", "--mountpoint", s.cfg.QuotaMount)
	if err == nil {
		for _, o := range strings.Split(strings.TrimSpace(string(out)), ",") {
			if o == "prjquota" {
				return nil
			}
		}
	}
	return ErrNoQuota
}

// applyStorage limits the data directory and creates, resizes or removes the scratch directory. On a disk without quotas it does
// nothing, unless the app needs scratch.
func (s *System) applyStorage(ctx context.Context, a account, d descriptor.Descriptor) error {
	if err := s.ScratchReady(ctx); err != nil {
		if d.ScratchGiB > 0 {
			return err
		}
		return nil
	}
	if err := s.limitDir(ctx, a, filepath.Join(s.cfg.AppsDir, a.name), a.uid+dataProject, int64(s.cfg.DataQuotaMiB)<<10, dataInodes); err != nil {
		return fmt.Errorf("data limit: %w", err)
	}
	scratch := filepath.Join(s.cfg.ScratchDir, a.name)
	if d.ScratchGiB > 0 {
		if _, err := s.run(ctx, "install", "-d", "-m", "0700", "-o", a.name, "-g", a.name, scratch); err != nil {
			return fmt.Errorf("scratch dir: %w", err)
		}
		if err := s.limitDir(ctx, a, scratch, a.uid, int64(d.ScratchGiB)<<20, scratchInodes); err != nil {
			return fmt.Errorf("scratch limit: %w", err)
		}
		return nil
	}
	// A version that no longer asks for scratch gives the space back. The app is stopped first, and RemoveAll never follows a link.
	if _, err := os.Lstat(scratch); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := s.halt(ctx, a); err != nil {
		return err
	}
	if err := os.RemoveAll(scratch); err != nil {
		return fmt.Errorf("remove scratch: %w", err)
	}
	return s.setQuota(ctx, a.uid, 0, 0)
}

// limitDir puts dir and everything in it under project id and sets that project's limit.
func (s *System) limitDir(ctx context.Context, a account, dir string, id int, kib int64, inodes int) error {
	out, err := s.run(ctx, "lsattr", "-d", "-p", "--", dir)
	if err != nil {
		return fmt.Errorf("lsattr: %w", err)
	}
	// "<project> <flags> <path>"; P among the flags means new files inherit the project.
	f := strings.Fields(string(out))
	if len(f) < 2 || f[0] != strconv.Itoa(id) || !strings.Contains(f[1], "P") {
		// Files that exist already are tagged as root, so nothing of the app's may be running to swap them meanwhile.
		if err := s.halt(ctx, a); err != nil {
			return err
		}
		project := strconv.Itoa(id)
		// Only regular files and directories (never a link). Directories also pass the project on; the top one is tagged last, so an
		// interrupted run is repeated.
		if _, err := s.run(ctx, "find", dir, "-xdev", "-type", "f", "-exec", "chattr", "-p", project, "{}", "+"); err != nil {
			return fmt.Errorf("tag files: %w", err)
		}
		if _, err := s.run(ctx, "find", dir, "-xdev", "-depth", "-type", "d", "-exec", "chattr", "-p", project, "+P", "{}", "+"); err != nil {
			return fmt.Errorf("tag directories: %w", err)
		}
	}
	return s.setQuota(ctx, id, kib, inodes)
}

// setQuota sets the hard limits of a project (zero removes them).
func (s *System) setQuota(ctx context.Context, id int, kib int64, inodes int) error {
	if _, err := s.run(ctx, "setquota", "-P", strconv.Itoa(id), "0", strconv.FormatInt(kib, 10), "0", strconv.Itoa(inodes), s.cfg.QuotaMount); err != nil {
		return fmt.Errorf("setquota: %w", err)
	}
	return nil
}

// halt stops the namespace's service if it is running.
// ---- token files for Azure access ---------------------------------------------------------------------------------------------

// ErrNoAzure refuses an app that asks for a token file on a host that has no signer.
var ErrNoAzure = errors.New("host: this host has no signer, so it cannot give an app a token file")

// signerAccount finds the signer's user. It must be a system account, outside the namespace uid range, so that no label can stand in
// for it. A host without the user (or without the paths) has no signer.
func (s *System) signerAccount() (account, error) {
	if s.cfg.AzureDir == "" || s.cfg.AzureListPath == "" {
		return account{}, ErrNoAzure
	}
	as, err := s.accounts()
	if err != nil {
		return account{}, err
	}
	for _, a := range as {
		if a.name == s.cfg.AzureUser {
			if a.uid < 1 || (a.uid >= s.cfg.UIDMin && a.uid <= s.cfg.UIDMax) || a.gid < 1 {
				return account{}, errors.New("host: the signer's user is not a system account")
			}
			return a, nil
		}
	}
	return account{}, ErrNoAzure
}

// AzureReady fails when the host cannot give an app a token file.
func (s *System) AzureReady(ctx context.Context) error {
	_, err := s.signerAccount()
	return err
}

// SetAzureApps replaces the list of apps the signer writes tokens for. The file is root's and readable by the signer's group only.
func (s *System) SetAzureApps(ctx context.Context, apps []signer.App) error {
	sa, err := s.signerAccount()
	if err != nil {
		if errors.Is(err, ErrNoAzure) && len(apps) == 0 {
			return nil // nothing to list on a host that has no signer
		}
		return err
	}
	if _, err := s.run(ctx, "install", "-d", "-m", "0750", "-o", "root", "-g", s.cfg.AzureUser, filepath.Dir(s.cfg.AzureListPath)); err != nil {
		return fmt.Errorf("azure list dir: %w", err)
	}
	if s.azureListIsCurrent(apps, sa) {
		return nil
	}
	return signer.WriteList(s.cfg.AzureListPath, apps, func(tmp string) error { return s.cfg.Chown(tmp, 0, sa.gid) })
}

// azureListIsCurrent reports whether the list file already says exactly this, with the owner, group and mode it should have, so a
// pass that changes nothing writes nothing.
func (s *System) azureListIsCurrent(apps []signer.App, sa account) bool {
	want, err := signer.Encode(apps)
	if err != nil {
		return false
	}
	f, err := os.OpenFile(s.cfg.AzureListPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o640 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != 0 || int(st.Gid) != sa.gid {
		return false
	}
	have, err := io.ReadAll(io.LimitReader(f, 1<<20))
	return err == nil && bytes.Equal(bytes.TrimSuffix(have, []byte("\n")), want)
}

// applyAzure gives the app its token directory, or takes it away. The directory belongs to the signer and carries the app's group
// (setgid, mode 2750): the signer writes the token in it, the app reads it, and neither can change the other's side. It is made by a
// root-owned tmpfiles.d entry, so it comes back at boot before the app starts. An app that no longer asks has the entry and the
// directory, with whatever token it holds, removed at once.
func (s *System) applyAzure(ctx context.Context, a account, d descriptor.Descriptor) error {
	tf := filepath.Join(s.cfg.TmpfilesDir, "union-"+a.name+"-azure.conf")
	dir := filepath.Join(s.cfg.AzureDir, a.name)
	if !d.Azure {
		if err := os.Remove(tf); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if s.cfg.AzureDir == "" {
			return nil
		}
		return os.RemoveAll(dir) // never follows a link
	}
	if _, err := s.signerAccount(); err != nil {
		return err
	}
	if _, err := s.run(ctx, "install", "-d", "-m", "0755", "-o", "root", "-g", "root", s.cfg.AzureDir); err != nil {
		return fmt.Errorf("azure dir: %w", err)
	}
	line := fmt.Sprintf("# managed by union\nd %s 2750 %s %s -\n", dir, s.cfg.AzureUser, a.name)
	if err := writeIfChanged(tf, []byte(line), 0o644); err != nil {
		return err
	}
	if _, err := s.run(ctx, "systemd-tmpfiles", "--create", tf); err != nil {
		return fmt.Errorf("azure tmpfiles: %w", err)
	}
	return nil
}

func (s *System) halt(ctx context.Context, a account) error {
	if !s.Active(ctx, a.name) {
		return nil
	}
	if _, err := s.asUser(ctx, a, nil, "systemctl", "--user", "stop", "--", "union-"+a.name+".service"); err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	return nil
}

func (s *System) unitPath(label string) string {
	return filepath.Join(s.cfg.UnitDir, "union-"+label+".service")
}
func (s *System) wantsLink(label string) string {
	return filepath.Join(s.cfg.UnitDir, "default.target.wants", "union-"+label+".service")
}

// Start writes the environment file and the unit (root-owned, so the namespace user cannot alter what runs) and restarts the
// namespace's service. ConditionUser keeps every other user's manager from ever starting it.
func (s *System) Start(ctx context.Context, label, image string, d descriptor.Descriptor, env map[string]string) error {
	if err := okLabel(label); err != nil {
		return err
	}
	a, found, err := s.lookup(label)
	if err != nil || !found {
		return errors.New("host: no such user")
	}
	if d.Azure {
		if _, err := s.signerAccount(); err != nil {
			return err // before anything changes
		}
	}
	envFile, err := s.writeEnv(a, ".env", env)
	if err != nil {
		return err
	}
	text, err := s.unit(label, image, d, envFile)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.wantsLink(label)), 0o755); err != nil {
		return err
	}
	if err := writeIfChanged(s.unitPath(label), []byte(text), 0o644); err != nil {
		return err
	}
	link := s.wantsLink(label)
	if _, err := os.Lstat(link); err != nil {
		if err := os.Symlink(s.unitPath(label), link); err != nil {
			return err
		}
	}
	if err := s.applyClass(ctx, a, d); err != nil {
		return err
	}
	if err := s.applyStorage(ctx, a, d); err != nil {
		return err
	}
	unit := "union-" + label + ".service"
	// The running version stops before the new unit is loaded, so it gets the stop timeout it asked for, not the new version's.
	if err := s.halt(ctx, a); err != nil {
		return err
	}
	if err := s.applyAzure(ctx, a, d); err != nil {
		return err
	}
	if _, err := s.asUser(ctx, a, nil, "systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("daemon-reload: %w", err)
	}
	if _, err := s.asUser(ctx, a, nil, "systemctl", "--user", "restart", "--", unit); err != nil {
		return fmt.Errorf("restart: %w", err)
	}
	return nil
}

// Usage returns the bytes under the namespace user's image store and under its data directory. A file with several hard links counts
// once in each tree, as it does on the disk: some base images ship one program under a hundred names. It only reads sizes and never
// follows a symbolic link, so a tree the app controls cannot steer it elsewhere.
func (s *System) Usage(ctx context.Context, label string) (store, data int64, err error) {
	if err := okLabel(label); err != nil {
		return 0, 0, err
	}
	if store, err = treeSize(ctx, filepath.Join(s.cfg.HomeRoot, label, ".local", "share", "containers")); err != nil {
		return 0, 0, err
	}
	if data, err = treeSize(ctx, filepath.Join(s.cfg.AppsDir, label)); err != nil {
		return 0, 0, err
	}
	return store, data, nil
}

func treeSize(ctx context.Context, root string) (int64, error) {
	var n int64
	type inode struct{ dev, ino uint64 }
	counted := map[inode]bool{} // only files with more than one link
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil // a file removed during the walk
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.Type().IsRegular() {
			fi, err := d.Info()
			if err != nil {
				return nil // removed during the walk
			}
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
				id := inode{uint64(st.Dev), st.Ino}
				if counted[id] {
					return nil
				}
				counted[id] = true
			}
			n += fi.Size()
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	return n, err
}

// Prune removes every image in the namespace user's store whose id is not in keep. An image a container uses is never forced out:
// podman refuses, and the error is returned for the caller to note. There is no `podman image prune`: an app's versions usually share
// one tag, so loading a new one leaves the previous untagged, and pruning untagged images would delete the one a rollback needs. The
// listing includes untagged images, so the loop already removes every one that is not kept.
func (s *System) Prune(ctx context.Context, label string, keep []string) error {
	if err := okLabel(label); err != nil {
		return err
	}
	a, found, err := s.lookup(label)
	if err != nil || !found {
		return errors.New("host: no such user")
	}
	keepSet := map[string]bool{}
	for _, k := range keep {
		if !imageIDRE.MatchString(k) {
			return invalid("image")
		}
		keepSet[k] = true
	}
	out, err := s.asUser(ctx, a, nil, "podman", "images", "--all", "--no-trunc", "--format", "{{.Id}}")
	if err != nil {
		return fmt.Errorf("podman images: %w", err)
	}
	var firstErr error
	for _, id := range strings.Fields(string(out)) {
		id = strings.TrimPrefix(id, "sha256:")
		if !imageIDRE.MatchString(id) || keepSet[id] {
			continue
		}
		if _, err := s.asUser(ctx, a, nil, "podman", "rmi", "--", id); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("podman rmi: %w", err)
		}
	}
	return firstErr
}

// HasImage reports whether the namespace user's store holds the image. Any failure counts as absent: loading it again is idempotent.
func (s *System) HasImage(ctx context.Context, label, image string) bool {
	if okLabel(label) != nil || !imageIDRE.MatchString(image) {
		return false
	}
	a, found, err := s.lookup(label)
	if err != nil || !found {
		return false
	}
	_, err = s.asUser(ctx, a, nil, "podman", "image", "exists", "--", image)
	return err == nil
}

// Active reports whether the namespace's service is running. Any failure counts as not running.
func (s *System) Active(ctx context.Context, label string) bool {
	if okLabel(label) != nil {
		return false
	}
	a, found, err := s.lookup(label)
	if err != nil || !found {
		return false
	}
	_, err = s.asUser(ctx, a, nil, "systemctl", "--user", "is-active", "--quiet", "--", "union-"+label+".service")
	return err == nil
}

// Logs returns the last lines the namespace's service wrote (its own user journal, read as that user), or "" on any doubt. It is
// meant for the caller of a job that failed to start the service: the app's output, not the platform's.
func (s *System) Logs(ctx context.Context, label string) string {
	if okLabel(label) != nil {
		return ""
	}
	a, found, err := s.lookup(label)
	if err != nil || !found {
		return ""
	}
	out, _ := s.asUser(ctx, a, nil, "journalctl", "--user", "--unit", "union-"+label+".service", "--lines", "60", "--no-pager", "--output", "cat")
	return string(out)
}

// Stop stops the service and removes its enablement, so a deployment that never became healthy does not return at boot.
func (s *System) Stop(ctx context.Context, label string) error {
	if err := okLabel(label); err != nil {
		return err
	}
	a, found, err := s.lookup(label)
	if err != nil || !found {
		return errors.New("host: no such user")
	}
	if err := os.Remove(s.wantsLink(label)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := s.asUser(ctx, a, nil, "systemctl", "--user", "stop", "--", "union-"+label+".service"); err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	return nil
}

// Probe asks the app's own health path over its unix socket until it answers 200 or the timeout passes. The sign-in layer is never
// involved: the app serves the path itself.
func (s *System) Probe(ctx context.Context, label string, d descriptor.Descriptor) error {
	if err := okDesc(d); err != nil || d.Label != label {
		return invalid("descriptor")
	}
	sock := filepath.Join(s.cfg.RunDir, label, "app.sock")
	hc := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
			var dd net.Dialer
			return dd.DialContext(c, "unix", sock)
		}, DisableKeepAlives: true},
	}
	deadline := time.Now().Add(s.cfg.ProbeTimeout)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://app"+d.HealthPath, nil)
		if err != nil {
			return err
		}
		// As the edge would send it, so an app that insists on its own host and HTTPS accepts the probe.
		req.Host = label + "." + s.cfg.Domain
		req.Header.Set("X-Forwarded-Proto", "https")
		if resp, err := hc.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return errors.New("host: health check failed")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// ---- edge --------------------------------------------------------------------------------------------------------------------

const edgeTemplate = `# managed by union
server {
	listen 443 ssl;
	server_name %[1]s.%[2]s;
	if ($ssl_client_verify != SUCCESS) { return 444; }
	location / {
		proxy_pass http://unix:%[3]s;
		proxy_http_version 1.1;
		proxy_set_header Host $host;
		proxy_set_header X-Forwarded-Proto https;
		proxy_set_header X-Forwarded-For $union_client_ip;
		proxy_set_header X-Real-IP $union_client_ip;
		proxy_read_timeout 60s;
	}
}
`

// WriteEdge installs the namespace's server block, validates the whole configuration with nginx's own test and reloads. If the test or
// the reload fails the previous block (or none) is restored and nginx is left as it was.
func (s *System) WriteEdge(ctx context.Context, label string, d descriptor.Descriptor) error {
	if err := okDesc(d); err != nil || d.Label != label {
		return invalid("descriptor")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := filepath.Join(s.cfg.EdgeDir, label+".conf")
	block := fmt.Sprintf(edgeTemplate, label, s.cfg.Domain, filepath.Join(s.cfg.RunDir, label, "app.sock"))
	old, rerr := os.ReadFile(path)
	had := rerr == nil
	if had && string(old) == block {
		return nil
	}
	if err := os.MkdirAll(s.cfg.EdgeDir, 0o755); err != nil {
		return err
	}
	restore := func() {
		if had {
			_ = writeAtomic(path, old, 0o644)
		} else {
			_ = os.Remove(path)
		}
	}
	if err := writeAtomic(path, []byte(block), 0o644); err != nil {
		return err
	}
	if _, err := s.run(ctx, "nginx", "-t"); err != nil {
		restore()
		return errors.New("host: edge configuration does not validate")
	}
	if _, err := s.run(ctx, "systemctl", "reload", "nginx"); err != nil {
		restore()
		_, _ = s.run(ctx, "systemctl", "reload", "nginx")
		return errors.New("host: edge reload failed")
	}
	return nil
}

// ---- files -------------------------------------------------------------------------------------------------------------------

func writeIfChanged(path string, b []byte, mode os.FileMode) error {
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, b) {
		if fi, err := os.Stat(path); err == nil && fi.Mode().Perm() == mode {
			return nil
		}
	}
	return writeAtomic(path, b, mode)
}

// writeAtomic writes beside the target and renames, so a reader sees the old or the new file, never half of one. The directories are
// root-owned, so no namespace user can plant a link there.
func writeAtomic(path string, b []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	w := bufio.NewWriter(tmp)
	if _, err := w.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := w.Flush(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
