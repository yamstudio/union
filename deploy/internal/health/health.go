// Package health is the host's aggregate status. healthd (root, on a timer) runs the checks and writes one word to a world-readable
// file; the deploy parser reads that file to answer GET /healthz with a bare 200 or 503. No tenant name reaches the file or the
// endpoint: per-app detail goes to the journal only.
package health

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Result is one check's outcome. Fatal failures make the host unhealthy; the others only degrade (logged, not exposed).
type Result struct {
	Name   string
	OK     bool
	Fatal  bool
	Detail string // operator log only
}

// Check runs one test.
type Check func(ctx context.Context) Result

// Run executes the checks and returns the overall verdict: true only if no fatal check failed.
func Run(ctx context.Context, checks []Check) (healthy bool, results []Result) {
	healthy = true
	for _, c := range checks {
		r := c(ctx)
		results = append(results, r)
		if !r.OK && r.Fatal {
			healthy = false
		}
	}
	return healthy, results
}

// Write stores the verdict atomically: "ok" or "unhealthy" plus a newline, mode 0644.
func Write(path string, healthy bool) error {
	word := "ok\n"
	if !healthy {
		word = "unhealthy\n"
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".health-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(word); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Reader answers the API's health question from the file: healthy only if it says "ok" and is not older than MaxAge (a dead healthd
// must not read as healthy forever).
type Reader struct {
	Path   string
	MaxAge time.Duration
	Now    func() time.Time
}

// Healthy implements api.Healthy.
func (r *Reader) Healthy() bool {
	fi, err := os.Stat(r.Path)
	if err != nil {
		return false
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	if now().Sub(fi.ModTime()) > r.MaxAge {
		return false
	}
	b, err := os.ReadFile(r.Path)
	return err == nil && strings.TrimSpace(string(b)) == "ok"
}

// ---- checks ------------------------------------------------------------------------------------------------------------------

// FreeSpace fails when less than minPct percent of the filesystem at path is free (fatal: a full disk stops deployments and Postgres).
func FreeSpace(name, path string, minPct float64, statfs func(string) (free, total uint64, err error)) Check {
	return func(context.Context) Result {
		free, total, err := statfs(path)
		if err != nil || total == 0 {
			return Result{Name: name, Fatal: true, Detail: "cannot stat"}
		}
		pct := float64(free) / float64(total) * 100
		return Result{Name: name, OK: pct >= minPct, Fatal: true, Detail: fmt.Sprintf("%.0f%% free", pct)}
	}
}

// Command runs a fixed command and passes when it exits zero. Used for `pg_isready` and the failed-unit count.
func Command(name string, fatal bool, run func(ctx context.Context) error) Check {
	return func(ctx context.Context) Result {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := run(cctx); err != nil {
			return Result{Name: name, Fatal: fatal, Detail: err.Error()}
		}
		return Result{Name: name, OK: true, Fatal: fatal}
	}
}

// CertDays fails when the origin certificate has fewer than min days left (fatal: the edge would soon refuse every visitor).
func CertDays(name string, days func() (int, error), min int) Check {
	return func(context.Context) Result {
		d, err := days()
		if err != nil {
			return Result{Name: name, Fatal: true, Detail: "no readable certificate"}
		}
		return Result{Name: name, OK: d >= min, Fatal: true, Detail: fmt.Sprintf("%d days left", d)}
	}
}

// App asks one app's health path over its socket. Never fatal: an unhealthy app degrades only itself.
func App(label, socket, path, host string) Check {
	return func(ctx context.Context) Result {
		hc := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(c, "unix", socket)
			}, DisableKeepAlives: true}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://app"+path, nil)
		if err != nil {
			return Result{Name: "app " + label, Detail: "bad request"}
		}
		req.Host = host
		req.Header.Set("X-Forwarded-Proto", "https")
		resp, err := hc.Do(req)
		if err != nil {
			return Result{Name: "app " + label, Detail: "unreachable"}
		}
		resp.Body.Close()
		return Result{Name: "app " + label, OK: resp.StatusCode == http.StatusOK, Detail: fmt.Sprintf("status %d", resp.StatusCode)}
	}
}
