// Command union-signer is the federation signer (docs/WORKERS.md). `run` keeps a short-lived signed assertion in a file for each app
// that opted in; the other commands create and publish the signing key. It never runs as root, listens on nothing and reads nothing an
// app writes. The private key is created on the host by `init` and is never printed: only the public half is, for the owner to
// publish where Entra can read it.
package main

import (
	"context"
	"crypto/rsa"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"yamstudio.unicorn/deploy/internal/signer"
)

const usage = `usage: union-signer <command> [flags]

  init      create the signing key if there is none; print the key list to publish (public keys only)
  jwks      print the key list to publish: the current key, and the staged one if there is one
  stage     create the next key beside the current one and print the key list holding both (publish it, then promote)
  promote   make the staged key the current one, then restart the service
  run       keep each opted-in app's token file fresh
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "init", "jwks", "stage", "promote":
		err = keyCommand(cmd, args, os.Stdout, os.Stderr)
	case "run":
		err = run(args)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "union-signer:", err)
		os.Exit(1)
	}
}

func keyCommand(cmd string, args []string, out, info io.Writer) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	dir := fs.String("key-dir", "/var/lib/union/signer", "directory that holds the key files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cur, next := filepath.Join(*dir, signer.CurrentKey), filepath.Join(*dir, signer.NextKey)
	switch cmd {
	case "init":
		if _, err := signer.Generate(cur); errors.Is(err, signer.ErrExists) {
			fmt.Fprintln(info, "a key already exists; nothing was changed")
		} else if err != nil {
			return err
		} else {
			fmt.Fprintln(info, "key created")
		}
	case "stage":
		if _, err := signer.Load(cur); err != nil {
			return fmt.Errorf("no usable current key: %w", err)
		}
		if _, err := signer.Generate(next); errors.Is(err, signer.ErrExists) {
			return errors.New("a staged key already exists: promote it, or remove it first")
		} else if err != nil {
			return err
		}
		fmt.Fprintln(info, "staged key created: publish the key list, wait for Entra's cache, then promote")
	case "promote":
		if err := signer.Promote(*dir); err != nil {
			return err
		}
		fmt.Fprintln(info, "promoted: restart the service so it signs with the new key")
	}
	pubs, err := publicKeys(cur, next)
	if err != nil {
		return err
	}
	list, err := signer.JWKS(pubs...)
	if err != nil {
		return err
	}
	for _, p := range pubs {
		fmt.Fprintln(info, "key id", signer.KeyID(p))
	}
	_, err = out.Write(list)
	return err
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	conf := fs.String("config", "/etc/union/signer.conf", "configuration file")
	dir := fs.String("key-dir", "/var/lib/union/signer", "directory that holds the key files")
	apps := fs.String("apps", "/etc/union/azure/apps.json", "list of opted-in apps, written by the helper")
	tokens := fs.String("tokens", "/run/union-azure", "directory of per-app token directories, made by the helper")
	owner := fs.Int("list-owner", 0, "uid that must own the app list")
	poll := fs.Duration("poll", 15*time.Second, "how often the list is read")
	lifetime := fs.Duration("lifetime", time.Hour, "how long an assertion is valid")
	refresh := fs.Duration("refresh", 20*time.Minute, "how old an assertion gets before it is replaced")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		return errors.New("refusing to run as root")
	}
	if *refresh <= 0 || *refresh >= *lifetime || *poll <= 0 {
		return errors.New("refresh must be positive and shorter than the lifetime")
	}
	f, err := os.Open(*conf)
	if err != nil {
		return err
	}
	issuer, err := signer.ReadIssuer(f)
	f.Close()
	if err != nil {
		return err
	}
	key, err := signer.Load(filepath.Join(*dir, signer.CurrentKey))
	if err != nil {
		return fmt.Errorf("key: %w (create it with `union-signer init`)", err)
	}
	s := signer.NewRSASigner(key)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	log.Info("signer starting", "key_id", s.KeyID(), "lifetime", lifetime.String(), "refresh", refresh.String())
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	sy := &signer.Syncer{Root: *tokens, Signer: s, Issuer: issuer, Lifetime: *lifetime, Refresh: *refresh, Log: log}
	sy.Run(ctx, func() ([]signer.App, error) { return signer.ReadList(*apps, *owner) }, *poll)
	return nil
}

// publicKeys returns the public half of the current key and, when there is one, of the staged key.
func publicKeys(cur, next string) ([]*rsa.PublicKey, error) {
	k, err := signer.Load(cur)
	if err != nil {
		return nil, err
	}
	pubs := []*rsa.PublicKey{&k.PublicKey}
	if _, err := os.Lstat(next); err == nil {
		n, err := signer.Load(next)
		if err != nil {
			return nil, fmt.Errorf("staged key: %w", err)
		}
		pubs = append(pubs, &n.PublicKey)
	}
	return pubs, nil
}
