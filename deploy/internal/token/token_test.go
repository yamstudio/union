package token

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	issuer = "https://login.example.com/00000000-0000-0000-0000-000000000001/v2.0"
	aud    = "api://unicorn"
	audID  = "00000000-0000-0000-0000-0000000000aa"
	oid    = "12345678-1234-1234-1234-1234567890ab"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

type fixed map[string]*rsa.PublicKey

func (f fixed) Key(kid string) (*rsa.PublicKey, error) {
	if k, ok := f[kid]; ok {
		return k, nil
	}
	return nil, jwt.ErrTokenUnverifiable
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func good() jwt.MapClaims {
	return jwt.MapClaims{
		"iss": issuer, "aud": aud, "oid": oid, "idtyp": "app", "roles": []string{"deploy"},
		"iat": now.Add(-time.Minute).Unix(), "nbf": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix(),
	}
}

func mint(t *testing.T, m jwt.SigningMethod, key any, kid string, c jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(m, c)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func setup(t *testing.T) (*Validator, *rsa.PrivateKey) {
	t.Helper()
	k := newKey(t)
	v, err := New(Config{Issuer: issuer, Audiences: []string{aud, audID}, Keys: fixed{"k1": &k.PublicKey}, Now: func() time.Time { return now }, Skew: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return v, k
}

func TestAccepts(t *testing.T) {
	v, k := setup(t)
	for _, a := range []string{aud, audID} {
		c := good()
		c["aud"] = a
		got, err := v.Validate(mint(t, jwt.SigningMethodRS256, k, "k1", c))
		if err != nil || got.OID != oid {
			t.Fatalf("aud %s: %v %v", a, got, err)
		}
	}
}

// idtyp is an optional claim: an app token that lacks it is accepted because the role itself is only ever issued to app identities.
func TestAcceptsWithoutIdtyp(t *testing.T) {
	v, k := setup(t)
	c := good()
	delete(c, "idtyp")
	if got, err := v.Validate(mint(t, jwt.SigningMethodRS256, k, "k1", c)); err != nil || got.OID != oid {
		t.Fatalf("%v %v", got, err)
	}
}

func TestRefuses(t *testing.T) {
	v, k := setup(t)
	other := newKey(t)
	with := func(f func(c jwt.MapClaims)) string {
		c := good()
		f(c)
		return mint(t, jwt.SigningMethodRS256, k, "k1", c)
	}
	none := func() string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT","kid":"k1"}`))
		b, _ := json.Marshal(good())
		return h + "." + base64.RawURLEncoding.EncodeToString(b) + "."
	}
	// Algorithm confusion: an HS256 token keyed with the public key's bytes.
	pubDER := k.PublicKey.N.Bytes()
	cases := map[string]string{
		"wrong audience":          with(func(c jwt.MapClaims) { c["aud"] = "api://someone-else" }),
		"two audiences":           with(func(c jwt.MapClaims) { c["aud"] = []string{aud, "api://x"} }),
		"wrong issuer":            with(func(c jwt.MapClaims) { c["iss"] = "https://login.example.com/other/v2.0" }),
		"issuer prefix":           with(func(c jwt.MapClaims) { c["iss"] = issuer + "/x" }),
		"missing role":            with(func(c jwt.MapClaims) { delete(c, "roles") }),
		"other role":              with(func(c jwt.MapClaims) { c["roles"] = []string{"reader"} }),
		"role as string":          with(func(c jwt.MapClaims) { c["roles"] = "deploy" }),
		"expired":                 with(func(c jwt.MapClaims) { c["exp"] = now.Add(-time.Hour).Unix() }),
		"expired beyond skew":     with(func(c jwt.MapClaims) { c["exp"] = now.Add(-31 * time.Second).Unix() }),
		"no exp":                  with(func(c jwt.MapClaims) { delete(c, "exp") }),
		"not yet valid":           with(func(c jwt.MapClaims) { c["nbf"] = now.Add(time.Hour).Unix() }),
		"no nbf":                  with(func(c jwt.MapClaims) { delete(c, "nbf") }),
		"issued in the future":    with(func(c jwt.MapClaims) { c["iat"] = now.Add(time.Hour).Unix() }),
		"user token (scp)":        with(func(c jwt.MapClaims) { c["scp"] = "access_as_user" }),
		"user token (idtyp user)": with(func(c jwt.MapClaims) { c["idtyp"] = "user" }),
		"idtyp service":           with(func(c jwt.MapClaims) { c["idtyp"] = "service" }),
		"no idtyp but a scope":    with(func(c jwt.MapClaims) { delete(c, "idtyp"); c["scp"] = "access_as_user" }),
		"oid not a guid":          with(func(c jwt.MapClaims) { c["oid"] = "../../etc" }),
		"oid uppercase":           with(func(c jwt.MapClaims) { c["oid"] = strings.ToUpper(oid) }),
		"oid with path":           with(func(c jwt.MapClaims) { c["oid"] = oid + "/x" }),
		"no oid":                  with(func(c jwt.MapClaims) { delete(c, "oid") }),
		"alg none":                none(),
		"HS256 with public key":   mint(t, jwt.SigningMethodHS256, pubDER, "k1", good()),
		"RS384":                   mint(t, jwt.SigningMethodRS384, k, "k1", good()),
		"RS512":                   mint(t, jwt.SigningMethodRS512, k, "k1", good()),
		"other key, same kid":     mint(t, jwt.SigningMethodRS256, other, "k1", good()),
		"unknown kid":             mint(t, jwt.SigningMethodRS256, k, "nope", good()),
		"no kid":                  mint(t, jwt.SigningMethodRS256, k, "", good()),
		"empty":                   "",
		"not a jws":               "abc",
		"four parts":              "a.b.c.d",
		"oversized":               strings.Repeat("a", MaxTokenBytes+1),
	}
	for name, raw := range cases {
		_, err := v.Validate(raw)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if err != ErrUnauthorized && !errorsIs(err) {
			t.Errorf("%s: error does not match ErrUnauthorized: %v", name, err)
		}
		if err.Error() != "unauthorized" {
			t.Errorf("%s: error text leaks a reason: %q", name, err.Error())
		}
	}
}

func errorsIs(err error) bool { _, ok := err.(*Error); return ok }

func TestTamperedPayloadAndSignature(t *testing.T) {
	v, k := setup(t)
	raw := mint(t, jwt.SigningMethodRS256, k, "k1", good())
	parts := strings.Split(raw, ".")
	evil := good()
	evil["oid"] = "ffffffff-ffff-ffff-ffff-ffffffffffff"
	b, _ := json.Marshal(evil)
	forged := parts[0] + "." + base64.RawURLEncoding.EncodeToString(b) + "." + parts[2]
	if _, err := v.Validate(forged); err == nil {
		t.Error("payload swapped under an old signature was accepted")
	}
	if _, err := v.Validate(parts[0] + "." + parts[1] + "." + parts[2][:len(parts[2])-4] + "AAAA"); err == nil {
		t.Error("damaged signature was accepted")
	}
}

func TestHeaderKeyLocationsRefused(t *testing.T) {
	v, k := setup(t)
	for _, h := range []string{"jku", "x5u", "jwk", "x5c", "crit"} {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, good())
		tok.Header["kid"] = "k1"
		tok.Header[h] = "https://evil.example.com/keys"
		s, _ := tok.SignedString(k)
		if _, err := v.Validate(s); err == nil {
			t.Errorf("header %s accepted", h)
		}
	}
}

func TestConfigRefusesWeakening(t *testing.T) {
	k := fixed{}
	for name, c := range map[string]Config{
		"no issuer":   {Audiences: []string{aud}, Keys: k},
		"no audience": {Issuer: issuer, Keys: k},
		"empty aud":   {Issuer: issuer, Audiences: []string{""}, Keys: k},
		"no keys":     {Issuer: issuer, Audiences: []string{aud}},
		"big skew":    {Issuer: issuer, Audiences: []string{aud}, Keys: k, Skew: time.Hour},
	} {
		if _, err := New(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func jwksDoc(keys map[string]*rsa.PublicKey) []byte {
	type jk struct{ Kty, Use, Kid, N, E string }
	var out struct{ Keys []jk }
	for kid, p := range keys {
		out.Keys = append(out.Keys, jk{"RSA", "sig", kid, base64.RawURLEncoding.EncodeToString(p.N.Bytes()), "AQAB"})
	}
	b, _ := json.Marshal(map[string]any{"keys": func() []map[string]string {
		var r []map[string]string
		for _, k := range out.Keys {
			r = append(r, map[string]string{"kty": k.Kty, "use": k.Use, "kid": k.Kid, "n": k.N, "e": k.E})
		}
		return r
	}()})
	return b
}

func TestJWKSCachesAndBoundsRefresh(t *testing.T) {
	k := newKey(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(jwksDoc(map[string]*rsa.PublicKey{"k1": &k.PublicKey}))
	}))
	defer srv.Close()
	clock := now
	j := &JWKS{URL: srv.URL, MinRefresh: 5 * time.Minute, Now: func() time.Time { return clock }}
	if _, err := j.Key("k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Key("k1"); err != nil || hits.Load() != 1 {
		t.Fatalf("a known key must come from the cache: hits=%d err=%v", hits.Load(), err)
	}
	for i := 0; i < 50; i++ {
		if _, err := j.Key("forged-" + string(rune('a'+i%26))); err == nil {
			t.Fatal("unknown key id accepted")
		}
	}
	if hits.Load() > 2 {
		t.Fatalf("forged key ids caused %d fetches", hits.Load())
	}
	clock = clock.Add(6 * time.Minute)
	before := hits.Load()
	_, _ = j.Key("forged-z")
	if hits.Load() != before+1 {
		t.Fatalf("refresh after the interval expected, hits %d -> %d", before, hits.Load())
	}
}

func TestJWKSRejectsWeakAndBadDocuments(t *testing.T) {
	weak, _ := rsa.GenerateKey(rand.Reader, 1024)
	for name, body := range map[string][]byte{
		"1024-bit key": jwksDoc(map[string]*rsa.PublicKey{"w": &weak.PublicKey}),
		"not json":     []byte("<html>"),
		"empty":        []byte(`{"keys":[]}`),
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
		j := &JWKS{URL: srv.URL}
		if _, err := j.Key("w"); err == nil {
			t.Errorf("%s: accepted", name)
		}
		srv.Close()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 500) }))
	defer srv.Close()
	if _, err := (&JWKS{URL: srv.URL}).Key("x"); err == nil {
		t.Error("a 500 was accepted")
	}
}
