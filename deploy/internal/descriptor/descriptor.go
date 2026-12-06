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
	Database    string // "postgres" or "none"
	Migrate     string // absolute path in the image, or empty
	PublicPaths []string
}

var (
	healthRE  = regexp.MustCompile(`^/[A-Za-z0-9._~/-]{0,64}$`)
	migrateRE = regexp.MustCompile(`^/[A-Za-z0-9._/-]{1,128}$`)
	// Public paths are limited to static icons and the manifest (risk R5): a mistake here would expose data without sign-in.
	publicRE = regexp.MustCompile(`^/[A-Za-z0-9._~-]{1,64}\.(png|ico|svg|jpg|webmanifest)$`)
)

const (
	prefix           = "union."
	maxPublicPaths   = 8
	DefaultMemoryMiB = 256
)

var known = map[string]bool{"label": true, "port-kind": true, "health-path": true, "memory": true, "database": true, "migrate": true, "public-paths": true}

// ErrInvalid wraps every descriptor refusal.
var ErrInvalid = errors.New("invalid descriptor")

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// FromLabels validates image labels. Any union.* key outside the contract is refused so a typo cannot silently weaken a setting.
// maxMemoryMiB is the platform cap: a larger request is clamped, never granted.
func FromLabels(labels map[string]string, maxMemoryMiB int) (Descriptor, error) {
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
		if !migrateRE.MatchString(v) || strings.Contains(v, "..") || strings.Contains(v, "//") {
			return Descriptor{}, bad("migrate")
		}
		d.Migrate = v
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
