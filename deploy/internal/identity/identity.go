// Package identity gets the host's Entra token for the storage service from the Entra token endpoint, with a certificate whose private
// key stays on the host. Only the helper (root) calls it. The token is cached until shortly before it expires and never logged.
package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const storageResource = "https://storage.azure.com/"

// Source returns storage tokens.
type Source struct {
	ClientID       string // the host's app registration
	CredentialFile string // PEM holding its RSA private key and certificate, readable by root only
	TokenURL       string // the tenant's v2.0 token endpoint

	HTTP *http.Client
	Now  func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// Token returns a bearer token for the storage service.
func (s *Source) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	if s.token != "" && now().Before(s.expires.Add(-2*time.Minute)) {
		return s.token, nil
	}
	req, err := s.request(ctx, now())
	if err != nil {
		return "", err
	}
	hc := s.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	cl := *hc
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := cl.Do(req)
	if err != nil {
		return "", errors.New("identity: endpoint unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("identity: status %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&out); err != nil || out.AccessToken == "" {
		return "", errors.New("identity: unexpected answer")
	}
	secs := out.ExpiresIn
	if secs < 60 {
		secs = 300 // unknown lifetime: use it briefly
	}
	s.token, s.expires = out.AccessToken, now().Add(time.Duration(secs)*time.Second)
	return s.token, nil
}

// request is the client credentials grant with a signed assertion:
// https://learn.microsoft.com/entra/identity-platform/certificate-credentials
func (s *Source) request(ctx context.Context, now time.Time) (*http.Request, error) {
	raw, err := os.ReadFile(s.CredentialFile)
	if err != nil {
		return nil, errors.New("identity: cannot read the credential file")
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(raw)
	if err != nil {
		return nil, errors.New("identity: no RSA private key in the credential file")
	}
	var der []byte
	for block, rest := pem.Decode(raw); block != nil; block, rest = pem.Decode(rest) {
		if block.Type == "CERTIFICATE" {
			der = block.Bytes
			break
		}
	}
	if der == nil {
		return nil, errors.New("identity: no certificate in the credential file")
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(der)
	t := jwt.NewWithClaims(jwt.SigningMethodPS256, jwt.MapClaims{
		"aud": s.TokenURL, "iss": s.ClientID, "sub": s.ClientID, "jti": hex.EncodeToString(id),
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	})
	t.Header["x5t#S256"] = base64.RawURLEncoding.EncodeToString(sum[:])
	assertion, err := t.SignedString(key)
	if err != nil {
		return nil, errors.New("identity: cannot sign the assertion")
	}
	form := url.Values{
		"grant_type": {"client_credentials"}, "client_id": {s.ClientID}, "scope": {storageResource + ".default"},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"}, "client_assertion": {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req, nil
}
