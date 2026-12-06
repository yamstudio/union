// Command union-deploy-api is the unprivileged, internet-facing half of the deploy service: it validates the Entra token and the
// request, applies the limits and hands a validated job to the privileged helper over a root-owned socket. It holds no credential
// and changes nothing on the host itself.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"yamstudio.unicorn/deploy/internal/api"
	"yamstudio.unicorn/deploy/internal/config"
	"yamstudio.unicorn/deploy/internal/health"
	"yamstudio.unicorn/deploy/internal/ipc"
	"yamstudio.unicorn/deploy/internal/jobs"
	"yamstudio.unicorn/deploy/internal/ratelimit"
	"yamstudio.unicorn/deploy/internal/token"
)

func main() {
	confPath := flag.String("config", "/etc/union/deploy.conf", "configuration file")
	sock := flag.String("helper", "/run/union/helper.sock", "helper socket")
	healthPath := flag.String("health", "/run/union/health", "status file written by healthd")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, err := config.Load(*confPath)
	if err != nil {
		log.Error("config refused", "err", err.Error())
		os.Exit(1)
	}
	v, err := token.New(token.Config{Issuer: cfg.Issuer, Audiences: cfg.Audiences, Keys: &token.JWKS{URL: cfg.JWKSURL}, Skew: 30 * time.Second})
	if err != nil {
		log.Error("token validator refused", "err", err.Error())
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	hr := &health.Reader{Path: *healthPath, MaxAge: 10 * time.Minute}
	srv := &api.Server{
		Validator: v, Store: jobs.NewStore(8, 200), Helper: &ipc.Client{Path: *sock}, Health: hr.Healthy, Log: log,
		BadAuth: &ratelimit.Limiter{Rate: 2, Burst: 30, MaxKeys: 16},
		PerNS:   &ratelimit.Limiter{Rate: 2, Burst: 20, MaxKeys: 256},
		BaseCtx: context.WithoutCancel(ctx), JobTimeout: 20 * time.Minute,
	}
	hs := &http.Server{
		Addr: cfg.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 20 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	go func() {
		<-ctx.Done()
		sh, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sh)
	}()
	log.Info("deploy api listening", "addr", cfg.Listen)
	if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Error("serve", "err", err.Error())
		os.Exit(1)
	}
}
