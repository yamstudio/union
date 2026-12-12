// Command union-contract runs an app image the way the platform will, before it is deployed: the same descriptor validation, the same
// `podman run` flags (taken from internal/host, not copied), a throwaway Postgres on a unix socket, the migration twice, then the
// app and its health path over its own socket. It needs rootless podman and changes nothing outside a temporary directory and its own
// containers. A tenant runs it in CI and on a laptop; it stands in for the platform's checks, not for the platform: the app runs as
// the invoking user, Postgres trusts the socket (the platform uses peer authentication) and no firewall or quota applies.
//
//	union-contract [-env-file FILE] [-postgres-image REF] [-keep] IMAGE-ARCHIVE
//
// IMAGE-ARCHIVE is the same gzip docker-archive a deployment uploads (`podman save --format docker-archive IMAGE | gzip`).
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"yamstudio.unicorn/deploy/internal/descriptor"
	"yamstudio.unicorn/deploy/internal/host"
	"yamstudio.unicorn/deploy/internal/request"
)

var imageIDRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

type runner struct {
	ctx context.Context
	pod string // podman binary
}

// remove deletes the throwaway containers and their anonymous volumes: the Postgres image declares one for its data directory, which
// would otherwise stay behind after every run.
func (r runner) remove(names []string) {
	for _, n := range names {
		_, _ = r.podman(nil, "rm", "--force", "--volumes", "--time", "2", n)
	}
}

func (r runner) podman(stdin *os.File, args ...string) (string, error) {
	c := exec.CommandContext(r.ctx, r.pod, args...)
	if stdin != nil {
		c.Stdin = stdin
	}
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	if err != nil {
		return out.String() + errb.String(), fmt.Errorf("%s %s: %w", r.pod, args[0], err)
	}
	return out.String(), nil
}

func pass(format string, a ...any) { fmt.Printf("ok    "+format+"\n", a...) }

func failf(format string, a ...any) {
	fmt.Printf("FAIL  "+format+"\n", a...)
}

func readEnvFile(path string) (map[string]string, error) {
	env := map[string]string{}
	if path == "" {
		return env, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		ln := strings.TrimSpace(sc.Text())
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		k, v, ok := strings.Cut(ln, "=")
		if !ok {
			return nil, fmt.Errorf("env file: line without '='")
		}
		env[k] = v
	}
	return env, sc.Err()
}

func main() { os.Exit(run()) }

