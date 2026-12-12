// Package descriptor reads and validates the app descriptor carried as OCI image labels. The archive is scanned, never extracted or
// run: the privileged helper learns the label (and so the unix user to create) from bytes it only parses, with hard limits.
package descriptor

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"yamstudio.unicorn/deploy/internal/request"
)

// Descriptor is the validated contract of one image.
type Descriptor struct {
	Label       string
	HealthPath  string
	MemoryMiB   int
	Database    string   // "postgres" or "none"
	Migrate     string   // absolute path in the image, or empty
	MigrateArgs []string // arguments handed to Migrate (at most MaxMigrateArgs, each matching MigrateArgRE)
	PublicPaths []string
	// Class is ClassWeb or ClassBatch; empty (a record written before classes existed) means web.
	Class string
	// StopSeconds is how long the app gets to shut down; zero means DefaultStopSeconds.
	StopSeconds int
	// ScratchGiB is the size of the temporary disk space the app asked for; zero means none.
	ScratchGiB int
	// Azure is set when the app asked for a federated token file, to reach Azure services as its own Entra identity.
	Azure bool
}

// Batch reports whether the app asked for the batch class: more memory and connections, and it comes after the web apps.
func (d Descriptor) Batch() bool { return d.Class == ClassBatch }

// StopTimeout is the number of seconds the app gets between the stop signal and being killed.
func (d Descriptor) StopTimeout() int {
	if d.StopSeconds == 0 {
		return DefaultStopSeconds
	}
	return d.StopSeconds
}

// Caps are the platform's maximums for one app: memory by class, and scratch space.
type Caps struct{ WebMemoryMiB, BatchMemoryMiB, ScratchGiB int }

// DefaultCaps are the platform's own.
var DefaultCaps = Caps{WebMemoryMiB: 512, BatchMemoryMiB: 1024, ScratchGiB: 40}

var (
	healthRE  = regexp.MustCompile(`^/[A-Za-z0-9._~/-]{0,64}$`)
	migrateRE = regexp.MustCompile(`^/[A-Za-z0-9._/-]{1,128}$`)
	// Public paths are limited to static icons and the manifest (risk R5): a mistake here would expose data without sign-in.
	// MigrateArgRE is the shape of one migrate argument: no whitespace, quote, backslash, dollar or percent sign, so an argument is one
	// plain token wherever it ends up. The host checks it again at the point of use.
	MigrateArgRE = regexp.MustCompile(`^[A-Za-z0-9._/=:,@+-]{1,128}$`)
	publicRE     = regexp.MustCompile(`^/[A-Za-z0-9._~-]{1,64}\.(png|ico|svg|jpg|webmanifest)$`)
)

const (
	prefix           = "union."
	maxPublicPaths   = 8
	MaxMigrateArgs   = 8
	DefaultMemoryMiB = 256
	ClassWeb         = "web"
	ClassBatch       = "batch"
	// DefaultStopSeconds and MaxStopSeconds bound union.stop-timeout. The maximum stays below the time systemd gives a whole user
	// manager to stop at shutdown.
	DefaultStopSeconds = 30
	MaxStopSeconds     = 90
)

var known = map[string]bool{"label": true, "port-kind": true, "health-path": true, "memory": true, "database": true, "migrate": true, "public-paths": true, "class": true, "stop-timeout": true, "scratch": true, "azure": true}

// ErrInvalid wraps every descriptor refusal.
var ErrInvalid = errors.New("invalid descriptor")

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// FromLabels validates image labels. Any union.* key outside the contract is refused so a typo cannot silently weaken a setting.
// caps are the platform's: a larger memory, scratch or stop timeout request is clamped, never granted.
func FromLabels(labels map[string]string, caps Caps) (Descriptor, error) {
	get := map[string]string{}
	for k, v := range labels {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		name := strings.TrimPrefix(k, prefix)
		if !known[name] {
			return Descriptor{}, bad("unknown key")
		}
		get[name] = v
	}
	d := Descriptor{HealthPath: "/health", MemoryMiB: DefaultMemoryMiB}
	if !request.ValidLabel(get["label"]) {
		return Descriptor{}, bad("label")
	}
	d.Label = get["label"]
	if pk, ok := get["port-kind"]; ok && pk != "unix" {
		return Descriptor{}, bad("port-kind")
	}
	if v, ok := get["health-path"]; ok {
		if !healthRE.MatchString(v) || strings.Contains(v, "..") || strings.Contains(v, "//") {
			return Descriptor{}, bad("health-path")
		}
		d.HealthPath = v
	}
	maxMemoryMiB := caps.WebMemoryMiB
	if v, ok := get["class"]; ok {
		switch v {
		case ClassWeb:
		case ClassBatch:
			maxMemoryMiB = caps.BatchMemoryMiB
		default:
			return Descriptor{}, bad("class")
		}
		d.Class = v
	}
	if v, ok := get["stop-timeout"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1<<20 {
			return Descriptor{}, bad("stop-timeout")
		}
		d.StopSeconds = min(n, MaxStopSeconds)
	}
	if v, ok := get["scratch"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1<<20 {
			return Descriptor{}, bad("scratch")
		}
		d.ScratchGiB = min(n, caps.ScratchGiB)
	}
	if v, ok := get["azure"]; ok {
		// Only the two spellings: a value that merely looks like yes (1, True, yes) is a mistake to refuse, not a request to grant.
		switch v {
		case "true":
			d.Azure = true
		case "false":
		default:
			return Descriptor{}, bad("azure")
		}
	}
	if v, ok := get["memory"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 32 || n > 1<<20 {
			return Descriptor{}, bad("memory")
		}
		d.MemoryMiB = min(n, maxMemoryMiB)
	}
	d.MemoryMiB = min(d.MemoryMiB, maxMemoryMiB)
	switch get["database"] {
	case "postgres", "none":
		d.Database = get["database"]
	default:
		return Descriptor{}, bad("database")
	}
	if v, ok := get["migrate"]; ok {
		path, args, err := parseMigrate(v)
		if err != nil {
			return Descriptor{}, bad("migrate")
		}
		d.Migrate, d.MigrateArgs = path, args
	}
	if v, ok := get["public-paths"]; ok && v != "" {
		parts := strings.Split(v, ",")
		if len(parts) > maxPublicPaths {
			return Descriptor{}, bad("public-paths count")
		}
		for _, p := range parts {
			if !publicRE.MatchString(p) {
				return Descriptor{}, bad("public-paths entry")
			}
			d.PublicPaths = append(d.PublicPaths, p)
		}
	}
	return d, nil
}

