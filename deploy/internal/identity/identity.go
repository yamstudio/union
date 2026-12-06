// Package identity reads the host's managed-identity token for the storage service from the instance metadata endpoint. Only the
// helper (root) calls it; app uids cannot reach that address. The token is cached until shortly before it expires and never logged.
package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// DefaultEndpoint is the instance metadata token endpoint.
const DefaultEndpoint = "http://169.254.169.254/metadata/identity/oauth2/token"

const storageResource = "https://storage.azure.com/"

// Source returns storage tokens.
type Source struct {
	Endpoint string // DefaultEndpoint when empty
	HTTP     *http.Client
	Now      func() time.Time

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
	ep := s.Endpoint
	if ep == "" {
		ep = DefaultEndpoint
	}
	u, err := url.Parse(ep)
	if err != nil {
		return "", errors.New("identity: bad endpoint")
	}
	q := u.Query()
	q.Set("api-version", "2018-02-01")
	q.Set("resource", storageResource)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata", "true")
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
		ExpiresIn   string `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&out); err != nil || out.AccessToken == "" {
		return "", errors.New("identity: unexpected answer")
	}
	secs, err := strconv.Atoi(out.ExpiresIn)
	if err != nil || secs < 60 {
		secs = 300 // unknown lifetime: use it briefly
	}
	s.token, s.expires = out.AccessToken, now().Add(time.Duration(secs)*time.Second)
	return s.token, nil
}
