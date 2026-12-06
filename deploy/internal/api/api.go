// Package api is the deploy service's HTTP surface. Everything is denied by default and every refusal is an empty body with a bare
// status, so a caller learns nothing about why.
package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"
	"yamstudio.unicorn/deploy/internal/audit"

	"yamstudio.unicorn/deploy/internal/jobs"
	"yamstudio.unicorn/deploy/internal/ratelimit"
	"yamstudio.unicorn/deploy/internal/request"
	"yamstudio.unicorn/deploy/internal/token"
)

// Helper does the privileged work for a job and reports progress. It is the only way the API causes any effect on the host.
type Helper interface {
	Run(ctx context.Context, j jobs.Job, progress func(jobs.State, string)) error
	// Status reports what the namespace is running now.
	Status(ctx context.Context, ns string) (jobs.Status, error)
}

// Healthy reports whether the host as a whole is healthy (served as 200 or 503 on /healthz).
type Healthy func() bool

// Server wires the pieces together.
type Server struct {
	Validator *token.Validator
	Store     *jobs.Store
	Helper    Helper
	Health    Healthy
	Log       *slog.Logger

	// BadAuth limits unauthenticated failures globally; PerNS limits requests per authenticated namespace.
	BadAuth *ratelimit.Limiter
	PerNS   *ratelimit.Limiter

	JobTimeout time.Duration
	BaseCtx    context.Context
}

// ContractVersion is reported by GET /v1/status (see docs/APP-CONTRACT.md).
const ContractVersion = 1

var idRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Handler returns the routed handler. Unknown paths and methods are a bare 404.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("POST /v1/deployments", s.create)
	mux.HandleFunc("GET /v1/deployments/{id}", s.get)
	mux.HandleFunc("GET /v1/deployments/{id}/log", s.log)
	mux.HandleFunc("GET /v1/status", s.status)
	mux.HandleFunc("POST /v1/rollback", s.rollback)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { status(w, http.StatusNotFound) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// The mux would answer an unclean path with a redirect and a body; a bare 404 reveals less.
		if r.URL.Path != path.Clean(r.URL.Path) {
			status(w, http.StatusNotFound)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func status(w http.ResponseWriter, code int) { w.WriteHeader(code) }

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if s.Health != nil && !s.Health() {
		status(w, http.StatusServiceUnavailable)
		return
	}
	status(w, http.StatusOK)
}

// auth returns the caller's namespace or writes a bare 401 (or 429 when too many failures are arriving).
func (s *Server) auth(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		raw = ""
	}
	if s.BadAuth != nil && raw == "" && !s.BadAuth.Allow("anon") {
		status(w, http.StatusTooManyRequests)
		return "", false
	}
	c, err := s.Validator.Validate(raw)
	if err != nil {
		if s.BadAuth != nil && !s.BadAuth.Allow("fail") {
			status(w, http.StatusTooManyRequests)
			return "", false
		}
		reason := "unknown"
		if te, ok := err.(*token.Error); ok {
			reason = te.Reason
		}
		audit.Log(s.Log, audit.Entry{Event: audit.AuthRefused, Outcome: audit.Refused, Detail: reason}) // operator-only; never in the response, never the token
		status(w, http.StatusUnauthorized)
		return "", false
	}
	if s.PerNS != nil && !s.PerNS.Allow(c.OID) {
		audit.Log(s.Log, audit.Entry{Event: audit.RateLimited, NS: c.OID, Outcome: audit.Refused})
		status(w, http.StatusTooManyRequests)
		return "", false
	}
	return c.OID, true
}

type jobView struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

