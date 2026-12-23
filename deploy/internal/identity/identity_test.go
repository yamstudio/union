package identity

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const client = "00000000-0000-0000-0000-000000000000"

// credential writes a private key and its certificate as converge does, and returns the file, the key and the certificate.
func credential(t *testing.T) (string, *rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "identity.pem")
	body := append(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return file, key, der
}

func TestTokenIsCached(t *testing.T) {
	file, _, _ := credential(t)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Write([]byte(`{"access_token":"tok-1","expires_in":3600}`))
	}))
	defer srv.Close()
	now := time.Now()
	s := &Source{ClientID: client, CredentialFile: file, TokenURL: srv.URL, Now: func() time.Time { return now }}
	for i := 0; i < 3; i++ {
		tok, err := s.Token(context.Background())
		if err != nil || tok != "tok-1" {
			t.Fatal(tok, err)
		}
	}
	if n.Load() != 1 {
		t.Fatalf("calls %d", n.Load())
	}
	now = now.Add(59 * time.Minute) // within two minutes of expiry: fetch again
	s.Token(context.Background())
	if n.Load() != 2 {
		t.Fatalf("not refreshed: %d", n.Load())
	}
}

func TestFailuresNeverEchoTheBodyOrToken(t *testing.T) {
	file, _, _ := credential(t)
	for name, h := range map[string]http.HandlerFunc{
		"500":      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500); w.Write([]byte("tok-secret")) },
		"redirect": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://evil.example/", 302) },
		"empty":    func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"access_token":""}`)) },
		"garbage":  func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("tok-secret")) },
	} {
		asked := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked = true; h(w, r) }))
		_, err := (&Source{ClientID: client, CredentialFile: file, TokenURL: srv.URL}).Token(context.Background())
		srv.Close()
		if !asked || err == nil || strings.Contains(err.Error(), "tok-secret") || strings.Contains(err.Error(), srv.URL) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAnUnusableCredentialIsRefusedBeforeAnythingIsSent(t *testing.T) {
	good, _, der := credential(t)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a request was sent") }))
	defer srv.Close()
	whole, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	keyOnly, _, _ := strings.Cut(string(whole), "-----BEGIN CERTIFICATE-----")
	for name, body := range map[string]string{
		"empty":            "",
		"key only":         keyOnly,
		"certificate only": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
	} {
		p := filepath.Join(t.TempDir(), "c.pem")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (&Source{ClientID: client, CredentialFile: p, TokenURL: srv.URL}).Token(context.Background()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Against a fake token endpoint that checks what Entra checks: the signature, audience, issuer and thumbprint.
func TestTheAssertionIsWhatEntraChecks(t *testing.T) {
	file, key, der := credential(t)
	sum := sha256.Sum256(der)
	var url string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, err := jwt.Parse(r.PostFormValue("client_assertion"), func(*jwt.Token) (any, error) { return &key.PublicKey, nil },
			jwt.WithValidMethods([]string{"PS256"}), jwt.WithAudience(url), jwt.WithIssuer(client), jwt.WithSubject(client), jwt.WithExpirationRequired())
		if err != nil || tok.Header["x5t#S256"] != base64.RawURLEncoding.EncodeToString(sum[:]) ||
			r.PostFormValue("grant_type") != "client_credentials" || r.PostFormValue("scope") != "https://storage.azure.com/.default" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"from-entra","expires_in":3599}`))
	}))
	defer srv.Close()
	url = srv.URL + "/tenant/oauth2/v2.0/token"
	s := &Source{ClientID: client, CredentialFile: file, TokenURL: url}
	if got, err := s.Token(context.Background()); err != nil || got != "from-entra" {
		t.Fatalf("got %q, %v", got, err)
	}
}
