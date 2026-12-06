package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"yamstudio.unicorn/deploy/internal/jobs"
	"yamstudio.unicorn/deploy/internal/ratelimit"
	"yamstudio.unicorn/deploy/internal/token"
)

const (
	issuer = "https://login.example.com/00000000-0000-0000-0000-000000000001/v2.0"
	aud    = "api://unicorn"
	oidA   = "12345678-1234-1234-1234-1234567890ab"
	oidB   = "abcdefab-1234-1234-1234-1234567890ab"
	sum    = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type keys map[string]*rsa.PublicKey

func (k keys) Key(kid string) (*rsa.PublicKey, error) {
	if p, ok := k[kid]; ok {
		return p, nil
	}
	return nil, errors.New("unknown kid")
}

type fakeHelper struct {
	mu      sync.Mutex
	runs    []jobs.Job
	release chan struct{} // closed to let jobs finish; nil means finish at once
	fail    bool
	silent  bool
	panics  bool
	logText string      // written to the job log by Run, when set
	status  jobs.Status // answered by Status
}

func (f *fakeHelper) Status(_ context.Context, ns string) (jobs.Status, error) {
	if ns != oidA {
		return jobs.Status{}, nil
	}
	return f.status, nil
}

func (f *fakeHelper) Run(ctx context.Context, j jobs.Job, progress func(jobs.State, string)) error {
	f.mu.Lock()
	f.runs = append(f.runs, j)
	f.mu.Unlock()
	if f.panics {
		panic("boom")
	}
	progress(jobs.Loading, "")
	if f.logText != "" {
		jobs.Log(ctx, f.logText)
	}
	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if f.fail {
		return errors.New("secret internal detail /var/lib/x")
	}
	if f.silent {
		return nil
	}
	progress(jobs.Healthy, "")
	return nil
}

func (f *fakeHelper) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.runs) }

type env struct {
	srv  *httptest.Server
	key  *rsa.PrivateKey
	h    *fakeHelper
	st   *jobs.Store
	logs *strings.Builder
}

