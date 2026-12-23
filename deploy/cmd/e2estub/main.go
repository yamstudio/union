// Command e2estub is a TEST stand-in for the two things the converge container cannot reach: Entra (its signing keys and its token
// endpoint) and the storage service. It serves them on loopback over HTTPS, with a throwaway certificate the test hands to the real
// services through SSL_CERT_FILE, signs test tokens including a set of forgeries, and writes them to files for the driving script. The
// real deploy binaries run unchanged against it. Never installed.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"flag"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const blobTok = "stub-storage-token"

func main() {
	tlsAddr := flag.String("tls", "127.0.0.1:8481", "https listen address")
	clientCert := flag.String("client-cert", "/etc/union/identity.crt", "certificate the host signs its assertions with")
	blobDir := flag.String("blobdir", "", "directory served as the images container")
	out := flag.String("out", "", "directory for the certificate and the tokens")
	tenant := flag.String("tenant", "", "tenant id")
	audURI := flag.String("aud-uri", "", "audience, application id URI form")
	oidA := flag.String("oid-a", "", "namespace A object id")
	oidB := flag.String("oid-b", "", "namespace B object id")
	flag.Parse()
	if *out == "" || *blobDir == "" || *tenant == "" {
		log.Fatal("flags")
	}
	issuer := "https://" + *tlsAddr + "/" + *tenant + "/v2.0"

	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	mux := http.NewServeMux()
	mux.HandleFunc("/"+*tenant+"/discovery/v2.0/keys", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	files := http.FileServer(http.Dir(*blobDir))
	mux.HandleFunc("/images/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+blobTok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.StripPrefix("/images", files).ServeHTTP(w, r)
	})

	// The backups container: create-only PUT (an existing name is a 409, as with If-None-Match), GET with the recorded sha256 header.
	bdir := filepath.Join(*out, "backups")
	mux.HandleFunc("/backups/", func(w http.ResponseWriter, r *http.Request) {
		rel := filepath.Clean("/" + strings.TrimPrefix(r.URL.Path, "/backups/"))
		p := filepath.Join(bdir, rel)
		if r.Header.Get("Authorization") != "Bearer "+blobTok || rel == "/" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.Method {
		case http.MethodPut:
			if _, err := os.Stat(p); err == nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			b, _ := io.ReadAll(r.Body)
			if os.MkdirAll(filepath.Dir(p), 0o755) != nil || os.WriteFile(p, b, 0o644) != nil || os.WriteFile(p+".sha256", []byte(r.Header.Get("x-ms-meta-sha256")), 0o644) != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			b, err := os.ReadFile(p)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			sum, _ := os.ReadFile(p + ".sha256")
			w.Header().Set("x-ms-meta-sha256", string(sum))
			_, _ = w.Write(b)
		}
	})

	// A throwaway self-signed certificate for 127.0.0.1.
	ck, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "e2e stub"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &ck.PublicKey, ck)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	kb, _ := x509.MarshalECPrivateKey(ck)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	must(os.MkdirAll(*out, 0o755))
	must(os.WriteFile(filepath.Join(*out, "stub.pem"), certPEM, 0o644))
	pair, err := tlsPair(certPEM, keyPEM)
	must(err)

	// The certificate flow: accept only an assertion signed by the certificate the host published.
	mux.HandleFunc("POST /"+*tenant+"/oauth2/v2.0/token", func(w http.ResponseWriter, r *http.Request) {
		raw, err := os.ReadFile(*clientCert)
		if err == nil {
			var pub *rsa.PublicKey
			if pub, err = jwt.ParseRSAPublicKeyFromPEM(raw); err == nil {
				id := r.PostFormValue("client_id")
				_, err = jwt.Parse(r.PostFormValue("client_assertion"), func(*jwt.Token) (any, error) { return pub, nil },
					jwt.WithValidMethods([]string{"PS256"}), jwt.WithAudience("https://"+r.Host+r.URL.Path), jwt.WithIssuer(id), jwt.WithSubject(id), jwt.WithExpirationRequired())
			}
		}
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"` + blobTok + `","expires_in":3599}`))
	})

	// Tokens.
	now := time.Now()
	claims := func(oid string) jwt.MapClaims {
		return jwt.MapClaims{"iss": issuer, "aud": *audURI, "oid": oid, "idtyp": "app", "roles": []string{"deploy"},
			"iat": now.Add(-time.Minute).Unix(), "nbf": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix()}
	}
	sign := func(m jwt.SigningMethod, k any, kid string, c jwt.MapClaims) string {
		t := jwt.NewWithClaims(m, c)
		if kid != "" {
			t.Header["kid"] = kid
		}
		s, err := t.SignedString(k)
		must(err)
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
	toks := map[string]string{
		"a":               sign(jwt.SigningMethodRS256, key, "k1", claims(*oidA)),
		"b":               sign(jwt.SigningMethodRS256, key, "k1", claims(*oidB)),
		"forged_audience": with(func(c jwt.MapClaims) { c["aud"] = "api://someone-else" }),
		"forged_issuer":   with(func(c jwt.MapClaims) { c["iss"] = "https://login.example.com/other/v2.0" }),
		"forged_role":     with(func(c jwt.MapClaims) { c["roles"] = []string{"reader"} }),
		"forged_expired":  with(func(c jwt.MapClaims) { c["exp"] = now.Add(-time.Hour).Unix() }),
		// idtyp is an optional claim: a token without it is still valid for an identity that holds the role.
		"no_idtyp":     with(func(c jwt.MapClaims) { delete(c, "idtyp") }),
		"forged_user":  with(func(c jwt.MapClaims) { c["scp"] = "access_as_user"; delete(c, "idtyp") }),
		"forged_none":  none(),
		"forged_hs256": sign(jwt.SigningMethodHS256, key.N.Bytes(), "k1", claims(*oidA)),
		"forged_key":   sign(jwt.SigningMethodRS256, other, "k1", claims(*oidA)),
		"forged_kid":   sign(jwt.SigningMethodRS256, key, "nope", claims(*oidA)),
	}
	td := filepath.Join(*out, "tok")
	must(os.MkdirAll(td, 0o700))
	for n, t := range toks {
		must(os.WriteFile(filepath.Join(td, n), []byte(t), 0o600))
	}
	must(os.WriteFile(filepath.Join(td, "ready"), nil, 0o600))
	srv := &http.Server{Addr: *tlsAddr, Handler: mux, TLSConfig: pair}
	log.Fatal(srv.ListenAndServeTLS("", ""))
}

func must(err error) {
	if err != nil {
		log.Fatal(strings.TrimSpace(err.Error()))
	}
}
