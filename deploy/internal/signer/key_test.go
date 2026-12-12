package signer

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

var (
	testKeyOnce, testKey2Once sync.Once
	testKeyVal, testKey2Val   *rsa.PrivateKey
)

// testKeyOther is a second key, for the tests that need two.
func testKeyOther(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	testKey2Once.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, KeyBits)
		if err != nil {
			panic(err)
		}
		testKey2Val = k
	})
	return testKey2Val
}

// testKey is one key shared by the tests: generating a 3072-bit key takes seconds.
func testKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	testKeyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, KeyBits)
		if err != nil {
			panic(err)
		}
		testKeyVal = k
	})
	return testKeyVal
}

func pemOf(t *testing.T, k any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func writeKeyFile(t *testing.T, data []byte, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "k.pem")
	if err := os.WriteFile(p, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // the umask does not apply to chmod
		t.Fatal(err)
	}
	return p
}

func TestGenerateWritesAnOwnerReadOnlyKeyAndNeverReplacesOne(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, CurrentKey)
	k, err := Generate(p)
	if err != nil {
		t.Fatal(err)
	}
	if k.N.BitLen() != KeyBits {
		t.Fatalf("key has %d bits", k.N.BitLen())
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o400 {
		t.Fatalf("mode %v, %v", fi.Mode().Perm(), err)
	}
	loaded, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Equal(k) {
		t.Fatal("the key read back is not the key written")
	}
	before, _ := os.ReadFile(p)
	if _, err := Generate(p); !errors.Is(err, ErrExists) {
		t.Fatalf("a second generate must refuse, got %v", err)
	}
	after, _ := os.ReadFile(p)
	if string(before) != string(after) {
		t.Fatal("the existing key was changed")
	}
	// Nothing but the key is left in the directory (no half-written file for the next attempt to trip over).
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Fatalf("directory holds %d files", len(es))
	}
}

func TestLoadRefusesAKeyThatIsNotSafeToUse(t *testing.T) {
	good := pemOf(t, testKey(t))
	small, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		path string
	}{
		"group-readable":   {writeKeyFile(t, good, 0o440)},
		"world-readable":   {writeKeyFile(t, good, 0o644)},
		"too small":        {writeKeyFile(t, pemOf(t, small), 0o400)},
		"not pem":          {writeKeyFile(t, []byte("hello"), 0o400)},
		"wrong block type": {writeKeyFile(t, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testKey(t))}), 0o400)},
		"two keys":         {writeKeyFile(t, append(append([]byte{}, good...), good...), 0o400)},
		"missing":          {filepath.Join(t.TempDir(), "none")},
	}
	for name, c := range cases {
		if _, err := Load(c.path); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	// A link to a good key is not followed.
	target := writeKeyFile(t, good, 0o400)
	link := filepath.Join(t.TempDir(), "link.pem")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(link); err == nil {
		t.Error("a symlink was followed")
	}
	if _, err := Load(target); err != nil {
		t.Errorf("the good key was refused: %v", err)
	}
}

// The example of RFC 7638, section 3.1: a known key and the thumbprint the RFC gives for it.
func TestKeyIDMatchesTheRFC7638Example(t *testing.T) {
	n := "0vx7agoebGcQSuuPiLJXZptN9nndrQmbXEps2aiAFbWhM78LhWx4cbbfAAtVT86zwu1RK7aPFFxuhDR1L6tSoc_BJECPebWKRXjBZCiFV4n3oknjhMstn64tZ_2W-5JsGY4Hc5n9yBXArwl93lqt7_RN5w6Cf0h4QyQ5v-65YGjQR0_FDW2QvzqY368QQMicAtaSqzs8KJZgnYb9c7d0zgdAZHzu6qMQvRL5hajrn1n91CbOpbISD08qNLyrdkt-bFTWhAI4vMQFh6WeZu0fM4lFd2NcRwr3XPksINHaQ-G_xBniIqbw0Ls1jF44-csFCur-kEgU8awapJzKnqDKgw"
	nb, err := base64.RawURLEncoding.DecodeString(n)
	if err != nil {
		t.Fatal(err)
	}
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: 65537}
	if got, want := KeyID(pub), "NzbLsXh8uDCcd-6MNwXF4W_7noWXFZAfHkxZsRGC9Xs"; got != want {
		t.Fatalf("key id %s, want %s", got, want)
	}
}

func TestJWKSHoldsOnlyPublicKeysInTheShapeEntraReads(t *testing.T) {
	k := testKey(t)
	other := testKeyOther(t)
	out, err := JWKS(&k.PublicKey, &other.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Keys []map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Keys) != 2 {
		t.Fatalf("%d keys", len(got.Keys))
	}
	for i, key := range got.Keys {
		if key["kty"] != "RSA" || key["alg"] != "RS256" || key["use"] != "sig" || key["e"] != "AQAB" {
			t.Errorf("key %d: %v", i, key)
		}
		if key["kid"] != KeyID([]*rsa.PublicKey{&k.PublicKey, &other.PublicKey}[i]) {
			t.Errorf("key %d: kid does not match its key", i)
		}
		for _, private := range []string{"d", "p", "q", "dp", "dq", "qi"} {
			if _, ok := key[private]; ok {
				t.Errorf("key %d carries private member %s", i, private)
			}
		}
	}
	if _, err := JWKS(); err == nil {
		t.Error("an empty list was produced")
	}
}

func TestPromoteReplacesTheCurrentKeyAndRefusesAnUnusableStagedOne(t *testing.T) {
	dir := t.TempDir()
	cur := filepath.Join(dir, CurrentKey)
	next := filepath.Join(dir, NextKey)
	oldKey, err := Generate(cur)
	if err != nil {
		t.Fatal(err)
	}
	if err := Promote(dir); err == nil {
		t.Fatal("promoted with nothing staged")
	}
	if err := os.WriteFile(next, []byte("junk"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := Promote(dir); err == nil {
		t.Fatal("promoted a staged file that is not a key")
	}
	if k, err := Load(cur); err != nil || !k.Equal(oldKey) {
		t.Fatal("a refused promotion changed the current key")
	}
	if err := os.Remove(next); err != nil {
		t.Fatal(err)
	}
	newKey, err := Generate(next)
	if err != nil {
		t.Fatal(err)
	}
	if err := Promote(dir); err != nil {
		t.Fatal(err)
	}
	if k, err := Load(cur); err != nil || !k.Equal(newKey) {
		t.Fatal("the staged key is not the current key")
	}
	if _, err := os.Stat(next); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the staged file is still there")
	}
}
