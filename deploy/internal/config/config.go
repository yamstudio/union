// Package config reads the deploy service's configuration file: plain key=value lines, written by converge from values the owner
// supplies at converge time (tenant, audiences, storage URL). It holds no secret. Every value is validated here, and the services
// refuse to start on a bad file.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Config is the validated service configuration.
type Config struct {
	Issuer     string // exact token issuer
	JWKSURL    string // the tenant's signing keys
	Audiences  []string
	ImagesURL  string // https URL of the images container
	BackupsURL string // optional: https URL of the backups container (empty: no offsite backup)
	Domain     string // public wildcard domain
	// The host signs in to Entra as this app registration, with a certificate.
	IdentityClientID   string
	IdentityCredential string // PEM file: private key and certificate
	TokenURL           string
	Listen             string // loopback address the parser listens on
}

var (
	guidRE   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	domainRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)
	httpsRE  = regexp.MustCompile(`^https://[a-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$`)
	listenRE = regexp.MustCompile(`^127\.0\.0\.1:[0-9]{2,5}$`)
	audRE    = regexp.MustCompile(`^api://[A-Za-z0-9._-]{1,128}$`)
)

// Load reads and validates a file.
func Load(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	return Read(f)
}

// Read parses and validates configuration text.
func Read(r io.Reader) (Config, error) {
	kv := map[string]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		ln := strings.TrimSpace(sc.Text())
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		k, v, ok := strings.Cut(ln, "=")
		if !ok || k == "" {
			return Config{}, errors.New("config: malformed line")
		}
		if _, dup := kv[k]; dup {
			return Config{}, fmt.Errorf("config: duplicate key %s", k)
		}
		kv[k] = v
	}
	if err := sc.Err(); err != nil {
		return Config{}, err
	}
	return Parse(kv)
}

// Parse validates a key map.
func Parse(kv map[string]string) (Config, error) {
	known := map[string]bool{"tenant": true, "audience-uri": true, "audience-id": true, "images-url": true, "backups-url": true, "domain": true, "login-url": true, "identity-client-id": true, "identity-credential": true, "listen": true}
	for k := range kv {
		if !known[k] {
			return Config{}, fmt.Errorf("config: unknown key %s", k)
		}
	}
	var c Config
	if !guidRE.MatchString(kv["tenant"]) {
		return c, errors.New("config: tenant")
	}
	login := kv["login-url"]
	if login == "" {
		login = "https://login.microsoftonline.com"
	}
	if !httpsRE.MatchString(login) || strings.HasSuffix(login, "/") {
		return c, errors.New("config: login-url")
	}
	c.Issuer = login + "/" + kv["tenant"] + "/v2.0"
	c.JWKSURL = login + "/" + kv["tenant"] + "/discovery/v2.0/keys"
	if !audRE.MatchString(kv["audience-uri"]) || !guidRE.MatchString(kv["audience-id"]) {
		return c, errors.New("config: audience")
	}
	c.Audiences = []string{kv["audience-uri"], kv["audience-id"]}
	if !httpsRE.MatchString(kv["images-url"]) || strings.HasSuffix(kv["images-url"], "/") {
		return c, errors.New("config: images-url must be https")
	}
	c.ImagesURL = kv["images-url"]
	if v := kv["backups-url"]; v != "" {
		if !httpsRE.MatchString(v) || strings.HasSuffix(v, "/") {
			return c, errors.New("config: backups-url must be https")
		}
		c.BackupsURL = v
	}
	if !domainRE.MatchString(kv["domain"]) {
		return c, errors.New("config: domain")
	}
	c.Domain = kv["domain"]
	if !guidRE.MatchString(kv["identity-client-id"]) || !filepath.IsAbs(kv["identity-credential"]) {
		return c, errors.New("config: identity-client-id and identity-credential")
	}
	c.IdentityClientID, c.IdentityCredential = kv["identity-client-id"], kv["identity-credential"]
	c.TokenURL = login + "/" + kv["tenant"] + "/oauth2/v2.0/token"
	c.Listen = kv["listen"]
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8480"
	}
	if !listenRE.MatchString(c.Listen) {
		return c, errors.New("config: listen must be a loopback address")
	}
	return c, nil
}
