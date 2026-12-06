// Package blob downloads one image archive with the host identity and checks its sha256 before anything else touches it.
package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// TokenFunc returns a storage bearer token for the host identity.
type TokenFunc func(ctx context.Context) (string, error)

// Client fetches blobs under Base (an https URL of the images container).
type Client struct {
	Base     string
	Token    TokenFunc
	HTTP     *http.Client
	MaxBytes int64
	// AllowHTTP is for tests only.
	AllowHTTP bool
}

var (
	ErrHash = errors.New("sha256 mismatch")
	ErrSize = errors.New("blob too large")
)

// Upload creates the blob name under Base from the file at path, refusing to replace an existing one (If-None-Match), and records the
// file's sha256 as metadata so a later Fetch can verify what it gets back. It is one Put Blob call: the identity that uploads needs
// write on the container and nothing else.
func (c *Client) Upload(ctx context.Context, name, path string) error {
	if !strings.HasPrefix(c.Base, "https://") && !(c.AllowHTTP && strings.HasPrefix(c.Base, "http://")) {
		return errors.New("blob base must be https")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	tok, err := c.Token(ctx)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, strings.TrimRight(c.Base, "/")+"/"+name, f)
	if err != nil {
		return err
	}
	req.ContentLength = n
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("x-ms-version", "2023-11-03")
	req.Header.Set("x-ms-blob-type", "BlockBlob")
	req.Header.Set("x-ms-meta-sha256", hex.EncodeToString(h.Sum(nil)))
	req.Header.Set("If-None-Match", "*")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{}
	}
	cl := *hc
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := cl.Do(req)
	if err != nil {
		return fmt.Errorf("upload: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("upload: status %d", resp.StatusCode)
	}
	return nil
}

// Fetch downloads a blob that Upload wrote and checks it against the sha256 Upload recorded. The file is created in dir and removed on
// any failure; a blob with no recorded hash is refused.
func (c *Client) Fetch(ctx context.Context, name, dir string) (string, error) {
	if !strings.HasPrefix(c.Base, "https://") && !(c.AllowHTTP && strings.HasPrefix(c.Base, "http://")) {
		return "", errors.New("blob base must be https")
	}
	tok, err := c.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.Base, "/")+"/"+name, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("x-ms-version", "2023-11-03")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{}
	}
	cl := *hc
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := cl.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch: status %d", resp.StatusCode)
	}
	want := resp.Header.Get("x-ms-meta-sha256")
	if len(want) != 64 {
		return "", errors.New("fetch: the blob records no sha256")
	}
	if resp.ContentLength > c.MaxBytes {
		return "", ErrSize
	}
	f, err := os.CreateTemp(dir, ".fetch-*")
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(f.Name())
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, c.MaxBytes+1))
	if err != nil {
		return "", fmt.Errorf("read: %w", err)
	}
	if n > c.MaxBytes {
		return "", ErrSize
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return "", ErrHash
	}
	ok = true
	return f.Name(), nil
}

// Download writes the blob to a new file inside dir and returns its path once its sha256 equals want. On any failure the file is
// removed. name must already be validated by the request package; it is joined to Base as a path, never as a URL.
func (c *Client) Download(ctx context.Context, name, want, dir string) (string, error) {
	if !strings.HasPrefix(c.Base, "https://") && !(c.AllowHTTP && strings.HasPrefix(c.Base, "http://")) {
		return "", errors.New("blob base must be https")
	}
	tok, err := c.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.Base, "/")+"/"+name, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("x-ms-version", "2023-11-03")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{}
	}
	cl := *hc
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse } // never follow to another host
	resp, err := cl.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch: status %d", resp.StatusCode)
	}
	if resp.ContentLength > c.MaxBytes {
		return "", ErrSize
	}
	f, err := os.CreateTemp(dir, ".blob-*")
	if err != nil {
		return "", err
	}
	path := f.Name()
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(path)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, c.MaxBytes+1))
	if err != nil {
		return "", fmt.Errorf("read: %w", err)
	}
	if n > c.MaxBytes {
		return "", ErrSize
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return "", ErrHash
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	final := filepath.Join(dir, "blob-"+want+".tar.gz")
	if err := os.Rename(path, final); err != nil {
		return "", err
	}
	ok = true
	return final, nil
}
