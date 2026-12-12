package signer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"yamstudio.unicorn/deploy/internal/audit"
	"yamstudio.unicorn/deploy/internal/request"
)

// TokenFile is the file in an app's directory that holds its current assertion.
const TokenFile = "token"

// Syncer keeps one token file per listed app fresh. Root holds one directory per app that opted in, created by the helper and owned by
// the signer with the app's group on it (setgid, mode 2750), so the signer writes in it and the app reads from it and neither can
// change the other's side of it. The signer creates no directory of its own.
type Syncer struct {
	Root     string // for example /run/union-azure
	Signer   Signer
	Issuer   string
	Lifetime time.Duration // how long an assertion is valid
	Refresh  time.Duration // how old a written assertion may get before it is replaced; well under Lifetime
	Now      func() time.Time
	Log      *slog.Logger

	written map[string]written // label to what the file on disk was made from
	failed  map[string]string  // label to the last failure logged for it, so a standing problem is logged once, not every poll
}

type written struct {
	oid, kid string
	at       time.Time
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Sync writes or replaces the token of every listed app that needs one, and takes the token away from every directory whose app is no
// longer listed. An app whose directory is missing or looks wrong is skipped and reported; the others carry on.
func (s *Syncer) Sync(apps []App) error {
	if s.written == nil {
		s.written, s.failed = map[string]written{}, map[string]string{}
	}
	listed := map[string]bool{}
	var errs []error
	for _, a := range apps {
		listed[a.Label] = true
		err := s.one(a)
		if err == nil {
			delete(s.failed, a.Label)
			continue
		}
		if s.failed[a.Label] != err.Error() {
			s.failed[a.Label] = err.Error()
			audit.Log(s.Log, audit.Entry{Event: audit.TokenWritten, NS: a.OID, Step: "write", Outcome: audit.Failed, Detail: err.Error()})
		}
		errs = append(errs, fmt.Errorf("%s: %w", a.Label, err))
	}
	for label := range s.written {
		if !listed[label] {
			delete(s.written, label)
		}
	}
	for label := range s.failed {
		if !listed[label] {
			delete(s.failed, label)
		}
	}
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, e := range entries {
		if listed[e.Name()] || !e.IsDir() || !request.ValidLabel(e.Name()) {
			continue
		}
		p := filepath.Join(s.Root, e.Name(), TokenFile)
		if err := os.Remove(p); err == nil {
			audit.Log(s.Log, audit.Entry{Event: audit.TokenRemoved, Step: "remove", Outcome: audit.OK})
		} else if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("%s: %w", e.Name(), err))
		}
	}
	return errors.Join(errs...)
}

func (s *Syncer) one(a App) error {
	dir := filepath.Join(s.Root, a.Label)
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errors.New("token directory is not a directory")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return errors.New("token directory is not owned by the signer")
	}
	if fi.Mode().Perm()&0o007 != 0 {
		return errors.New("token directory is open to other users")
	}
	now := s.now()
	w, have := s.written[a.Label]
	if _, err := os.Lstat(filepath.Join(dir, TokenFile)); err != nil {
		have = false // the file is gone (a reboot, or someone removed it): write it again
	}
	if have && w.oid == a.OID && w.kid == s.Signer.KeyID() && now.Sub(w.at) < s.Refresh {
		return nil
	}
	sub, err := Subject(a.OID)
	if err != nil {
		return err
	}
	tok, err := Mint(s.Signer, s.Issuer, sub, now, s.Lifetime)
	if err != nil {
		return err
	}
	if err := replaceFile(dir, TokenFile, []byte(tok)); err != nil {
		return err
	}
	s.written[a.Label] = written{oid: a.OID, kid: s.Signer.KeyID(), at: now}
	audit.Log(s.Log, audit.Entry{Event: audit.TokenWritten, NS: a.OID, Step: "write", Outcome: audit.OK})
	return nil
}

// replaceFile writes name in dir by rename, so a reader sees the old file or the new one, never half of one. The mode is set
// explicitly (the group of the directory, which is the app's, may read; nobody else may).
func replaceFile(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o640); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}

// Run keeps the tokens fresh until ctx ends. Every poll it reads the list again, so an app that has just opted in gets its first
// token within one poll. A list that cannot be read or does not validate is not acted on at all: nothing new is written, and what is
// there expires within the assertion's lifetime. That is the failure that closes access, rather than guessing.
func (s *Syncer) Run(ctx context.Context, read func() ([]App, error), poll time.Duration) {
	t := time.NewTicker(poll)
	defer t.Stop()
	last := ""
	for {
		apps, err := read()
		if err != nil {
			err = fmt.Errorf("app list refused: %w", err)
		} else {
			err = s.Sync(apps)
		}
		// A standing problem is logged when it appears or changes, not at every poll.
		if msg := errText(err); msg != last {
			if msg != "" {
				s.Log.Warn("signer", "err", msg)
			} else {
				s.Log.Info("signer recovered")
			}
			last = msg
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return strings.ReplaceAll(err.Error(), "\n", "; ")
}
