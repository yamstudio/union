// Command union-deploy-helper is the privileged half of the deploy service. It listens on a root-owned unix socket and serves only the
// parser's uid (checked from the kernel), then runs validated jobs through the host layer: fixed commands, never a shell.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"strconv"
	"syscall"
	"time"

	"yamstudio.unicorn/deploy/internal/blob"
	"yamstudio.unicorn/deploy/internal/config"
	"yamstudio.unicorn/deploy/internal/descriptor"
	"yamstudio.unicorn/deploy/internal/helper"
	"yamstudio.unicorn/deploy/internal/host"
	"yamstudio.unicorn/deploy/internal/identity"
	"yamstudio.unicorn/deploy/internal/ipc"
	"yamstudio.unicorn/deploy/internal/state"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "backup" || os.Args[1] == "restore") {
		os.Exit(backupMain())
	}
	confPath := flag.String("config", "/etc/union/deploy.conf", "configuration file")
	sock := flag.String("socket", "/run/union/helper.sock", "socket to listen on")
	stateDir := flag.String("state", "/var/lib/union/state", "state directory (label table and last-good records)")
	work := flag.String("work", "/var/lib/union/work", "download directory")
	peer := flag.String("peer", "union-deploy", "the one user allowed to connect")
	group := flag.String("group", "union-deploy", "group that owns the socket")
	subBase := flag.Uint("subid-base", 1_000_000, "first sub-uid and sub-gid handed to namespaces")
	subSize := flag.Uint("subid-size", 65536, "sub-ids per namespace")
	driver := flag.String("storage-driver", "", "container storage driver (empty: the distro default; vfs where overlay is unavailable)")
	probe := flag.Duration("probe-timeout", 60*time.Second, "how long a new version has to answer its health path")
	maxMem := flag.Int("max-memory-mib", descriptor.DefaultCaps.WebMemoryMiB, "platform cap on a web app's memory limit")
	maxBatchMem := flag.Int("max-batch-memory-mib", descriptor.DefaultCaps.BatchMemoryMiB, "platform cap on a batch app's memory limit")
	maxNS := flag.Int("max-namespaces", 16, "most labels the platform will bind")
	storeCap := flag.Int("store-cap-mib", 3072, "one namespace's image store, counting the incoming archive")
	dataCap := flag.Int("data-cap-mib", 5120, "one namespace's data directory (checked at deploy time)")
	maxScratch := flag.Int("max-scratch-gib", descriptor.DefaultCaps.ScratchGiB, "platform cap on one app's scratch space")
	scratchTotal := flag.Int("scratch-total-gib", 45, "all apps' scratch space together")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	die := func(msg string, err error) {
		log.Error(msg, "err", err.Error())
		os.Exit(1)
	}
	cfg, err := config.Load(*confPath)
	if err != nil {
		die("config refused", err)
	}
	pu, err := user.Lookup(*peer)
	if err != nil {
		die("peer user", err)
	}
	puid, _ := strconv.ParseUint(pu.Uid, 10, 32)
	if puid == 0 {
		die("peer user", os.ErrInvalid) // root is never the parser
	}
	st, err := state.Open(*stateDir)
	if err != nil {
		die("state", err)
	}
	if err := os.MkdirAll(*work, 0o700); err != nil {
		die("work dir", err)
	}
	hc := host.Defaults(cfg.Domain, host.OSExec{})
	hc.SubIDBase, hc.SubIDSize, hc.StorageDriver, hc.ProbeTimeout = uint32(*subBase), uint32(*subSize), *driver, *probe
	hc.DataQuotaMiB = *dataCap
	sys, err := host.New(hc)
	if err != nil {
		die("host layer", err)
	}
	id := &identity.Source{Endpoint: cfg.IdentityEndpoint}
	h := &helper.Helper{
		Cfg: helper.Config{
			Blob:    &blob.Client{Base: cfg.ImagesURL, Token: id.Token, MaxBytes: 2 << 30},
			WorkDir: *work, Caps: descriptor.Caps{WebMemoryMiB: *maxMem, BatchMemoryMiB: *maxBatchMem, ScratchGiB: *maxScratch}, Scan: descriptor.DefaultLimits,
			MaxNamespaces: *maxNS, StoreCapMiB: *storeCap, DataCapMiB: *dataCap, ScratchTotalGiB: *scratchTotal,
		},
		Sys: sys, State: st, Log: log,
	}
	l, err := ipc.Listen(*sock, *group)
	if err != nil {
		die("listen", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() { <-ctx.Done(); l.Close() }()
	log.Info("deploy helper listening", "peer_uid", puid)
	// After a rebuild or a reboot, bring every recorded namespace back. It runs beside the server: a deployment for a namespace waits
	// for that namespace's turn, and one broken namespace never stops the others.
	go func() {
		if err := h.Reconcile(ctx); err != nil {
			log.Error("reconcile finished with errors", "err", err.Error())
			return
		}
		log.Info("reconcile finished")
	}()
	srv := &ipc.Server{Runner: h, AllowedUID: uint32(puid), Log: log, JobTimeout: 20 * time.Minute}
	if err := srv.Serve(context.WithoutCancel(ctx), l); err != nil {
		die("serve", err)
	}
}

// backupMain serves `backup` (every namespace database to the backups container) and `restore <label> <label>/<timestamp>.dump`. Both
// run as root on the host, from a timer or by the owner through the platform's run-command; neither opens a socket.
func backupMain() int {
	mode := os.Args[1]
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	confPath := fs.String("config", "/etc/union/deploy.conf", "configuration file")
	stateDir := fs.String("state", "/var/lib/union/state", "state directory")
	work := fs.String("work", "/var/lib/union/work", "scratch directory")
	_ = fs.Parse(os.Args[2:])
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, err := config.Load(*confPath)
	if err != nil {
		log.Error("config refused", "err", err.Error())
		return 1
	}
	if cfg.BackupsURL == "" {
		log.Error("no backups-url in the configuration: offsite backup is not enabled")
		return 1
	}
	st, err := state.Open(*stateDir)
	if err != nil {
		log.Error("state", "err", err.Error())
		return 1
	}
	if err := os.MkdirAll(*work, 0o700); err != nil {
		log.Error("work dir", "err", err.Error())
		return 1
	}
	sys, err := host.New(host.Defaults(cfg.Domain, host.OSExec{}))
	if err != nil {
		log.Error("host layer", "err", err.Error())
		return 1
	}
	id := &identity.Source{Endpoint: cfg.IdentityEndpoint}
	b := &helper.Backup{Sys: sys, State: st, Blob: &blob.Client{Base: cfg.BackupsURL, Token: id.Token, MaxBytes: 20 << 30}, Work: *work, Log: log}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	switch mode {
	case "backup":
		if fs.NArg() != 0 {
			log.Error("usage: union-deploy-helper backup")
			return 2
		}
		err = b.Run(ctx)
	default:
		if fs.NArg() != 2 {
			log.Error("usage: union-deploy-helper restore LABEL LABEL/TIMESTAMP.dump")
			return 2
		}
		err = b.Restore(ctx, fs.Arg(0), fs.Arg(1))
	}
	if err != nil {
		log.Error(mode+" failed", "err", err.Error())
		return 1
	}
	log.Info(mode + " finished")
	return 0
}
