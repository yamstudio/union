package signer

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

const (
	// Audience is the value Entra requires in an assertion offered for a federated credential.
	Audience = "api://AzureADTokenExchange"
	// SubjectPrefix starts every subject; the rest is the lowercase Entra object id of the identity that deploys the app. The label is
	// never used: it is only a first-come claim, and the object id is what the host authenticated.
	SubjectPrefix = "union:"
	// Backdate puts the start of an assertion (both its issued-at and not-before times) a little in the past, so a clock slightly
	// ahead of Entra's does not make a fresh assertion look like one from the future.
	Backdate = time.Minute
)

var (
	oidRE     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	issuerRE  = regexp.MustCompile(`^https://[a-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$`)
	subjectRE = regexp.MustCompile(`^union:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// Signer produces RS256 signatures. The file-backed one is RSASigner; the interface is the one seam to replace if the key ever moves
// somewhere that can sign but not be read.
type Signer interface {
	KeyID() string
	// Sign returns the RS256 signature of the JWS signing input (the dot-joined, encoded header and claims).
	Sign(signingInput []byte) ([]byte, error)
}

// RSASigner signs with a key held in memory.
type RSASigner struct {
	key *rsa.PrivateKey
	kid string
}

// NewRSASigner wraps a loaded key.
func NewRSASigner(key *rsa.PrivateKey) *RSASigner {
	return &RSASigner{key: key, kid: KeyID(&key.PublicKey)}
}

// KeyID implements Signer.
func (s *RSASigner) KeyID() string { return s.kid }

// Sign implements Signer.
func (s *RSASigner) Sign(in []byte) ([]byte, error) {
	sum := sha256.Sum256(in)
	return rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
}

// ValidIssuer checks the issuer URL. It must be https and must not end in a slash: Entra compares the issuer of an assertion with the
// one in the federated credential character by character, so there is exactly one spelling.
func ValidIssuer(iss string) error {
	if !issuerRE.MatchString(iss) || strings.HasSuffix(iss, "/") || strings.Contains(iss, "..") {
		return errors.New("signer: issuer must be an https URL without a trailing slash")
	}
	return nil
}

// Subject is the subject for an app whose deploying identity has this object id.
func Subject(oid string) (string, error) {
	if !oidRE.MatchString(oid) {
		return "", errors.New("signer: object id")
	}
	return SubjectPrefix + oid, nil
}

type header struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

type claims struct {
	Iss string `json:"iss"`
	Sub string `json:"sub"`
	Aud string `json:"aud"`
	Iat int64  `json:"iat"`
	Nbf int64  `json:"nbf"`
	Exp int64  `json:"exp"`
	Jti string `json:"jti"`
}

// Mint builds and signs one assertion, valid from a minute before now until the lifetime after now.
func Mint(s Signer, issuer, subject string, now time.Time, lifetime time.Duration) (string, error) {
	if err := ValidIssuer(issuer); err != nil {
		return "", err
	}
	if !subjectRE.MatchString(subject) {
		return "", errors.New("signer: subject")
	}
	if lifetime <= 0 || lifetime > 24*time.Hour {
		return "", errors.New("signer: lifetime")
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	h, err := json.Marshal(header{Alg: "RS256", Kid: s.KeyID(), Typ: "JWT"})
	if err != nil {
		return "", err
	}
	start := now.Add(-Backdate).Unix()
	c, err := json.Marshal(claims{Iss: issuer, Sub: subject, Aud: Audience, Iat: start, Nbf: start, Exp: now.Add(lifetime).Unix(), Jti: b64(id)})
	if err != nil {
		return "", err
	}
	input := b64(h) + "." + b64(c)
	sig, err := s.Sign([]byte(input))
	if err != nil {
		return "", err
	}
	return input + "." + b64(sig), nil
}
