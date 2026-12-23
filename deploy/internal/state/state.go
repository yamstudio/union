// Package state is the helper's private host state: the label table (label to namespace, trust on first use) and the per-namespace
// last-good record. It lives on the state volume, root only. Names reaching the filesystem are validated here again, whoever calls.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"yamstudio.unicorn/deploy/internal/descriptor"
	"yamstudio.unicorn/deploy/internal/request"
)

var (
	oidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

	ErrTaken   = errors.New("label bound to another namespace")
	ErrChanged = errors.New("namespace is bound to a different label")
	ErrName    = errors.New("invalid name")
)

// Record is what a rollback or a restart needs.
type Record struct {
	Label    string            `json:"label"`
	Current  string            `json:"current"`  // image ref (by id) running now
	Previous string            `json:"previous"` // image ref of the last good image before Current
	Env      map[string]string `json:"env"`
	PrevEnv  map[string]string `json:"prev_env"`
	// Desc and PrevDesc are the validated descriptors of Current and Previous: a rollback restarts an image with the settings it was
	// deployed with, without reading anything from an archive again.
	Desc     descriptor.Descriptor `json:"desc"`
	PrevDesc descriptor.Descriptor `json:"prev_desc"`
	// Blob and SHA256 name the archive Current and Previous were loaded from (and the Prev pair for Previous), so a rebuilt host, whose
	// image stores are gone, can fetch and verify them again. Records written before this field existed have none.
	CurBlob  string `json:"cur_blob,omitempty"`
	CurSHA   string `json:"cur_sha,omitempty"`
	PrevBlob string `json:"prev_blob,omitempty"`
	PrevSHA  string `json:"prev_sha,omitempty"`
}

// Table is rooted at a directory (for example /var/lib/union/state).
type Table struct{ dir string }

// Open creates the directory layout with root-only modes.
func Open(dir string) (*Table, error) {
	for _, d := range []string{dir, filepath.Join(dir, "labels"), filepath.Join(dir, "ns")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	return &Table{dir: dir}, nil
}

func (t *Table) labelPath(label string) (string, error) {
	if !request.ValidLabel(label) {
		return "", ErrName
	}
	return filepath.Join(t.dir, "labels", label), nil
}

func (t *Table) nsPath(oid string) (string, error) {
	if !oidRE.MatchString(oid) {
		return "", ErrName
	}
	return filepath.Join(t.dir, "ns", oid+".json"), nil
}

// Bind claims label for oid on first use. It succeeds again for the same pair, and refuses a label held by another namespace or a
// namespace that already holds a different label. The exclusive create makes two racing first claims safe.
func (t *Table) Bind(oid, label string) error {
	lp, err := t.labelPath(label)
	if err != nil {
		return err
	}
	if _, err := t.nsPath(oid); err != nil {
		return err
	}
	if cur, ok, err := t.LabelOf(oid); err != nil {
		return err
	} else if ok && cur != label {
		return ErrChanged
	}
	f, err := os.OpenFile(lp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	switch {
	case err == nil:
		_, werr := f.WriteString(oid)
		cerr := f.Close()
		if werr != nil || cerr != nil {
			os.Remove(lp)
			return fmt.Errorf("write label: %v %v", werr, cerr)
		}
		return t.pin(oid, label)
	case errors.Is(err, os.ErrExist):
		b, rerr := os.ReadFile(lp)
		if rerr != nil {
			return rerr
		}
		if string(b) != oid {
			return ErrTaken
		}
		return t.pin(oid, label)
	default:
		return err
	}
}

// LabelOf returns the label bound to oid, if any, by scanning its record (the label file alone does not name the namespace's label).
func (t *Table) LabelOf(oid string) (string, bool, error) {
	rec, ok, err := t.Load(oid)
	if err != nil || !ok {
		return "", false, err
	}
	return rec.Label, rec.Label != "", nil
}

// Save writes the namespace record atomically.
func (t *Table) Save(oid string, r Record) error {
	p, err := t.nsPath(oid)
	if err != nil {
		return err
	}
	if !request.ValidLabel(r.Label) {
		return ErrName
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".rec-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

// Load reads the namespace record.
func (t *Table) Load(oid string) (Record, bool, error) {
	p, err := t.nsPath(oid)
	if err != nil {
		return Record{}, false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return Record{}, false, err
	}
	return r, true, nil
}

// Labels lists every bound label and its namespace (used to regenerate the edge and units after a rebuild).
func (t *Table) Labels() (map[string]string, error) {
	ents, err := os.ReadDir(filepath.Join(t.dir, "labels"))
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range ents {
		if !request.ValidLabel(e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(t.dir, "labels", e.Name()))
		if err != nil {
			return nil, err
		}
		out[e.Name()] = string(b)
	}
	return out, nil
}

// pin records the namespace's label at once, so a namespace cannot claim a second label before its first deployment finishes.
func (t *Table) pin(oid, label string) error {
	if _, ok, err := t.Load(oid); err != nil || ok {
		return err
	}
	return t.Save(oid, Record{Label: label})
}
