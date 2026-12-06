package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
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
