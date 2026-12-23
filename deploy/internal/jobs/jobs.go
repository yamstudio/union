// Package jobs holds deployment records. A caller can see only the jobs of its own namespace, and a namespace has at most one active
// job; both rules live here so no handler can forget them.
package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"yamstudio.unicorn/deploy/internal/request"
)

// State is the externally visible progress of a job.
type State string

const (
	Queued     State = "queued"
	Loading    State = "loading"
	Migrating  State = "migrating"
	Starting   State = "starting"
	Healthy    State = "healthy"
	Failed     State = "failed"
	RolledBack State = "rolled-back"
)

func (s State) terminal() bool { return s == Healthy || s == Failed || s == RolledBack }

// Valid reports whether s is a known state (the helper's progress is checked against this).
func (s State) Valid() bool {
	switch s {
	case Queued, Loading, Migrating, Starting, Healthy, Failed, RolledBack:
		return true
	}
	return false
}

// Job is one deployment or rollback request.
type Job struct {
	ID       string
	NS       string // the caller's object id
	State    State
	Reason   string // short, generic
	Created  time.Time
	Request  request.Deployment
	Rollback bool
	Target   string // for a rollback: the job whose predecessor image is restored (empty: the namespace's previous version)
	Log      string // output of the migration and the start, for the owning namespace only (bounded; see AppendLog)
}

// Version names one deployed image by the sha256 of its archive, the value the caller built and sent.
type Version struct {
	SHA256 string `json:"sha256"`
}

// Status is what a namespace is running now. Running is false when the service is down. A version is absent when it is unknown (nothing
// deployed yet, no previous version, or a record written before the hash was kept).
type Status struct {
	// Contract is the deploy API's contract version, so a pinned client can tell the host is compatible. It changes only when a
	// client-visible request or answer changes incompatibly.
	Contract int      `json:"contract"`
	Current  *Version `json:"current,omitempty"`
	Previous *Version `json:"previous,omitempty"`
	Running  bool     `json:"running"`
}

const (
	// MaxLogBytes bounds the log kept per job; MaxLogChunk bounds one piece sent by the helper.
	MaxLogBytes = 16 << 10
	MaxLogChunk = 8 << 10
)

type logKey struct{}

// WithLog returns a context whose Log calls go to sink. The helper's steps log through the context so no signature has to carry it.
func WithLog(ctx context.Context, sink func(string)) context.Context {
	return context.WithValue(ctx, logKey{}, sink)
}

// Log sends one piece of job output (the tail of a migration's or an app's output) to the context's sink, if any. The text is reduced to
// printable ASCII and newlines and bounded, so what reaches a caller is plain text and never a control sequence.
func Log(ctx context.Context, text string) {
	if sink, ok := ctx.Value(logKey{}).(func(string)); ok {
		if t := Clean(text); t != "" {
			sink(t)
		}
	}
}

// Clean keeps the last MaxLogChunk bytes of text as printable ASCII, tabs and newlines (anything else becomes '?').
func Clean(text string) string {
	if len(text) > MaxLogChunk {
		text = text[len(text)-MaxLogChunk:]
	}
	var b strings.Builder
	for _, r := range text {
		switch {
		case r == '\n' || r == '\t' || (r >= 0x20 && r < 0x7f):
			b.WriteRune(r)
		case r == '\r':
		default:
			b.WriteByte('?')
		}
	}
	return strings.TrimSpace(b.String())
}

var (
	ErrBusy = errors.New("namespace has an active deployment")
	ErrFull = errors.New("too many active deployments")
)

// Store is an in-memory job table. A restart loses history, not host state: the helper's records live on the state volume.
type Store struct {
	mu        sync.Mutex
	jobs      map[string]*Job
	order     []string
	active    map[string]string // namespace -> job id
	maxActive int
	maxKept   int
	now       func() time.Time
}

// NewStore bounds concurrent active jobs and kept history.
func NewStore(maxActive, maxKept int) *Store {
	return &Store{jobs: map[string]*Job{}, active: map[string]string{}, maxActive: maxActive, maxKept: maxKept, now: time.Now}
}

func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Create queues a job unless the namespace is busy or the global cap is reached.
func (s *Store) Create(ns string, d request.Deployment, rollback bool, target string) (Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.active[ns]; busy {
		return Job{}, ErrBusy
	}
	if len(s.active) >= s.maxActive {
		return Job{}, ErrFull
	}
	j := &Job{ID: newID(), NS: ns, State: Queued, Created: s.now(), Request: d, Rollback: rollback, Target: target}
	s.jobs[j.ID] = j
	s.order = append(s.order, j.ID)
	s.active[ns] = j.ID
	// Drop the oldest finished jobs beyond the history bound; an active job is never dropped and never blocks the pruning behind it.
	for i := 0; len(s.order) > s.maxKept && i < len(s.order); {
		if oj := s.jobs[s.order[i]]; oj != nil && oj.State.terminal() {
			delete(s.jobs, s.order[i])
			s.order = append(s.order[:i], s.order[i+1:]...)
			continue
		}
		i++
	}
	return *j, nil
}

// Get returns a job only to its own namespace; another namespace's job is indistinguishable from a missing one.
func (s *Store) Get(ns, id string) (Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok || j.NS != ns {
		return Job{}, false
	}
	return *j, true
}

// Update moves a job forward. A terminal job cannot change, and the namespace is freed when a job ends.
func (s *Store) Update(id string, st State, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok || j.State.terminal() || !st.Valid() {
		return
	}
	j.State, j.Reason = st, reason
	if st.terminal() && s.active[j.NS] == id {
		delete(s.active, j.NS)
	}
}

// AppendLog adds output to a job, keeping only the last MaxLogBytes. A terminal job still accepts it: the output of the step that
// failed arrives just before the verdict, and the order is not guaranteed across the goroutines that report them.
func (s *Store) AppendLog(id, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok || text == "" {
		return
	}
	if j.Log != "" {
		j.Log += "\n"
	}
	j.Log += text
	if len(j.Log) > MaxLogBytes {
		j.Log = j.Log[len(j.Log)-MaxLogBytes:]
	}
}
