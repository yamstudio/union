package signer

import (
	"crypto/rsa"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testIssuer = "https://keys.example.net/issuer"
	testOID    = "11111111-1111-4111-8111-111111111111"
	testOID2   = "22222222-2222-4222-8222-222222222222"
	// testOIDHex has letters, so upper-casing it changes it.
	testOIDHex = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
)

var testNow = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

// verify checks an assertion the way a relying party would, with a library that is not ours.
func verify(t *testing.T, tok string, pub *rsa.PublicKey, at time.Time) (*jwt.Token, error) {
	t.Helper()
	return jwt.Parse(tok, func(*jwt.Token) (any, error) { return pub, nil },
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(testIssuer), jwt.WithAudience(Audience),
		jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithTimeFunc(func() time.Time { return at }))
}

func TestMintProducesAnAssertionEntraWouldAccept(t *testing.T) {
	k := testKey(t)
	s := NewRSASigner(k)
	sub, err := Subject(testOID)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := Mint(s, testIssuer, sub, testNow, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := verify(t, tok, &k.PublicKey, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Header["kid"] != KeyID(&k.PublicKey) || parsed.Header["alg"] != "RS256" {
		t.Errorf("header %v", parsed.Header)
	}
	c := parsed.Claims.(jwt.MapClaims)
	if c["sub"] != "union:"+testOID || c["iss"] != testIssuer || c["aud"] != "api://AzureADTokenExchange" {
		t.Errorf("claims %v", c)
	}
	exp, _ := c["exp"].(float64)
	nbf, _ := c["nbf"].(float64)
	iat, _ := c["iat"].(float64)
	if int64(exp) != testNow.Add(time.Hour).Unix() {
		t.Errorf("exp %v", exp)
	}
	if int64(nbf) != testNow.Add(-Backdate).Unix() || int64(iat) != int64(nbf) {
		t.Errorf("nbf %v, iat %v", nbf, iat)
	}
	if c["jti"] == "" || c["jti"] == nil {
		t.Error("no jti")
	}
	// Valid a little before it was written, so a clock slightly ahead of Entra's still works.
	if _, err := verify(t, tok, &k.PublicKey, testNow.Add(-30*time.Second)); err != nil {
		t.Errorf("not yet valid just before: %v", err)
	}
	// And not after its lifetime.
	if _, err := verify(t, tok, &k.PublicKey, testNow.Add(time.Hour+time.Minute)); err == nil {
		t.Error("accepted after expiry")
	}
	// Another key does not verify it, and a changed claim breaks the signature.
	other := testKeyOther(t)
	if _, err := verify(t, tok, &other.PublicKey, testNow); err == nil {
		t.Error("verified with the wrong key")
	}
	parts := strings.Split(tok, ".")
	forged := parts[0] + "." + strings.Replace(parts[1], parts[1][len(parts[1])-4:], "AAAA", 1) + "." + parts[2]
	if _, err := verify(t, forged, &k.PublicKey, testNow); err == nil {
		t.Error("verified an altered assertion")
	}
}

func TestEveryAssertionHasItsOwnID(t *testing.T) {
	s := NewRSASigner(testKey(t))
	sub, _ := Subject(testOID)
	a, _ := Mint(s, testIssuer, sub, testNow, time.Hour)
	b, _ := Mint(s, testIssuer, sub, testNow, time.Hour)
	if a == b {
		t.Fatal("two assertions are identical")
	}
}

func TestMintRefusesWhatItShouldNotSign(t *testing.T) {
	s := NewRSASigner(testKey(t))
	sub, _ := Subject(testOID)
	for name, c := range map[string]struct {
		iss, sub string
		life     time.Duration
	}{
		"http issuer":       {"http://keys.example.net/i", sub, time.Hour},
		"trailing slash":    {testIssuer + "/", sub, time.Hour},
		"no issuer":         {"", sub, time.Hour},
		"issuer with query": {testIssuer + "?x=1", sub, time.Hour},
		"label as subject":  {testIssuer, "union:myapp", time.Hour},
		"no prefix":         {testIssuer, testOID, time.Hour},
		"upper-case oid":    {testIssuer, "union:" + strings.ToUpper(testOIDHex), time.Hour},
		"empty subject":     {testIssuer, "", time.Hour},
		"zero lifetime":     {testIssuer, sub, 0},
		"day and a second":  {testIssuer, sub, 24*time.Hour + time.Second},
	} {
		if _, err := Mint(s, c.iss, c.sub, testNow, c.life); err == nil {
			t.Errorf("%s: signed", name)
		}
	}
	if _, err := Subject("not-an-oid"); err == nil {
		t.Error("a subject was made from a bad object id")
	}
	if _, err := Subject(testOIDHex); err != nil {
		t.Error("a lower-case object id with letters was refused")
	}
	if _, err := Subject(strings.ToUpper(testOIDHex)); err == nil {
		t.Error("a subject was made from an upper-case object id")
	}
}
