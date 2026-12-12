// Package signer is the federation signer's logic. It holds one RSA key and writes each opted-in app a short-lived signed assertion that
// the app exchanges with Entra for an access token in its own identity (docs/WORKERS.md, "Access to Azure resources"). Nothing here
// listens on a socket or reads anything an app writes: the apps to serve come from a root-owned list, and the subject of every
// assertion is derived from that list, never from a request.
package signer

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"syscall"
)

// KeyBits is the size of the signing key, and the smallest a key file may have.
const KeyBits = 3072

// Key file names inside the key directory. The staged key is the next one: it is listed for publishing before it signs anything.
const (
	CurrentKey = "current.pem"
	NextKey    = "next.pem"
)

// ErrExists is returned when a key file is already there: a key is never replaced in place.
var ErrExists = errors.New("signer: key file exists")

// Generate creates a new key and writes it to path, mode 0400, refusing to replace an existing file. The file appears whole or not at
// all (written aside, flushed, then linked into place), so a crash cannot leave a partial key that blocks the next attempt.
func Generate(path string) (*rsa.PrivateKey, error) {
	key, err := rsa.GenerateKey(rand.Reader, KeyBits)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	data := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".key-*") // created exclusively, mode 0600
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o400); err != nil {
		tmp.Close()
		return nil, err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Link(tmp.Name(), path); err != nil { // fails when path exists, and never replaces it
		if errors.Is(err, fs.ErrExist) {
			return nil, ErrExists
		}
		return nil, err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return key, nil
}

// Load reads a key file. It refuses anything that is not a plain file owned by the running user, readable by nobody else, holding one
// RSA key of at least KeyBits: a swapped or loosened file is not used.
func Load(path string) (*rsa.PrivateKey, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("signer: key is not a plain file")
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("signer: key file is accessible to other users")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return nil, errors.New("signer: key file is not owned by the signer")
	}
	data, err := io.ReadAll(io.LimitReader(f, 16<<10))
	if err != nil {
		return nil, err
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(rest) != 0 {
		return nil, errors.New("signer: key file is not one PKCS#8 key")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("signer: key does not parse")
	}
	key, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("signer: key is not RSA")
	}
	if key.N.BitLen() < KeyBits {
		return nil, fmt.Errorf("signer: key is smaller than %d bits", KeyBits)
	}
	if err := key.Validate(); err != nil {
		return nil, errors.New("signer: key is inconsistent")
	}
	return key, nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func exponent(pub *rsa.PublicKey) []byte { return new(big.Int).SetInt64(int64(pub.E)).Bytes() }

// KeyID is the RFC 7638 thumbprint of the public key. It is the `kid` in the header of every assertion and in the published key list,
// and the short value the owner compares when publishing a key.
func KeyID(pub *rsa.PublicKey) string {
	canonical := `{"e":"` + b64(exponent(pub)) + `","kty":"RSA","n":"` + b64(pub.N.Bytes()) + `"}`
	sum := sha256.Sum256([]byte(canonical))
	return b64(sum[:])
}

type jwk struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// JWKS renders the key list for publishing: public keys only.
func JWKS(pubs ...*rsa.PublicKey) ([]byte, error) {
	if len(pubs) == 0 {
		return nil, errors.New("signer: no keys")
	}
	list := struct {
		Keys []jwk `json:"keys"`
	}{}
	for _, p := range pubs {
		list.Keys = append(list.Keys, jwk{Kty: "RSA", Use: "sig", Alg: "RS256", Kid: KeyID(p), N: b64(p.N.Bytes()), E: b64(exponent(p))})
	}
	out, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// Promote makes the staged key the current one. The old private key is destroyed, not kept: it is no longer needed, and the
// assertions it signed expire by themselves. The caller restarts the service so it signs with the new key.
func Promote(dir string) error {
	cur, next := filepath.Join(dir, CurrentKey), filepath.Join(dir, NextKey)
	if _, err := Load(next); err != nil { // it must be a usable key before it replaces the working one
		return fmt.Errorf("staged key: %w", err)
	}
	return os.Rename(next, cur) // atomic: there is always exactly one current key
}
