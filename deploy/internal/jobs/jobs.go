// Package jobs holds deployment records. A caller can see only the jobs of its own namespace, and a namespace has at most one active
// job; both rules live here so no handler can forget them.
package jobs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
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
	Target   string // for a rollback: the job whose predecessor image is restored
}

var (
	ErrBusy = errors.New("namespace has an active deployment")
	ErrFull = errors.New("too many active deployments")
)

// Store is an in-memory job table. A restart loses history, not host state: the helper's records live on the data disk.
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
