// Package token validates the Entra app-only access token that authorizes a deployment.
//
// It is the one place that decides who the caller is. Every failure returns the same ErrUnauthorized so a caller learns nothing about
// why; the reason is available to the operator through Reason on the returned *Error, for the journal only.
package token

import (
	"crypto/rsa"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// MaxTokenBytes bounds what is parsed. Entra app tokens are about 1.5 KB.
const MaxTokenBytes = 8 * 1024

// DeployRole is the app role union defines and each app grants to its own deploy identity.
const DeployRole = "deploy"

// ErrUnauthorized is what callers see for every failure.
var ErrUnauthorized = errors.New("unauthorized")

// Error carries the operator-only reason behind ErrUnauthorized.
type Error struct{ Reason string }

func (e *Error) Error() string   { return "unauthorized" }
func (e *Error) Is(t error) bool { return t == ErrUnauthorized }

func deny(format string, a ...any) error { return &Error{Reason: fmt.Sprintf(format, a...)} }

// KeySource returns the RSA public key for a key id, or an error. Implementations must bound how often they go to the network.
type KeySource interface {
	Key(kid string) (*rsa.PublicKey, error)
}

// Config is fixed at start-up. Issuer and audiences are exact string matches.
type Config struct {
	Issuer    string   // exact, includes the tenant, for example https://login.example.com/<tenant>/v2.0
	Audiences []string // the union API's application id URI and client id GUID forms
	Keys      KeySource
	Now       func() time.Time // nil means time.Now
	Skew      time.Duration    // clock skew allowance, at most one minute
}

// Validator checks tokens.
type Validator struct {
	cfg Config
}

// Claims is what a valid token yields. OID is the caller's namespace.
type Claims struct {
	OID string
}

var guidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// New returns a validator; it refuses a configuration that would weaken a check.
func New(cfg Config) (*Validator, error) {
	if cfg.Issuer == "" || len(cfg.Audiences) == 0 || cfg.Keys == nil {
		return nil, errors.New("token: issuer, audiences and key source are required")
	}
	if slices.Contains(cfg.Audiences, "") {
		return nil, errors.New("token: empty audience")
	}
	if cfg.Skew < 0 || cfg.Skew > time.Minute {
		return nil, errors.New("token: skew must be between 0 and one minute")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Validator{cfg: cfg}, nil
}

type entraClaims struct {
	jwt.RegisteredClaims
	Roles []string `json:"roles"`
	Scp   *string  `json:"scp"`
	Idtyp string   `json:"idtyp"`
	OID   string   `json:"oid"`
}

// Validate returns the caller's identity or an *Error (which Is ErrUnauthorized).
func (v *Validator) Validate(raw string) (Claims, error) {
	if raw == "" || len(raw) > MaxTokenBytes {
		return Claims{}, deny("token missing or too large")
	}
	if strings.Count(raw, ".") != 2 {
		return Claims{}, deny("not a compact jws")
	}
	var c entraClaims
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{"RS256"}), // no none, no HS*, no other RSA or EC
		jwt.WithTimeFunc(v.cfg.Now),
		jwt.WithLeeway(v.cfg.Skew),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithIssuer(v.cfg.Issuer),
	)
	tok, err := parser.ParseWithClaims(raw, &c, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != "RS256" {
			return nil, errors.New("algorithm")
		}
		kid, _ := t.Header["kid"].(string)
		if kid == "" || len(kid) > 128 {
			return nil, errors.New("kid")
		}
		// Reject any header that tries to name a key by location.
		for _, h := range []string{"jku", "jwk", "x5u", "x5c", "crit"} {
			if _, ok := t.Header[h]; ok {
				return nil, errors.New("header " + h)
			}
		}
		return v.cfg.Keys.Key(kid)
	})
	if err != nil || tok == nil || !tok.Valid {
		return Claims{}, deny("jws: %v", err)
	}
	if c.NotBefore == nil {
		// Entra sets nbf; a token without it is not one we issued a role to.
		return Claims{}, deny("no nbf")
	}
	aud, err := c.GetAudience()
	if err != nil || len(aud) != 1 || !slices.Contains(v.cfg.Audiences, aud[0]) {
		return Claims{}, deny("audience")
	}
	if !slices.Contains(c.Roles, DeployRole) {
		return Claims{}, deny("role")
	}
	// idtyp is an optional claim in Entra: the identity layer requests it, but a token without it is still an app token when it carries
	// the app role (only app identities can hold it, the role admits no users) and no delegated scope. A present idtyp must say app.
	if (c.Idtyp != "" && c.Idtyp != "app") || c.Scp != nil {
		return Claims{}, deny("not an app-only token")
	}
	if !guidRE.MatchString(c.OID) {
		return Claims{}, deny("oid")
	}
	return Claims{OID: c.OID}, nil
}
