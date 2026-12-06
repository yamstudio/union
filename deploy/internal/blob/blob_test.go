package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func tok(context.Context) (string, error) { return "tok-secret", nil }

func srv(t *testing.T, body []byte) (*httptest.Server, *string) {
	var gotAuth, gotPath string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		w.Write(body)
	}))
	t.Cleanup(s.Close)
	_ = gotAuth
	return s, &gotPath
}

func TestDownloadVerifiesHash(t *testing.T) {
	body := []byte("image bytes")
	s, path := srv(t, body)
	dir := t.TempDir()
	c := &Client{Base: s.URL + "/images", Token: tok, MaxBytes: 1 << 20, AllowHTTP: true}
	p, err := c.Download(context.Background(), "ns/v1.tar.gz", sum(body), dir)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "image bytes" || *path != "/images/ns/v1.tar.gz" {
		t.Fatalf("%q %q", b, *path)
	}
}

func TestDownloadRefusesAndCleansUp(t *testing.T) {
	body := []byte("image bytes")
	s, _ := srv(t, body)
	dir := t.TempDir()
	c := &Client{Base: s.URL, Token: tok, MaxBytes: 1 << 20, AllowHTTP: true}
	if _, err := c.Download(context.Background(), "x", sum([]byte("other")), dir); !errors.Is(err, ErrHash) {
		t.Fatalf("hash: %v", err)
	}
	small := &Client{Base: s.URL, Token: tok, MaxBytes: 4, AllowHTTP: true}
	if _, err := small.Download(context.Background(), "x", sum(body), dir); !errors.Is(err, ErrSize) {
		t.Fatalf("size: %v", err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("leftover files: %v", ents)
	}
	plain := &Client{Base: s.URL, Token: tok, MaxBytes: 1 << 20}
	if _, err := plain.Download(context.Background(), "x", sum(body), dir); err == nil {
		t.Fatal("plain http accepted without AllowHTTP")
	}
	bad := &Client{Base: s.URL, Token: func(context.Context) (string, error) { return "", errors.New("no") }, MaxBytes: 10, AllowHTTP: true}
	if _, err := bad.Download(context.Background(), "x", sum(body), dir); err == nil {
		t.Fatal("token failure ignored")
	}
}

func TestStatusRedirectAndTokenSecrecy(t *testing.T) {
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("redirect followed"); w.Write([]byte("x")) }))
	defer evil.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, evil.URL, 302) }))
	defer redir.Close()
	missing := httptest.NewServer(http.NotFoundHandler())
	defer missing.Close()
	for name, base := range map[string]string{"redirect": redir.URL, "404": missing.URL} {
		c := &Client{Base: base, Token: tok, MaxBytes: 100, AllowHTTP: true}
		_, err := c.Download(context.Background(), "x", sum([]byte("x")), t.TempDir())
		if err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), "tok-secret") {
			t.Errorf("%s: token in error", name)
		}
	}
}

// store is a one-container stand-in: it keeps what is PUT (refusing an overwrite, as If-None-Match asks) and serves it back with the
// metadata header.
func store(t *testing.T) (*httptest.Server, map[string][]byte, map[string]string) {
	t.Helper()
	data, meta := map[string][]byte{}, map[string]string{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-secret" || r.Header.Get("x-ms-version") == "" {
			w.WriteHeader(401)
			return
		}
		switch r.Method {
		case http.MethodPut:
			if _, ok := data[r.URL.Path]; ok && r.Header.Get("If-None-Match") == "*" {
				w.WriteHeader(409)
				return
			}
			b, _ := io.ReadAll(r.Body)
			data[r.URL.Path], meta[r.URL.Path] = b, r.Header.Get("x-ms-meta-sha256")
			if r.Header.Get("x-ms-blob-type") != "BlockBlob" {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(201)
		case http.MethodGet:
			b, ok := data[r.URL.Path]
			if !ok {
				w.WriteHeader(404)
				return
			}
			if m := meta[r.URL.Path]; m != "-" {
				w.Header().Set("x-ms-meta-sha256", m)
			}
			w.Write(b)
		}
	}))
	t.Cleanup(s.Close)
	return s, data, meta
}

func TestUploadCreatesOnceAndFetchVerifies(t *testing.T) {
	s, data, meta := store(t)
	c := &Client{Base: s.URL + "/backups", Token: tok, MaxBytes: 1 << 20, AllowHTTP: true}
	src := filepath.Join(t.TempDir(), "d.dump")
	os.WriteFile(src, []byte("dump bytes"), 0o600)
	if err := c.Upload(context.Background(), "lbl/1.dump", src); err != nil {
		t.Fatal(err)
	}
	if string(data["/backups/lbl/1.dump"]) != "dump bytes" || meta["/backups/lbl/1.dump"] != sum([]byte("dump bytes")) {
		t.Fatalf("%v %v", data, meta)
	}
	if err := c.Upload(context.Background(), "lbl/1.dump", src); err == nil {
		t.Fatal("an existing backup was overwritten")
	}
	p, err := c.Fetch(context.Background(), "lbl/1.dump", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "dump bytes" {
		t.Fatalf("%q", b)
	}
	// Tampered content, a missing hash, a missing blob and an oversized blob are each refused, and leave no file behind.
	dir := t.TempDir()
	data["/backups/lbl/1.dump"] = []byte("other bytes")
	if _, err := c.Fetch(context.Background(), "lbl/1.dump", dir); !errors.Is(err, ErrHash) {
		t.Fatalf("tampered: %v", err)
	}
	meta["/backups/lbl/1.dump"] = "-"
	if _, err := c.Fetch(context.Background(), "lbl/1.dump", dir); err == nil {
		t.Fatal("a blob with no recorded hash was accepted")
	}
	if _, err := c.Fetch(context.Background(), "lbl/none.dump", dir); err == nil {
		t.Fatal("missing blob")
	}
	small := &Client{Base: c.Base, Token: tok, MaxBytes: 3, AllowHTTP: true}
	meta["/backups/lbl/1.dump"] = sum([]byte("other bytes"))
	if _, err := small.Fetch(context.Background(), "lbl/1.dump", dir); !errors.Is(err, ErrSize) {
		t.Fatalf("size: %v", err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("files left behind: %v", ents)
	}
	if err := (&Client{Base: "http://x/y", Token: tok}).Upload(context.Background(), "a", src); err == nil {
		t.Fatal("plain http accepted")
	}
}
