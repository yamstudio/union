// Command union-healthd runs the host's health checks once and writes the verdict for the deploy parser's /healthz. A systemd timer
// runs it every minute. Per-app results go to the journal; the public answer carries no names.
package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"yamstudio.unicorn/deploy/internal/audit"
	"yamstudio.unicorn/deploy/internal/config"
	"yamstudio.unicorn/deploy/internal/health"
	"yamstudio.unicorn/deploy/internal/host"
	"yamstudio.unicorn/deploy/internal/state"
)

func statfs(path string) (free, total uint64, err error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return 0, 0, err
	}
	return s.Bavail * uint64(s.Bsize), s.Blocks * uint64(s.Bsize), nil
}

func memory(string) (uint64, uint64, error) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	var avail, total uint64
	for _, ln := range strings.Split(string(b), "\n") {
		f := strings.Fields(ln)
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.ParseUint(f[1], 10, 64)
		switch f[0] {
		case "MemAvailable:":
			avail = n
		case "MemTotal:":
			total = n
		}
	}
	return avail, total, nil
}

func certDays(path string) func() (int, error) {
	return func() (int, error) {
		b, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		blk, _ := pem.Decode(b)
		if blk == nil {
			return 0, fmt.Errorf("not pem")
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return 0, err
		}
		return int(time.Until(c.NotAfter).Hours() / 24), nil
	}
}

// recentFailures counts failed and refused audit events of the deploy service in the last quarter hour.
func recentFailures(ctx context.Context) (int, error) {
	c := exec.CommandContext(ctx, "journalctl", "-u", "union-deploy-api", "-u", "union-deploy-helper", "--since", "-15min", "-o", "cat", "--no-pager")
	out, err := c.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := c.Start(); err != nil {
		return 0, err
	}
	n := audit.CountFailures(out)
	return n, c.Wait()
}

func main() {
	confPath := flag.String("config", "/etc/union/deploy.conf", "configuration file")
	status := flag.String("status", "/run/union/health", "status file")
	stateDir := flag.String("state", "/var/lib/union/state", "state directory")
	dbCap := flag.Int("db-cap-mib", 5120, "one namespace's database size; at the cap its role stops being able to log in (0: no check)")
	storeCap := flag.Int("store-cap-mib", 3072, "one namespace's image store; from 80% of it on it is reported (0: no check)")
	dataCap := flag.Int("data-cap-mib", 5120, "one namespace's data directory; over the cap it is reported, and the next deployment refuses (0: no check)")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, err := config.Load(*confPath)
	if err != nil {
		log.Error("config refused", "err", err.Error())
		os.Exit(1)
	}
	st, err := state.Open(*stateDir)
	if err != nil {
		log.Error("state", "err", err.Error())
		os.Exit(1)
	}
	checks := []health.Check{
		health.FreeSpace("root disk", "/", 10, statfs),
		health.FreeSpace("data disk", "/var/lib/union", 10, statfs),
		health.FreeSpace("memory", "", 5, memory),
		health.CertDays("origin certificate", certDays("/etc/union/tls/origin.crt"), 3),
		health.Command("postgres", true, func(ctx context.Context) error { return exec.CommandContext(ctx, "pg_isready", "-q").Run() }),
		health.Command("failed units", false, func(ctx context.Context) error {
			var out bytes.Buffer
			c := exec.CommandContext(ctx, "systemctl", "--failed", "--no-legend", "--plain")
			c.Stdout = &out
			if err := c.Run(); err != nil {
				return err
			}
			if strings.TrimSpace(out.String()) != "" {
				return fmt.Errorf("%d failed units", strings.Count(strings.TrimSpace(out.String()), "\n")+1)
			}
			return nil
		}),
	}
	checks = append(checks,
		health.RebootRequired("reboot", "/var/run/reboot-required", time.Now, 72*time.Hour),
		health.ConvergeVerified("converge verification", "/var/lib/union/converge-verify", time.Now, 45*24*time.Hour),
		health.FailureBurst("deploy failures", recentFailures, 10),
	)
	labels, err := st.Labels()
	if err != nil {
		log.Error("labels", "err", err.Error())
	}
	names := make([]string, 0, len(labels))
	for l := range labels {
		names = append(names, l)
	}
	sort.Strings(names)
	for _, l := range names {
		rec, ok, err := st.Load(labels[l])
		if err != nil || !ok || rec.Current == "" {
			continue
		}
		checks = append(checks, health.App(l, filepath.Join("/run/apps", l, "app.sock"), rec.Desc.HealthPath, l+"."+cfg.Domain))
	}
	if (*dbCap > 0 || *dataCap > 0 || *storeCap > 0) && len(names) > 0 {
		sys, err := host.New(host.Defaults(cfg.Domain, host.OSExec{}))
		if err != nil {
			log.Error("host", "err", err.Error())
		} else {
			for _, l := range names {
				rec, ok, _ := st.Load(labels[l])
				if !ok || rec.Current == "" {
					continue
				}
				if *dbCap > 0 && rec.Desc.Database == "postgres" {
					checks = append(checks, health.Quota("database size "+l, func(c context.Context) (int64, error) { return sys.DatabaseSize(c, l) },
						int64(*dbCap)<<20, 0.9, func(c context.Context, hold bool) error { return sys.SetLogin(c, l, !hold) }))
				}
				// One walk of the namespace's trees serves both checks.
				var store, data int64
				var usageErr error
				measured := false
				usage := func(c context.Context) {
					if !measured {
						store, data, usageErr = sys.Usage(c, l)
						measured = true
					}
				}
				if *storeCap > 0 {
					checks = append(checks, health.Headroom("image store "+l, func(c context.Context) (int64, error) { usage(c); return store, usageErr },
						int64(*storeCap)<<20, 0.8))
				}
				if *dataCap > 0 {
					checks = append(checks, health.Quota("data size "+l, func(c context.Context) (int64, error) { usage(c); return data, usageErr },
						int64(*dataCap)<<20, 0.9, func(context.Context, bool) error { return nil }))
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	healthy, results := health.Run(ctx, checks)
	for _, r := range results {
		if !r.OK {
			log.Warn("check failed", "check", r.Name, "fatal", r.Fatal, "detail", r.Detail)
		}
	}
	if err := health.Write(*status, healthy); err != nil {
		log.Error("write status", "err", err.Error())
		os.Exit(1)
	}
}