func writeJob(w http.ResponseWriter, code int, j jobs.Job) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(jobView{ID: j.ID, State: string(j.State), Reason: j.Reason})
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.auth(w, r)
	if !ok {
		return
	}
	d, err := request.ParseDeployment(http.MaxBytesReader(w, r.Body, request.MaxBodyBytes), ns)
	if err != nil {
		audit.Log(s.Log, audit.Entry{Event: audit.BadRequest, NS: ns, Outcome: audit.Refused, Detail: err.Error()})
		status(w, http.StatusBadRequest)
		return
	}
	j, err := s.Store.Create(ns, d, false, "")
	if err != nil {
		status(w, http.StatusConflict)
		return
	}
	audit.Log(s.Log, audit.Entry{Event: audit.Accepted, NS: ns, Job: j.ID, SHA256: d.SHA256, Outcome: audit.OK})
	s.start(j)
	writeJob(w, http.StatusAccepted, j)
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.auth(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !idRE.MatchString(id) {
		status(w, http.StatusNotFound)
		return
	}
	j, found := s.Store.Get(ns, id)
	if !found {
		status(w, http.StatusNotFound)
		return
	}
	writeJob(w, http.StatusOK, j)
}

// log returns the output of the job's migration and start (the tail, plain text) to the job's own namespace. Nothing else reaches it:
// the platform's own errors stay in the operator log.
func (s *Server) log(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.auth(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !idRE.MatchString(id) {
		status(w, http.StatusNotFound)
		return
	}
	j, found := s.Store.Get(ns, id)
	if !found {
		status(w, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(j.Log))
}

// status says which versions the caller's namespace runs, by the sha256 of the archive each was deployed from, so a pipeline can prove
// that what runs is what it built, and can decide on a rollback without a job id.
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.auth(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	st, err := s.Helper.Status(ctx, ns)
	if err != nil {
		status(w, http.StatusServiceUnavailable)
		return
	}
	st.Contract = ContractVersion
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(st)
}

// rollback swaps the namespace's current and previous versions. It takes no id: the target is always the previous version, which is
// what the namespace's own record says, so it works after a service restart and cannot name anything else.
func (s *Server) rollback(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.auth(w, r)
	if !ok {
		return
	}
	j, err := s.Store.Create(ns, request.Deployment{}, true, "")
	if err != nil {
		status(w, http.StatusConflict)
		return
	}
	audit.Log(s.Log, audit.Entry{Event: audit.Rollback, NS: ns, Job: j.ID, Outcome: audit.OK})
	s.start(j)
	writeJob(w, http.StatusAccepted, j)
}

// start runs the job in the background with a hard timeout; a helper error or panic ends the job as failed.
func (s *Server) start(j jobs.Job) {
	base := s.BaseCtx
	if base == nil {
		base = context.Background()
	}
	timeout := s.JobTimeout
	if timeout == 0 {
		timeout = 15 * time.Minute
	}
	go func() {
		ctx, cancel := context.WithTimeout(base, timeout)
		defer cancel()
		ctx = jobs.WithLog(ctx, func(t string) { s.Store.AppendLog(j.ID, t) })
		defer func() {
			if rec := recover(); rec != nil {
				audit.Log(s.Log, audit.Entry{Event: audit.Panic, NS: j.NS, Job: j.ID, Outcome: audit.Failed})
				s.Store.Update(j.ID, jobs.Failed, "internal error")
			}
		}()
		err := s.Helper.Run(ctx, j, func(st jobs.State, reason string) { s.Store.Update(j.ID, st, reason) })
		if err != nil {
			audit.Log(s.Log, audit.Entry{Event: audit.Job, NS: j.NS, Job: j.ID, SHA256: j.Request.SHA256, Outcome: audit.Failed, Detail: err.Error()})
			s.Store.Update(j.ID, jobs.Failed, "deployment failed")
			return
		}
		if cur, ok := s.Store.Get(j.NS, j.ID); ok && cur.State != jobs.Healthy && cur.State != jobs.Failed && cur.State != jobs.RolledBack {
			// A helper that returns without a verdict must not leave the namespace locked.
			s.Store.Update(j.ID, jobs.Failed, "no result")
			return
		}
		audit.Log(s.Log, audit.Entry{Event: audit.Job, NS: j.NS, Job: j.ID, SHA256: j.Request.SHA256, Outcome: audit.OK})
	}()
}
