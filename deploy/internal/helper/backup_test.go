package helper

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"yamstudio.unicorn/deploy/internal/blob"
	"yamstudio.unicorn/deploy/internal/descriptor"
	"yamstudio.unicorn/deploy/internal/state"
)

type fakeBackupSys struct {
	dir      string
	dumped   []string
	restored []string
	failFor  string
}

func (f *fakeBackupSys) DumpFile(_ context.Context, l string) (string, error) {
	f.dumped = append(f.dumped, l)
	if l == f.failFor {
		return "", errors.New("pg_dump failed")
	}
	p := filepath.Join(f.dir, l+"-20240102T030405.000000006Z.dump")
	return p, os.WriteFile(p, []byte("dump of "+l), 0o600)
}

func (f *fakeBackupSys) Restore(_ context.Context, l, p string) error {
	b, _ := os.ReadFile(p)
	f.restored = append(f.restored, l+":"+string(b))
	return nil
}

type backupRig struct {
	b    *Backup
	sys  *fakeBackupSys
	puts map[string]string
	meta map[string]string
}

func newBackupRig(t *testing.T) *backupRig {
	t.Helper()
	r := &backupRig{sys: &fakeBackupSys{dir: t.TempDir()}, puts: map[string]string{}, meta: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		switch q.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(q.Body)
			r.puts[q.URL.Path], r.meta[q.URL.Path] = string(b), q.Header.Get("x-ms-meta-sha256")
			w.WriteHeader(201)
		case http.MethodGet:
			b, ok := r.puts[q.URL.Path]
			if !ok {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("x-ms-meta-sha256", r.meta[q.URL.Path])
			w.Write([]byte(b))
		}
	}))
	t.Cleanup(srv.Close)
	st, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	r.b = &Backup{Sys: r.sys, State: st, Work: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Blob: &blob.Client{Base: srv.URL + "/backups", Token: func(context.Context) (string, error) { return "t", nil }, MaxBytes: 1 << 20, AllowHTTP: true}}
	return r
}

func (r *backupRig) bind(t *testing.T, ns, label, db string) {
	t.Helper()
	if err := r.b.State.Bind(ns, label); err != nil {
		t.Fatal(err)
	}
	if err := r.b.State.Save(ns, state.Record{Label: label, Current: "img", Desc: descriptor.Descriptor{Label: label, Database: db}}); err != nil {
		t.Fatal(err)
	}
}

func TestBackupUploadsEachDatabaseUnderItsLabelAndSkipsTheRest(t *testing.T) {
	r := newBackupRig(t)
	r.bind(t, nsA, "alpha", "postgres")
	r.bind(t, nsB, "beta", "none")
	if err := r.b.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.puts["/backups/alpha/alpha-20240102T030405.000000006Z.dump"]; got != "dump of alpha" || len(r.puts) != 1 || strings.Join(r.sys.dumped, ",") != "alpha" {
		t.Fatalf("%v %v", r.puts, r.sys.dumped)
	}
}

func TestOneFailingNamespaceDoesNotStopTheOthers(t *testing.T) {
	r := newBackupRig(t)
	r.bind(t, nsA, "alpha", "postgres")
	r.bind(t, nsB, "beta", "postgres")
	r.sys.failFor = "alpha"
	err := r.b.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "1 backups failed") || len(r.puts) != 1 {
		t.Fatalf("%v %v", err, r.puts)
	}
}

func TestRestoreChecksTheNameTheLabelAndTheHash(t *testing.T) {
	r := newBackupRig(t)
	r.bind(t, nsA, "alpha", "postgres")
	if err := r.b.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	name := "alpha/alpha-20240102T030405.000000006Z.dump"
	// The scratch name is not the timestamp shape, so use a conforming one for the happy path.
	r.puts["/backups/alpha/20240102T030405.000000006Z.dump"] = r.puts["/backups/"+name]
	r.meta["/backups/alpha/20240102T030405.000000006Z.dump"] = r.meta["/backups/"+name]
	if err := r.b.Restore(context.Background(), "alpha", "alpha/20240102T030405.000000006Z.dump"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(r.sys.restored, ",") != "alpha:dump of alpha" {
		t.Fatalf("%v", r.sys.restored)
	}
	for name, c := range map[string][2]string{
		"another label's backup": {"alpha", "beta/20240102T030405.000000006Z.dump"},
		"traversal":              {"alpha", "alpha/../beta/20240102T030405.000000006Z.dump"},
		"not a dump name":        {"alpha", "alpha/other.txt"},
		"unbound label":          {"gamma", "gamma/20240102T030405.000000006Z.dump"},
	} {
		if err := r.b.Restore(context.Background(), c[0], c[1]); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	r.meta["/backups/alpha/20240102T030405.000000006Z.dump"] = strings.Repeat("0", 64)
	if err := r.b.Restore(context.Background(), "alpha", "alpha/20240102T030405.000000006Z.dump"); err == nil || len(r.sys.restored) != 1 {
		t.Fatalf("a backup with the wrong hash was restored: %v", err)
	}
}