func setup(t *testing.T, h *fakeHelper, mod func(*Server)) *env {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	v, err := token.New(token.Config{Issuer: issuer, Audiences: []string{aud}, Keys: keys{"k1": &k.PublicKey}, Skew: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	logs := &strings.Builder{}
	st := jobs.NewStore(2, 50)
	s := &Server{Validator: v, Store: st, Helper: h, Log: slog.New(slog.NewTextHandler(logs, nil)), JobTimeout: 5 * time.Second}
	if mod != nil {
		mod(s)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &env{srv: srv, key: k, h: h, st: st, logs: logs}
}

func (e *env) tok(t *testing.T, oid string, mod func(jwt.MapClaims)) string {
	t.Helper()
	now := time.Now()
	c := jwt.MapClaims{"iss": issuer, "aud": aud, "oid": oid, "idtyp": "app", "roles": []string{"deploy"},
		"iat": now.Add(-time.Minute).Unix(), "nbf": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix()}
	if mod != nil {
		mod(c)
	}
	tk := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tk.Header["kid"] = "k1"
	s, err := tk.SignedString(e.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *env) do(t *testing.T, method, path, bearer, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func body(oid string) string {
	return `{"blob":"` + oid + `/v1-` + sum + `.tar.gz","sha256":"` + sum + `"}`
}

func jobID(t *testing.T, resp string) string {
	t.Helper()
	i := strings.Index(resp, `"id":"`)
	if i < 0 {
		t.Fatalf("no id in %q", resp)
	}
	return resp[i+6 : i+6+32]
}

func waitState(t *testing.T, e *env, bearer, id, want string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		_, b := e.do(t, "GET", "/v1/deployments/"+id, bearer, "")
		if strings.Contains(b, `"state":"`+want+`"`) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("job never reached %s", want)
}

func TestDeployFlow(t *testing.T) {
	e := setup(t, &fakeHelper{}, nil)
	tk := e.tok(t, oidA, nil)
	code, b := e.do(t, "POST", "/v1/deployments", tk, body(oidA))
	if code != 202 {
		t.Fatalf("%d %s", code, b)
	}
	id := jobID(t, b)
	waitState(t, e, tk, id, "healthy")
	if e.h.count() != 1 || e.h.runs[0].NS != oidA {
		t.Fatalf("helper runs: %+v", e.h.runs)
	}
}

func TestRefusalsAreBareAndEqual(t *testing.T) {
	e := setup(t, &fakeHelper{}, nil)
	bad := map[string]string{
		"no token":   "",
		"garbage":    "abc.def.ghi",
		"wrong aud":  e.tok(t, oidA, func(c jwt.MapClaims) { c["aud"] = "api://other" }),
		"no role":    e.tok(t, oidA, func(c jwt.MapClaims) { c["roles"] = []string{"x"} }),
		"user token": e.tok(t, oidA, func(c jwt.MapClaims) { c["idtyp"] = "user" }),
		"expired":    e.tok(t, oidA, func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }),
		"bad oid":    e.tok(t, "../x", nil),
	}
	for name, tk := range bad {
		code, b := e.do(t, "POST", "/v1/deployments", tk, body(oidA))
		if code != 401 || b != "" {
			t.Errorf("%s: %d %q", name, code, b)
		}
	}
	if e.h.count() != 0 {
		t.Fatal("helper ran for an unauthorized call")
	}
	if strings.Contains(e.logs.String(), "eyJ") {
		t.Fatal("a token reached the log")
	}
}

func TestBadBodiesAre400AndNeverReachHelper(t *testing.T) {
	e := setup(t, &fakeHelper{}, nil)
	tk := e.tok(t, oidA, nil)
	for name, b := range map[string]string{
		"other namespace":  body(oidB),
		"unknown field":    `{"blob":"` + oidA + `/v1-` + sum + `.tar.gz","sha256":"` + sum + `","namespace":"x"}`,
		"not json":         "x",
		"env outside list": `{"blob":"` + oidA + `/v1-` + sum + `.tar.gz","sha256":"` + sum + `","env":{"PATH":"/x"}}`,
		"oversized":        `{"blob":"` + strings.Repeat("a", 20000) + `"}`,
	} {
		code, resp := e.do(t, "POST", "/v1/deployments", tk, b)
		if code != 400 || resp != "" {
			t.Errorf("%s: %d %q", name, code, resp)
		}
	}
	if e.h.count() != 0 {
		t.Fatal("helper ran for a bad request")
	}
}

func TestNamespaceIsolationOnRead(t *testing.T) {
	e := setup(t, &fakeHelper{}, nil)
	a, b := e.tok(t, oidA, nil), e.tok(t, oidB, nil)
	_, resp := e.do(t, "POST", "/v1/deployments", a, body(oidA))
	id := jobID(t, resp)
	if code, out := e.do(t, "GET", "/v1/deployments/"+id, b, ""); code != 404 || out != "" {
		t.Fatalf("another namespace read a job: %d %q", code, out)
	}
	if code, out := e.do(t, "GET", "/v1/deployments/"+id+"/log", b, ""); code != 404 || out != "" {
		t.Fatalf("another namespace read a job's log: %d %q", code, out)
	}
	if code, out := e.do(t, "GET", "/v1/status", b, ""); code != 200 || strings.Contains(out, sum) {
		t.Fatalf("another namespace saw a version: %d %q", code, out)
	}
	if code, _ := e.do(t, "GET", "/v1/deployments/../../etc", a, ""); code != 404 {
		t.Fatalf("path trick: %d", code)
	}
	if code, _ := e.do(t, "GET", "/v1/deployments/ZZ", a, ""); code != 404 {
		t.Fatalf("bad id: %d", code)
	}
}

func TestOneActiveJobPerNamespaceAndGlobalCap(t *testing.T) {
	h := &fakeHelper{release: make(chan struct{})}
	e := setup(t, h, nil)
	a := e.tok(t, oidA, nil)
	if code, _ := e.do(t, "POST", "/v1/deployments", a, body(oidA)); code != 202 {
		t.Fatalf("first: %d", code)
	}
	if code, _ := e.do(t, "POST", "/v1/deployments", a, body(oidA)); code != 409 {
		t.Fatalf("second in the same namespace: %d", code)
	}
	b := e.tok(t, oidB, nil)
	if code, _ := e.do(t, "POST", "/v1/deployments", b, body(oidB)); code != 202 {
		t.Fatalf("other namespace: %d", code)
	}
	oidC := "00000000-0000-0000-0000-00000000000c"
	if code, _ := e.do(t, "POST", "/v1/deployments", e.tok(t, oidC, nil), body(oidC)); code != 409 {
		t.Fatalf("global cap of 2: %d", code)
	}
	close(h.release)
}

func TestHelperFailureIsGenericAndFreesTheNamespace(t *testing.T) {
	for name, h := range map[string]*fakeHelper{"error": {fail: true}, "no verdict": {silent: true}, "panic": {panics: true}} {
		e := setup(t, h, nil)
		a := e.tok(t, oidA, nil)
		_, resp := e.do(t, "POST", "/v1/deployments", a, body(oidA))
		id := jobID(t, resp)
		waitState(t, e, a, id, "failed")
		_, out := e.do(t, "GET", "/v1/deployments/"+id, a, "")
		if strings.Contains(out, "secret") || strings.Contains(out, "/var") {
			t.Errorf("%s: internal detail leaked: %s", name, out)
		}
		if code, _ := e.do(t, "POST", "/v1/deployments", a, body(oidA)); code != 202 {
			t.Errorf("%s: namespace stayed locked: %d", name, code)
		}
	}
}

func TestRollbackCreatesARollbackJob(t *testing.T) {
	e := setup(t, &fakeHelper{}, nil)
	a := e.tok(t, oidA, nil)
	_, resp := e.do(t, "POST", "/v1/deployments", a, body(oidA))
	id := jobID(t, resp)
	waitState(t, e, a, id, "healthy")
	code, r2 := e.do(t, "POST", "/v1/rollback", a, "")
	if code != 202 {
		t.Fatalf("%d %s", code, r2)
	}
	waitState(t, e, a, jobID(t, r2), "healthy")
	last := e.h.runs[len(e.h.runs)-1]
	if !last.Rollback || last.Target != "" || last.NS != oidA {
		t.Fatalf("%+v", last)
	}
	// The old per-job route is gone: no id can name a target.
	if code, _ := e.do(t, "POST", "/v1/deployments/"+id+"/rollback", a, ""); code != 404 {
		t.Fatalf("per-job rollback still routed: %d", code)
	}
	if code, _ := e.do(t, "POST", "/v1/rollback", "", ""); code != 401 {
		t.Fatalf("anonymous rollback: %d", code)
	}
}

func TestStatusReportsTheRunningVersions(t *testing.T) {
	h := &fakeHelper{status: jobs.Status{Current: &jobs.Version{SHA256: sum}, Running: true}}
	e := setup(t, h, nil)
	code, out := e.do(t, "GET", "/v1/status", e.tok(t, oidA, nil), "")
	if code != 200 || out != `{"contract":1,"current":{"sha256":"`+sum+`"},"running":true}`+"\n" {
		t.Fatalf("%d %q", code, out)
	}
	if code, _ := e.do(t, "GET", "/v1/status", "", ""); code != 401 {
		t.Fatalf("anonymous status: %d", code)
	}
	if code, _ := e.do(t, "POST", "/v1/status", e.tok(t, oidA, nil), ""); code != 404 {
		t.Fatalf("wrong method: %d", code)
	}
}

func TestJobLogIsPlainTextForTheOwnerOnly(t *testing.T) {
	e := setup(t, &fakeHelper{logText: "migration failed: no such table\x1b[31m\x00"}, nil)
	a := e.tok(t, oidA, nil)
	_, resp := e.do(t, "POST", "/v1/deployments", a, body(oidA))
	id := jobID(t, resp)
	waitState(t, e, a, id, "healthy")
	code, out := e.do(t, "GET", "/v1/deployments/"+id+"/log", a, "")
	if code != 200 || out != "migration failed: no such table?[31m?" {
		t.Fatalf("%d %q", code, out)
	}
	if code, _ := e.do(t, "GET", "/v1/deployments/"+id+"/log", "", ""); code != 401 {
		t.Fatalf("anonymous log: %d", code)
	}
	if code, _ := e.do(t, "GET", "/v1/deployments/"+strings.Repeat("0", 32)+"/log", a, ""); code != 404 {
		t.Fatalf("unknown job: %d", code)
	}
}

func TestRateLimits(t *testing.T) {
	e := setup(t, &fakeHelper{}, func(s *Server) {
		s.PerNS = &ratelimit.Limiter{Rate: 0.0001, Burst: 3, MaxKeys: 100}
		s.BadAuth = &ratelimit.Limiter{Rate: 0.0001, Burst: 3, MaxKeys: 10}
	})
	a := e.tok(t, oidA, nil)
	got429 := false
	for i := 0; i < 6; i++ {
		if code, _ := e.do(t, "GET", "/v1/deployments/"+strings.Repeat("a", 32), a, ""); code == 429 {
			got429 = true
		}
	}
	if !got429 {
		t.Error("per-namespace limit never applied")
	}
	if code, _ := e.do(t, "GET", "/v1/deployments/"+strings.Repeat("a", 32), e.tok(t, oidB, nil), ""); code == 429 {
		t.Error("one namespace's limit hit another")
	}
	got429 = false
	for i := 0; i < 8; i++ {
		if code, _ := e.do(t, "POST", "/v1/deployments", "bad.token.here", body(oidA)); code == 429 {
			got429 = true
		}
	}
	if !got429 {
		t.Error("failed-auth limit never applied")
	}
}

func TestHealthzAndUnknownRoutes(t *testing.T) {
	healthy := true
	e := setup(t, &fakeHelper{}, func(s *Server) { s.Health = func() bool { return healthy } })
	if code, b := e.do(t, "GET", "/healthz", "", ""); code != 200 || b != "" {
		t.Fatalf("%d %q", code, b)
	}
	healthy = false
	if code, b := e.do(t, "GET", "/healthz", "", ""); code != 503 || b != "" {
		t.Fatalf("%d %q", code, b)
	}
	for _, c := range []struct{ m, p string }{{"GET", "/"}, {"DELETE", "/v1/deployments"}, {"GET", "/v1/deployments"}, {"PUT", "/healthz"}, {"GET", "/v1/other"}} {
		if code, b := e.do(t, c.m, c.p, e.tok(t, oidA, nil), ""); code != 404 || b != "" {
			t.Errorf("%s %s: %d %q", c.m, c.p, code, b)
		}
	}
}
