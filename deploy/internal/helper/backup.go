package helper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"

	"yamstudio.unicorn/deploy/internal/blob"
	"yamstudio.unicorn/deploy/internal/state"
)

// BackupSystem is what a backup and a restore need from the host: a dump of one namespace's database, and a restore of one.
type BackupSystem interface {
	DumpFile(ctx context.Context, label string) (string, error)
	Restore(ctx context.Context, label, dump string) error
}

// Backup copies every namespace database off the host (the dump is the one the migration safety dump uses). The host identity creates blobs under `<label>/` in a backups container and
// cannot overwrite or delete them (the container is versioned and the role has no delete), so a compromised host cannot erase history.
type Backup struct {
	Sys   BackupSystem
	State *state.Table
	Blob  *blob.Client
	Work  string // scratch directory (root-only) for a fetched backup
	Log   *slog.Logger
}

var backupNameRE = regexp.MustCompile(`^([a-z][a-z0-9-]{1,23})/[0-9]{8}T[0-9]{6}\.[0-9]{9}Z\.dump$`)

// Run dumps and uploads each namespace that has a database. One namespace failing never stops the others; the error lists how many
// failed. The local dump stays (the pruning keeps the newest few).
func (b *Backup) Run(ctx context.Context) error {
	labels, err := b.State.Labels()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(labels))
	for l := range labels {
		names = append(names, l)
	}
	sort.Strings(names)
	failed := 0
	for _, l := range names {
		rec, ok, err := b.State.Load(labels[l])
		if err != nil || !ok || rec.Current == "" || rec.Desc.Database != "postgres" {
			continue
		}
		if err := b.one(ctx, l); err != nil {
			failed++
			b.Log.Error("backup failed", "label", l, "err", err.Error())
			continue
		}
		b.Log.Info("backup uploaded", "label", l)
	}
	if failed > 0 {
		return fmt.Errorf("%d backups failed", failed)
	}
	return nil
}

func (b *Backup) one(ctx context.Context, label string) error {
	path, err := b.Sys.DumpFile(ctx, label)
	if err != nil {
		return err
	}
	return b.Blob.Upload(ctx, label+"/"+filepath.Base(path), path)
}

// Restore fetches the named backup (`<label>/<timestamp>.dump`), checks it against the hash recorded at upload, and restores it into
// the label's database in one transaction. The label must be one the platform has bound.
func (b *Backup) Restore(ctx context.Context, label, name string) error {
	m := backupNameRE.FindStringSubmatch(name)
	if m == nil || m[1] != label {
		return errors.New("backup name must be <label>/<timestamp>.dump for that label")
	}
	labels, err := b.State.Labels()
	if err != nil {
		return err
	}
	if _, ok := labels[label]; !ok {
		return errors.New("no such label")
	}
	path, err := b.Blob.Fetch(ctx, name, b.Work)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	return b.Sys.Restore(ctx, label, path)
}