func run() int {
	envFile := flag.String("env-file", "", "KEY=VALUE lines to deploy with (the same names the platform allows)")
	pgImage := flag.String("postgres-image", "docker.io/library/postgres:17", "image for the throwaway database")
	timeout := flag.Duration("health-timeout", 60*time.Second, "how long to wait for the health path")
	keep := flag.Bool("keep", false, "leave the temporary directory behind")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: union-contract [-env-file FILE] [-postgres-image REF] [-health-timeout D] [-keep] IMAGE-ARCHIVE")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		return 2
	}
	archive := flag.Arg(0)
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Minute)
	defer stop()
	r := runner{ctx: ctx, pod: "podman"}
	if _, err := exec.LookPath(r.pod); err != nil {
		failf("podman is not installed")
		return 1
	}

	// 1. The descriptor, validated by the platform's own code against the archive the platform will scan.
	f, err := os.Open(archive)
	if err != nil {
		failf("%v", err)
		return 1
	}
	labels, err := descriptor.ScanArchive(f, descriptor.DefaultLimits)
	f.Close()
	if err != nil {
		failf("the archive is not one the platform accepts: %v", err)
		return 1
	}
	d, err := descriptor.FromLabels(labels, descriptor.DefaultCaps)
	if err != nil {
		failf("descriptor: %v", err)
		return 1
	}
	class := descriptor.ClassWeb
	if d.Batch() {
		class = descriptor.ClassBatch
	}
	pass("descriptor: label %q, class %s, database %s, memory %d MiB, health %s, stop timeout %d s, scratch %d GiB, token file %t", d.Label, class, d.Database, d.MemoryMiB, d.HealthPath, d.StopTimeout(), d.ScratchGiB, d.Azure)
	env, err := readEnvFile(*envFile)
	if err == nil {
		err = request.ValidEnv(env)
	}
	if err != nil {
		failf("environment: %v", err)
		return 1
	}

	// 2. A scratch layout shaped like the host's, then the platform's own flags for it.
	tmp, err := os.MkdirTemp("", "union-contract-")
	if err != nil {
		failf("%v", err)
		return 1
	}
	if !*keep {
		defer os.RemoveAll(tmp)
	}
	cfg := host.Defaults("example.com", host.OSExec{})
	cfg.AppsDir, cfg.RunDir, cfg.PGSocketDir = filepath.Join(tmp, "apps"), filepath.Join(tmp, "run"), filepath.Join(tmp, "pg")
	cfg.ScratchDir = filepath.Join(tmp, "scratch")
	cfg.AzureDir = filepath.Join(tmp, "azure")
	cfg.ProbeTimeout = *timeout
	sys, err := host.New(cfg)
	if err != nil {
		failf("%v", err)
		return 1
	}
	for _, p := range []string{filepath.Join(cfg.AppsDir, d.Label), filepath.Join(cfg.ScratchDir, d.Label), filepath.Join(cfg.RunDir, d.Label), cfg.PGSocketDir} {
		if err := os.MkdirAll(p, 0o777); err != nil {
			failf("%v", err)
			return 1
		}
		_ = os.Chmod(p, 0o777) // the invoking user stands in for the namespace user; the database container needs the socket directory too
	}
	if d.Azure {
		// On a host the signer writes a real assertion here. This one is a placeholder: it lets the app start and read the file at the
		// path the platform gives it, and it is no use to Entra, so exchanging it fails as it should off the platform.
		dir := filepath.Join(cfg.AzureDir, d.Label)
		if err := os.MkdirAll(dir, 0o777); err != nil {
			failf("%v", err)
			return 1
		}
		_ = os.Chmod(dir, 0o777)
		if err := os.WriteFile(filepath.Join(dir, "token"), []byte("placeholder-not-a-real-assertion\n"), 0o644); err != nil {
			failf("%v", err)
			return 1
		}
	}
	var envBytes bytes.Buffer
	for k, v := range env {
		fmt.Fprintf(&envBytes, "%s=%s\n", k, v)
	}
	ef := filepath.Join(tmp, "app.env")
	if err := os.WriteFile(ef, envBytes.Bytes(), 0o600); err != nil {
		failf("%v", err)
		return 1
	}

	// 3. Load the image the way the host does (from the archive, by its id).
	af, err := os.Open(archive)
	if err != nil {
		failf("%v", err)
		return 1
	}
	out, err := r.podman(af, "load", "--quiet")
	af.Close()
	if err != nil {
		failf("podman load: %v: %s", err, tail(out))
		return 1
	}
	ref := strings.TrimSpace(out[strings.LastIndex(strings.TrimSpace(out), "\n")+1:])
	ref = strings.TrimPrefix(ref, "Loaded image: ")
	id, err := r.podman(nil, "image", "inspect", "--format", "{{.Id}}", "--", ref)
	image := strings.TrimPrefix(strings.TrimSpace(id), "sha256:")
	if err != nil || !imageIDRE.MatchString(image) {
		failf("cannot determine the image id")
		return 1
	}
	pass("image loaded")
	if arch, err := r.podman(nil, "image", "inspect", "--format", "{{.Architecture}}", "--", image); err == nil && strings.TrimSpace(arch) != runtime.GOARCH {
		failf("the image is %s but this machine is %s, so it cannot run here: use a runner of the image's architecture (the platform host is arm64), or qemu-user with binfmt", strings.TrimSpace(arch), runtime.GOARCH)
		return 1
	}
	ca, err := sys.ContainerArgs(d.Label, image, d, ef)
	if err != nil {
		failf("the platform refuses this descriptor: %v", err)
		return 1
	}

	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	tag := hex.EncodeToString(suffix)
	var started []string
	defer func() {
		runner{ctx: context.Background(), pod: r.pod}.remove(started)
	}()

	// 4. The database: a role and a database named like the label, reachable only over the socket directory.
	if d.Database == "postgres" {
		pg := "union-contract-pg-" + tag
		started = append(started, pg)
		if out, err := r.podman(nil, "run", "-d", "--name", pg, "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-v", cfg.PGSocketDir+":/var/run/postgresql", *pgImage); err != nil {
			failf("cannot start the database: %s", tail(out))
			return 1
		}
		ready := false
		// Ask over TCP: the image first runs a temporary server for initialisation that listens on the socket only, then stops it
		// and starts the real one. A socket probe can succeed against the first and the next command then finds no server.
		for i := 0; i < 60 && !ready; i++ {
			if _, err := r.podman(nil, "exec", pg, "pg_isready", "-q", "-h", "127.0.0.1", "-U", "postgres"); err == nil {
				ready = true
			} else {
				time.Sleep(time.Second)
			}
		}
		if !ready {
			failf("the database did not start")
			return 1
		}
		if out, err := r.podman(nil, "exec", pg, "psql", "-X", "-q", "-U", "postgres", "-v", "ON_ERROR_STOP=1",
			"-c", fmt.Sprintf("CREATE ROLE %s LOGIN", d.Label), "-c", fmt.Sprintf("CREATE DATABASE %s OWNER %s", d.Label, d.Label)); err != nil {
			failf("cannot create the role: %s", tail(out))
			return 1
		}
		pass("database ready (role and database %q)", d.Label)

		// 5. The migration, twice: the platform runs it on every deploy, so it must be safe to repeat.
		if d.Migrate == "" {
			pass("no migrate entry (the app must create its own schema at start)")
		} else {
			for i := 1; i <= 2; i++ {
				args := append([]string{"run", "--rm", "--network=none", "--name=union-contract-migrate-" + tag}, ca...)
				args = append(args, "--entrypoint="+d.Migrate, image)
				args = append(args, d.MigrateArgs...)
				if out, err := r.podman(nil, args...); err != nil {
					failf("migrate run %d failed: %s", i, tail(out))
					return 1
				} else if t := strings.TrimSpace(out); t != "" {
					fmt.Printf("      migrate output: %s\n", tail(t))
				}
				pass("migrate run %d", i)
			}
		}
	}

	// 6. The app under the unit's flags, and its health path over its own socket, as the platform's probe asks it.
	app := "union-contract-app-" + tag
	started = append(started, app)
	args := append([]string{"run", "-d", "--name", app}, ca...)
	args = append(args, image)
	if out, err := r.podman(nil, args...); err != nil {
		failf("the app did not start: %s", tail(out))
		return 1
	}
	if err := sys.Probe(ctx, d.Label, d); err != nil {
		out, _ := r.podman(nil, "logs", "--tail", "40", app)
		failf("the health path %s did not answer 200 within %s over $APP_SOCKET", d.HealthPath, *timeout)
		fmt.Printf("      app output:\n%s\n", tail(out))
		return 1
	}
	pass("health path %s answers 200 over $APP_SOCKET", d.HealthPath)
	fmt.Println("contract satisfied")
	return 0
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 2000 {
		s = s[len(s)-2000:]
	}
	return s
}
