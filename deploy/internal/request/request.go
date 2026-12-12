// Package request parses and validates what a deployment caller sends. The caller never supplies a namespace, command, user name,
// port or a path outside its own blob prefix; everything that survives is matched against a strict pattern, never interpreted.
package request

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// MaxBodyBytes caps the JSON body.
const MaxBodyBytes = 16 * 1024

const (
	maxEnvEntries = 64
	maxEnvValue   = 1024
)

var (
	sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// A blob name is <oid>/<tag>-<sha256>.tar.gz: one prefix directory, a plain file name, no dots segments.
	blobRE   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.tar\.gz$`)
	envKeyRE = regexp.MustCompile(`^(APP|ASPNETCORE|DOTNET)_[A-Za-z0-9_]{1,64}$`) // mixed case: DOTNET_gcConcurrent is spelled that way
	// Values: printable ASCII without control characters; no NUL, newline or quote handling is ever needed downstream.
	envValRE = regexp.MustCompile(`^[\x20-\x7e]*$`)
	labelRE  = regexp.MustCompile(`^[a-z][a-z0-9-]{1,23}$`)
)

// reservedEnv are never settable even though they match an allowed prefix: they steer the platform contract.
var reservedEnv = map[string]bool{"APP_SOCKET": true, "APP_DATA": true, "APP_SCRATCH": true, "APP_PUBLIC_URL": true, "ASPNETCORE_URLS": true, "ASPNETCORE_HTTP_PORTS": true, "ASPNETCORE_HTTPS_PORTS": true, "DOTNET_STARTUP_HOOKS": true, "ASPNETCORE_HOSTINGSTARTUPASSEMBLIES": true, "DOTNET_ADDITIONAL_DEPS": true}

// reservedLabels cannot be claimed by an app.
var reservedLabels = map[string]bool{"union": true, "deploy": true, "www": true, "health": true, "admin": true, "api": true, "mail": true, "public": true, "template0": true, "template1": true, "postgres": true, "union-fed": true}

// Deployment is a validated create request.
type Deployment struct {
	Blob   string            `json:"blob"`
	SHA256 string            `json:"sha256"`
	Env    map[string]string `json:"env"`
}

// ErrInvalid is returned for every malformed request; the detail is for the operator log.
var ErrInvalid = errors.New("invalid request")

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// ParseDeployment reads at most MaxBodyBytes, rejects unknown fields and trailing data, and validates against the caller's oid.
func ParseDeployment(body io.Reader, oid string) (Deployment, error) {
	raw, err := io.ReadAll(io.LimitReader(body, MaxBodyBytes+1))
	if err != nil || len(raw) > MaxBodyBytes {
		return Deployment{}, bad("body")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var d Deployment
	if err := dec.Decode(&d); err != nil {
		return Deployment{}, bad("json")
	}
	if dec.More() {
		return Deployment{}, bad("trailing data")
	}
	if err := Validate(d, oid); err != nil {
		return Deployment{}, err
	}
	return d, nil
}

// Validate checks a deployment against the caller's oid. The privileged helper calls it again at its own boundary: it never trusts
// that the parser ran.
func Validate(d Deployment, oid string) error {
	if !sha256RE.MatchString(d.SHA256) {
		return bad("sha256")
	}
	if !blobRE.MatchString(d.Blob) || !strings.HasPrefix(d.Blob, oid+"/") {
		return bad("blob")
	}
	if !strings.Contains(d.Blob, d.SHA256) {
		return bad("blob name does not carry the sha256")
	}
	return ValidEnv(d.Env)
}

// ValidEnv checks the environment a caller may set: the allowed prefixes, no platform-steering names, printable values, bounded size.
func ValidEnv(env map[string]string) error {
	if len(env) > maxEnvEntries {
		return bad("env size")
	}
	for k, v := range env {
		if !envKeyRE.MatchString(k) || reservedEnv[strings.ToUpper(k)] || len(v) > maxEnvValue || !envValRE.MatchString(v) {
			return bad("env entry")
		}
	}
	return nil
}

// ValidLabel reports whether l is a claimable hostname label (grammar and not reserved).
func ValidLabel(l string) bool { return labelRE.MatchString(l) && !reservedLabels[l] }
