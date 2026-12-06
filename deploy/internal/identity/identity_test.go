package identity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTokenIsCachedAndSentWithTheMetadataHeader(t *testing.T) {
	var n atomic.Int32
	var gotMeta, gotRes string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		gotMeta, gotRes = r.Header.Get("Metadata"), r.URL.Query().Get("resource")
		w.Write([]byte(`{"access_token":"tok-1","expires_in":"3600"}`))
	}))
	defer srv.Close()
	now := time.Now()
	s := &Source{Endpoint: srv.URL, Now: func() time.Time { return now }}
	for i := 0; i < 3; i++ {
		tok, err := s.Token(context.Background())
		if err != nil || tok != "tok-1" {
			t.Fatal(tok, err)
		}
	}
	if n.Load() != 1 || gotMeta != "true" || gotRes != "https://storage.azure.com/" {
		t.Fatalf("calls %d meta %q resource %q", n.Load(), gotMeta, gotRes)
	}
	now = now.Add(59 * time.Minute) // within two minutes of expiry: fetch again
	s.Token(context.Background())
	if n.Load() != 2 {
		t.Fatalf("not refreshed: %d", n.Load())
	}
}

func TestFailuresNeverEchoTheBodyOrToken(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"500":      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500); w.Write([]byte("tok-secret")) },
		"redirect": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://evil.example/", 302) },
		"empty":    func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"access_token":""}`)) },
		"garbage":  func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("tok-secret")) },
	} {
		srv := httptest.NewServer(h)
		_, err := (&Source{Endpoint: srv.URL}).Token(context.Background())
		srv.Close()
		if err == nil || strings.Contains(err.Error(), "tok-secret") || strings.Contains(err.Error(), srv.URL) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