// parseMigrate reads union.migrate: either one absolute path, or a JSON array of strings whose first element is that path and whose
// others are its arguments. Nothing is split on spaces or run through a shell: the platform passes each element as one argument.
func parseMigrate(v string) (string, []string, error) {
	argv := []string{v}
	if strings.HasPrefix(v, "[") {
		dec := json.NewDecoder(strings.NewReader(v))
		dec.DisallowUnknownFields()
		argv = nil
		if err := dec.Decode(&argv); err != nil || dec.More() || len(argv) == 0 {
			return "", nil, errors.New("migrate json")
		}
	}
	if len(argv)-1 > MaxMigrateArgs {
		return "", nil, errors.New("migrate args count")
	}
	if !migrateRE.MatchString(argv[0]) || strings.Contains(argv[0], "..") || strings.Contains(argv[0], "//") {
		return "", nil, errors.New("migrate path")
	}
	for _, a := range argv[1:] {
		if !MigrateArgRE.MatchString(a) {
			return "", nil, errors.New("migrate arg")
		}
	}
	return argv[0], argv[1:], nil
}

// Limits bound the scan of a hostile archive.
type Limits struct {
	MaxEntries      int
	MaxDecompressed int64 // total bytes read from the decompressed stream
	MaxSmallEntry   int64 // only entries up to this size are kept (manifest and config)
	MaxKept         int64 // total kept bytes
}

// DefaultLimits suit a small web app image.
var DefaultLimits = Limits{MaxEntries: 20000, MaxDecompressed: 4 << 30, MaxSmallEntry: 1 << 20, MaxKept: 8 << 20}

var configNameRE = regexp.MustCompile(`^([0-9a-f]{64}\.json|blobs/sha256/[0-9a-f]{64})$`)

// ScanArchive reads a gzip-compressed docker-archive (podman save) and returns the image's labels. It never writes to disk and never
// follows names inside the archive: it only keeps manifest.json and candidate config entries in memory.
func ScanArchive(r io.Reader, lim Limits) (map[string]string, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, bad("not gzip")
	}
	defer gz.Close()
	body := &limitedReader{r: gz, left: lim.MaxDecompressed}
	tr := tar.NewReader(body)
	seen := map[string]bool{}
	kept := map[string][]byte{}
	var keptBytes int64
	for n := 0; ; n++ {
		if n > lim.MaxEntries {
			return nil, bad("too many entries")
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, bad("tar")
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := h.Name
		if seen[name] {
			return nil, bad("duplicate entry")
		}
		seen[name] = true
		if name != "manifest.json" && !configNameRE.MatchString(name) {
			continue
		}
		if h.Size > lim.MaxSmallEntry {
			if name == "manifest.json" {
				return nil, bad("manifest too large")
			}
			continue // a layer blob named like a config
		}
		keptBytes += h.Size
		if keptBytes > lim.MaxKept {
			return nil, bad("kept data too large")
		}
		b, err := io.ReadAll(io.LimitReader(tr, h.Size))
		if err != nil || int64(len(b)) != h.Size {
			return nil, bad("short entry")
		}
		kept[name] = b
	}
	if body.exceeded {
		return nil, bad("decompressed size")
	}
	mb, ok := kept["manifest.json"]
	if !ok {
		return nil, bad("no manifest")
	}
	var manifest []struct{ Config string }
	if err := json.Unmarshal(mb, &manifest); err != nil || len(manifest) != 1 {
		return nil, bad("manifest")
	}
	cb, ok := kept[manifest[0].Config]
	if !ok || !configNameRE.MatchString(manifest[0].Config) {
		return nil, bad("config")
	}
	var cfg struct {
		Config struct{ Labels map[string]string } `json:"config"`
	}
	if err := json.Unmarshal(cb, &cfg); err != nil {
		return nil, bad("config json")
	}
	return cfg.Config.Labels, nil
}

type limitedReader struct {
	r        io.Reader
	left     int64
	exceeded bool
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		l.exceeded = true
		return 0, errors.New("decompression limit")
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}
