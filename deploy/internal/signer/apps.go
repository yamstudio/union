package signer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"yamstudio.unicorn/deploy/internal/request"
)

// App is one app that opted in: its label (the unix user and the name of its token directory) and the object id of the identity that
// deploys it (the namespace), which is the only thing its subject is made from.
type App struct {
	Label string `json:"label"`
	OID   string `json:"oid"`
}

type list struct {
	Version int   `json:"version"`
	Apps    []App `json:"apps"`
}

const (
	listVersion = 1
	// MaxApps bounds the list: the platform holds far fewer namespaces, so more is a malformed file.
	MaxApps     = 256
	maxListSize = 256 << 10
)

func (a App) valid() error {
	if !request.ValidLabel(a.Label) {
		return errors.New("label")
	}
	if !oidRE.MatchString(a.OID) {
		return errors.New("object id")
	}
	return nil
}

// Encode renders the list, sorted by label, refusing an invalid or repeated entry. The helper writes this file and the signer reads
// it, so both sides use one definition of what is valid.
func Encode(apps []App) ([]byte, error) {
	sorted := append([]App(nil), apps...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Label < sorted[j].Label })
	if len(sorted) > MaxApps {
		return nil, errors.New("signer: too many apps")
	}
	seenLabel, seenOID := map[string]bool{}, map[string]bool{}
	for _, a := range sorted {
		if err := a.valid(); err != nil {
			return nil, fmt.Errorf("signer: app list: %w", err)
		}
		if seenLabel[a.Label] || seenOID[a.OID] {
			return nil, errors.New("signer: app list repeats an entry")
		}
		seenLabel[a.Label], seenOID[a.OID] = true, true
	}
	if sorted == nil {
		sorted = []App{}
	}
	return json.MarshalIndent(list{Version: listVersion, Apps: sorted}, "", "  ")
}

// Decode parses and validates a list. Unknown fields, a different version, a repeated label or object id, or a bad value refuse the
// whole file: the signer then writes nothing new, and what it already wrote expires.
func Decode(data []byte) ([]App, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var l list
	if err := dec.Decode(&l); err != nil || dec.More() {
		return nil, errors.New("signer: app list does not parse")
	}
	if l.Version != listVersion {
		return nil, errors.New("signer: app list version")
	}
	// Encode applies the same checks to a sorted copy; reuse it so there is one set of rules.
	if _, err := Encode(l.Apps); err != nil {
		return nil, err
	}
	return l.Apps, nil
}

// WriteList writes the list atomically for the signer to read, mode 0640. chown, if set, gives the new file its owner and group
// before it is put in place (the helper makes it root's, with the signer's group), so there is never a moment when the file exists
// with the wrong ones.
func WriteList(path string, apps []App, chown func(tmp string) error) error {
	data, err := Encode(apps)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".apps-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o640); err != nil {
		tmp.Close()
		return err
	}
	if chown != nil {
		if err := chown(tmp.Name()); err != nil {
			tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReadList reads the list the helper wrote. The file must be a plain file owned by ownerUID (root on a host) and writable by nobody
// else: the signer takes it as the truth about which apps may have tokens.
func ReadList(path string, ownerUID int) ([]App, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o022 != 0 {
		return nil, errors.New("signer: app list is not a plain file, or others can write it")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != ownerUID {
		return nil, errors.New("signer: app list has the wrong owner")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxListSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxListSize {
		return nil, errors.New("signer: app list is too large")
	}
	return Decode(data)
}
