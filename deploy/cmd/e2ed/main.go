// Command e2ed is a TEST harness, not a product: it wires the real deploy API, the real helper and the real host implementation
// inside the converge container test, with stand-ins only for what the container cannot reach (Entra's key endpoint, the storage
// service). It signs test tokens itself, including a set of forgeries, and writes them to a file for the driving script.
// Never installed on a host.
package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"flag"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"union.invalid/deploy/internal/api"
	"union.invalid/deploy/internal/blob"
	"union.invalid/deploy/internal/descriptor"
	"union.invalid/deploy/internal/helper"
	"union.invalid/deploy/internal/host"
	"union.invalid/deploy/internal/jobs"
	"union.invalid/deploy/internal/ratelimit"
	"union.invalid/deploy/internal/state"
	"union.invalid/deploy/internal/token"
)

const (
	issuer   = "https://login.example.com/00000000-0000-0000-0000-000000000001/v2.0"
	audience = "api://union-example"
	audID    = "00000000-0000-0000-0000-0000000000aa"
	blobTok  = "stub-storage-token"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8480", "API listen address (loopback)")
	stub := flag.String("stub", "127.0.0.1:8481", "key and blob stub listen address (loopback)")
	blobDir := flag.String("blobdir", "", "directory the stub blob service serves")
	stateDir := flag.String("state", "/var/lib/union/state", "state directory")
	work := flag.String("work", "/var/lib/union/work", "download directory")
	tokens := flag.String("tokens", "", "directory to write the test tokens to, one file each")
	oidA := flag.String("oid-a", "", "namespace A object id")
	oidB := flag.String("oid-b", "", "namespace B object id")
	domain := flag.String("domain", "example.com", "label domain")
	subBase := flag.Uint("subid-base", 1_000_000, "first sub-id")
	subSize := flag.Uint("subid-size", 65536, "sub-ids per namespace")
	driver := flag.String("storage-driver", "", "container storage driver for the nested test (vfs)")
	probe := flag.Duration("probe-timeout", 60*time.Second, "health probe timeout")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	die := func(err error) {
		log.Error("fatal", "err", err.Error())
		os.Exit(1)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		die(err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)

	// Stand-ins: Entra's key set and the blob service share one loopback listener.
	mux := http.NewServeMux()
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	files := http.FileServer(http.Dir(*blobDir))
	mux.HandleFunc("/blobs/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+blobTok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.StripPrefix("/blobs", files).ServeHTTP(w, r)
	})
	ln, err := net.Listen("tcp", *stub)
	if err != nil {
		die(err)
	}
	go func() { _ = http.Serve(ln, mux) }()

	// The real pieces.
	v, err := token.New(token.Config{Issuer: issuer, Audiences: []string{audience, audID}, Keys: &token.JWKS{URL: "http://" + *stub + "/keys"}, Skew: 30 * time.Second})
	if err != nil {
		die(err)
	}
	st, err := state.Open(*stateDir)
	if err != nil {
		die(err)
	}
	if err := os.MkdirAll(*work, 0o700); err != nil {
		die(err)
	}
	cfg := host.Defaults(*domain, host.OSExec{})
	cfg.SubIDBase, cfg.SubIDSize, cfg.StorageDriver, cfg.ProbeTimeout = uint32(*subBase), uint32(*subSize), *driver, *probe
	sys, err := host.New(cfg)
	if err != nil {
		die(err)
	}
	h := &helper.Helper{
		Cfg: helper.Config{
			Blob:         &blob.Client{Base: "http://" + *stub + "/blobs", Token: func(context.Context) (string, error) { return blobTok, nil }, MaxBytes: 1 << 30, AllowHTTP: true},
			WorkDir:      *work,
			MaxMemoryMiB: 512,
			Scan:         descriptor.DefaultLimits,
		},
		Sys:   sys,
		State: st,
	}
	srv := &api.Server{
		Validator: v, Store: jobs.NewStore(8, 100), Helper: h, Log: log,
		BadAuth: &ratelimit.Limiter{Rate: 5, Burst: 50, MaxKeys: 16},
		PerNS:   &ratelimit.Limiter{Rate: 20, Burst: 100, MaxKeys: 64},
	}

	// Tokens: two good ones and the forgeries the script replays over HTTP.
	now := time.Now()
	claims := func(oid string) jwt.MapClaims {
		return jwt.MapClaims{"iss": issuer, "aud": audience, "oid": oid, "idtyp": "app", "roles": []string{"deploy"},
			"iat": now.Add(-time.Minute).Unix(), "nbf": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix()}
	}
	sign := func(m jwt.SigningMethod, k any, kid string, c jwt.MapClaims) string {
		t := jwt.NewWithClaims(m, c)
		if kid != "" {
			t.Header["kid"] = kid
		}
		s, err := t.SignedString(k)
		if err != nil {
			die(err)
		}
		return s
	}
	with := func(f func(jwt.MapClaims)) string {
		c := claims(*oidA)
		f(c)
		return sign(jwt.SigningMethodRS256, key, "k1", c)
	}
	none := func() string {
		hd := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT","kid":"k1"}`))
		b, _ := json.Marshal(claims(*oidA))
		return hd + "." + base64.RawURLEncoding.EncodeToString(b) + "."
	}
	out := map[string]string{
		"a":               sign(jwt.SigningMethodRS256, key, "k1", claims(*oidA)),
		"b":               sign(jwt.SigningMethodRS256, key, "k1", claims(*oidB)),
		"forged_audience": with(func(c jwt.MapClaims) { c["aud"] = "api://someone-else" }),
		"forged_issuer":   with(func(c jwt.MapClaims) { c["iss"] = "https://login.example.com/other/v2.0" }),
		"forged_role":     with(func(c jwt.MapClaims) { c["roles"] = []string{"reader"} }),
		"forged_expired":  with(func(c jwt.MapClaims) { c["exp"] = now.Add(-time.Hour).Unix() }),
		"forged_user":     with(func(c jwt.MapClaims) { c["scp"] = "access_as_user"; delete(c, "idtyp") }),
		"forged_none":     none(),
		"forged_hs256":    sign(jwt.SigningMethodHS256, key.N.Bytes(), "k1", claims(*oidA)),
		"forged_key":      sign(jwt.SigningMethodRS256, other, "k1", claims(*oidA)),
		"forged_kid":      sign(jwt.SigningMethodRS256, key, "nope", claims(*oidA)),
	}
	if *tokens != "" {
		if err := os.MkdirAll(*tokens, 0o700); err != nil {
			die(err)
		}
		for name, tok := range out {
			if err := os.WriteFile(filepath.Join(*tokens, name), []byte(tok), 0o600); err != nil {
				die(err)
			}
		}
		if err := os.WriteFile(filepath.Join(*tokens, "ready"), nil, 0o600); err != nil {
			die(err)
		}
	}
	log.Info("e2ed ready", "listen", *listen)
	die(http.ListenAndServe(*listen, srv.Handler()))
}
