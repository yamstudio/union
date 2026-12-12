// Package helper is the privileged half of the deploy service: it turns a validated job into host changes through a narrow System
// interface. Nothing a caller sends reaches a shell; the label, user and paths come from the validated image descriptor.
package helper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"yamstudio.unicorn/deploy/internal/audit"

	"yamstudio.unicorn/deploy/internal/blob"
	"yamstudio.unicorn/deploy/internal/descriptor"
	"yamstudio.unicorn/deploy/internal/jobs"
	"yamstudio.unicorn/deploy/internal/request"
	"yamstudio.unicorn/deploy/internal/signer"
	"yamstudio.unicorn/deploy/internal/state"
)

// System is every host change the helper can make. The real implementation runs fixed argument lists as the namespace user (or the
// postgres user); tests use a fake that records calls.
type System interface {
	EnsureUser(ctx context.Context, label string) error
	EnsureDatabase(ctx context.Context, label string) error
	Dump(ctx context.Context, label string) error
	Load(ctx context.Context, label, archive string) (image string, err error)
	Migrate(ctx context.Context, label, image string, d descriptor.Descriptor, env map[string]string) error
	Start(ctx context.Context, label, image string, d descriptor.Descriptor, env map[string]string) error
	Probe(ctx context.Context, label string, d descriptor.Descriptor) error
	Stop(ctx context.Context, label string) error
	WriteEdge(ctx context.Context, label string, d descriptor.Descriptor) error
	// Usage measures the bytes a namespace holds: its image store and its data directory. Prune removes every image in the namespace's
	// store that is not in keep (the images a rollback or a restart needs); an image in use is never forced out.
	Usage(ctx context.Context, label string) (store, data int64, err error)
	Prune(ctx context.Context, label string, keep []string) error
	// HasImage reports whether the namespace user's store holds the image id; Active whether its service is running. Both answer false
	// on any doubt: the reconcile pass then repeats an idempotent step.
	HasImage(ctx context.Context, label, image string) bool
	Active(ctx context.Context, label string) bool
	// Logs returns the tail of the namespace service's own output (its journal), for the owner of the job that failed to start it.
	Logs(ctx context.Context, label string) string
	// ScratchReady fails when the host cannot give an app limited scratch space.
	ScratchReady(ctx context.Context) error
	// AzureReady fails when the host has no signer, so cannot give an app a token file. SetAzureApps replaces the list of apps the
	// signer writes tokens for.
	AzureReady(ctx context.Context) error
	SetAzureApps(ctx context.Context, apps []signer.App) error
}

// Config holds platform limits.
type Config struct {
	Blob    *blob.Client
	WorkDir string // downloads land here and are removed after the job
	Caps    descriptor.Caps
	Scan    descriptor.Limits
	// Caps (zero means unchecked, for tests only; the binary always sets them). A deployment that would exceed one is refused with the
	// previous version left running.
	MaxNamespaces int // bound labels
	StoreCapMiB   int // one namespace's image store, counting the incoming archive
	DataCapMiB    int // one namespace's data directory, checked at deploy time
	// ScratchTotalGiB bounds the scratch space of all namespaces together, so that filling every one of them leaves room for the
	// databases.
	ScratchTotalGiB int
}

// ErrLimit is returned when a platform cap refuses a deployment.
var ErrLimit = errors.New("platform limit reached")

// Helper implements api.Helper.
type Helper struct {
	Cfg   Config
	Sys   System
	State *state.Table
	Log   *slog.Logger // audit trail; nil is silent (tests)

	mu     sync.Mutex
	locks  map[string]*sync.Mutex
	bindMu sync.Mutex // the namespace cap and the claim of a new label happen together
	diskMu sync.Mutex // the scratch total is checked and the record claiming a share saved without another claim in between

	azMu      sync.Mutex        // the signer's list is rebuilt and written by one caller at a time
	azPending map[string]string // namespace to label, for versions about to start
}

// steps returns the recorder for one job: every step writes one audit line with the namespace, job, step name and archive hash.
func (h *Helper) steps(j jobs.Job) func(step string, err error) error {
	return func(step string, err error) error {
		e := audit.Entry{Event: audit.Step, NS: j.NS, Job: j.ID, Step: step, SHA256: j.Request.SHA256, Outcome: audit.OK}
		if err != nil {
			e.Outcome, e.Detail = audit.Failed, err.Error()
		}
		audit.Log(h.Log, e)
		return err
	}
}

func (h *Helper) lock(ns string) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.locks == nil {
		h.locks = map[string]*sync.Mutex{}
	}
	if h.locks[ns] == nil {
		h.locks[ns] = &sync.Mutex{}
	}
	return h.locks[ns]
}

// Status reports the versions a namespace runs, from its record, and whether the service is up. A namespace with no record reports
// nothing running.
func (h *Helper) Status(ctx context.Context, ns string) (jobs.Status, error) {
	rec, ok, err := h.State.Load(ns)
	if err != nil {
		return jobs.Status{}, err
	}
	var st jobs.Status
	if !ok || rec.Current == "" {
		return st, nil
	}
	if rec.CurSHA != "" {
		st.Current = &jobs.Version{SHA256: rec.CurSHA}
	}
	if rec.Previous != "" && rec.PrevSHA != "" {
		st.Previous = &jobs.Version{SHA256: rec.PrevSHA}
	}
	st.Running = h.Sys.Active(ctx, rec.Label)
	return st, nil
}

// Run executes one job. A non-nil error ends the job as failed; progress(RolledBack) means the previous version is running again.
func (h *Helper) Run(ctx context.Context, j jobs.Job, progress func(jobs.State, string)) error {
	l := h.lock(j.NS)
	l.Lock() // the API allows one job per namespace, but the helper does not rely on it
	defer l.Unlock()
	if j.Rollback {
		return h.rollback(ctx, j, progress)
	}
	return h.deploy(ctx, j, progress)
}

func (h *Helper) deploy(ctx context.Context, j jobs.Job, progress func(jobs.State, string)) error {
	step := h.steps(j)
	if err := step("validate", request.Validate(j.Request, j.NS)); err != nil {
		return err
	}
	progress(jobs.Loading, "")
	path, err := h.Cfg.Blob.Download(ctx, j.Request.Blob, j.Request.SHA256, h.Cfg.WorkDir)
	if step("download", err) != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer os.Remove(path)
	d, err := h.describe(path)
	if step("scan", err) != nil {
		return err
	}
	if d.Azure {
		// Refused before the label is claimed or anything is changed: an app that needs its token file cannot start without a signer.
		if err := step("azure", h.Sys.AzureReady(ctx)); err != nil {
			return fmt.Errorf("azure: %w", err)
		}
	}
	// The label is claimed only after the archive proved to be a valid image of this shape, and before any user exists.
	if err := step("bind", h.bind(j.NS, d.Label)); err != nil {
		return err
	}
	if err := step("user", h.Sys.EnsureUser(ctx, d.Label)); err != nil {
		return fmt.Errorf("user: %w", err)
	}
	if d.Database == "postgres" {
		if err := step("database", h.Sys.EnsureDatabase(ctx, d.Label)); err != nil {
			return fmt.Errorf("database: %w", err)
		}
	}
	rec, _, err := h.State.Load(j.NS)
	if err != nil {
		return err
	}
	if d.ScratchGiB > 0 {
		h.diskMu.Lock()
		defer h.diskMu.Unlock()
	}
	err = h.makeRoom(ctx, d.Label, rec, path)
	if err == nil && d.ScratchGiB > 0 {
		err = h.roomForScratch(ctx, j.NS, d.ScratchGiB)
	}
	if err := step("limits", err); err != nil {
		return err
	}
	image, err := h.Sys.Load(ctx, d.Label, path)
	if step("load", err) != nil {
		return fmt.Errorf("load: %w", err)
	}
	if d.Database == "postgres" {
		progress(jobs.Migrating, "")
		if err := step("dump", h.Sys.Dump(ctx, d.Label)); err != nil {
			return fmt.Errorf("dump: %w", err)
		}
		if d.Migrate != "" {
			if err := step("migrate", h.Sys.Migrate(ctx, d.Label, image, d, j.Request.Env)); err != nil {
				return fmt.Errorf("migrate: %w", err) // nothing started yet: the previous version is still running
			}
		}
	}
	progress(jobs.Starting, "")
	// A version that asks is listed before it starts, so its first request for a token finds one. An app that never asked, and is not
	// asking now, is not touched by any of this.
	if d.Azure {
		if err := step("azure", h.azureExpect(ctx, j.NS, d.Label)); err != nil {
			return fmt.Errorf("azure: %w", err)
		}
	}
	if d.Azure || rec.Desc.Azure {
		defer func() { _ = h.azureSettle(context.WithoutCancel(ctx), j.NS) }() // whatever happens, the list ends up as the records say
	}
	if err := step("switch", h.switchTo(ctx, d, image, j.Request.Env)); err != nil {
		jobs.Log(ctx, h.Sys.Logs(ctx, d.Label)) // before a restore restarts the unit, so the caller sees why the new image failed
		if d.Azure {
			_ = step("azure", h.azureSettle(ctx, j.NS)) // a version that failed is not listed; the one on record, if any, still is
		}
		if rec.Current != "" {
			rerr := h.switchTo(ctx, rec.Desc, rec.Current, rec.Env)
			if step("restore", rerr) == nil {
				progress(jobs.RolledBack, "previous version restored")
				return nil
			}
			return err
		}
		_ = step("stop", h.Sys.Stop(ctx, d.Label)) // a first deployment that never became healthy must not keep running
		return err
	}
	rec.Label, rec.Previous, rec.PrevEnv, rec.PrevDesc = d.Label, rec.Current, rec.Env, rec.Desc
	rec.PrevBlob, rec.PrevSHA, rec.CurBlob, rec.CurSHA = rec.CurBlob, rec.CurSHA, j.Request.Blob, j.Request.SHA256
	rec.Current, rec.Env, rec.Desc = image, j.Request.Env, d
	if err := step("record", h.State.Save(j.NS, rec)); err != nil {
		return fmt.Errorf("record: %w", err)
	}
	// What is no longer current or previous is dead weight; a failure here only leaves it for the next deployment.
	_ = step("prune", h.Sys.Prune(ctx, d.Label, keepList(rec)))
	progress(jobs.Healthy, "")
	return nil
}

func keepList(r state.Record) []string {
	keep := []string{r.Current}
	if r.Previous != "" {
		keep = append(keep, r.Previous)
	}
	return keep
}

// bind claims the label, refusing a new namespace once the platform holds its maximum.
func (h *Helper) bind(ns, label string) error {
	h.bindMu.Lock()
	defer h.bindMu.Unlock()
	if h.Cfg.MaxNamespaces > 0 {
		if _, known, err := h.State.LabelOf(ns); err != nil {
			return err
		} else if !known {
			labels, err := h.State.Labels()
			if err != nil {
				return err
			}
			if len(labels) >= h.Cfg.MaxNamespaces {
				return fmt.Errorf("bind label: %w: namespaces", ErrLimit)
			}
		}
	}
	if err := h.State.Bind(ns, label); err != nil {
		return fmt.Errorf("bind label: %w", err)
	}
	return nil
}

// makeRoom prunes the namespace's store down to the images it needs, then refuses the deployment if the store plus the incoming archive
// or the data directory is over its cap. Only this namespace is ever affected.
func (h *Helper) makeRoom(ctx context.Context, label string, rec state.Record, archive string) error {
	if h.Cfg.StoreCapMiB == 0 && h.Cfg.DataCapMiB == 0 {
		return nil
	}
	if rec.Current != "" {
		_ = h.Sys.Prune(ctx, label, keepList(rec))
	}
	store, data, err := h.Sys.Usage(ctx, label)
	if err != nil {
		return fmt.Errorf("usage: %w", err)
	}
	var incoming int64
	if fi, err := os.Stat(archive); err == nil {
		incoming = fi.Size()
	}
	if c := int64(h.Cfg.StoreCapMiB) << 20; c > 0 && store+incoming > c {
		return fmt.Errorf("%w: image store", ErrLimit)
	}
	if c := int64(h.Cfg.DataCapMiB) << 20; c > 0 && data > c {
		return fmt.Errorf("%w: data directory", ErrLimit)
	}
	return nil
}

// roomForScratch refuses scratch space the host cannot limit, or that would take the total past its bound. Another namespace counts
// with the larger of what its current and its previous version ask for, since a rollback may bring either.
func (h *Helper) roomForScratch(ctx context.Context, ns string, gib int) error {
	if err := h.Sys.ScratchReady(ctx); err != nil {
		return fmt.Errorf("scratch: %w", err)
	}
	labels, err := h.State.Labels()
	if err != nil {
		return err
	}
	total := gib
	for _, other := range labels {
		if other == ns {
			continue
		}
		rec, ok, err := h.State.Load(other)
		if err != nil {
			return err
		}
		if ok {
			total += max(rec.Desc.ScratchGiB, rec.PrevDesc.ScratchGiB)
		}
	}
	if h.Cfg.ScratchTotalGiB > 0 && total > h.Cfg.ScratchTotalGiB {
		return fmt.Errorf("%w: scratch space", ErrLimit)
	}
	return nil
}

// switchTo starts the image, waits for health, and only then points the edge at it.
func (h *Helper) switchTo(ctx context.Context, d descriptor.Descriptor, image string, env map[string]string) error {
	if err := h.Sys.Start(ctx, d.Label, image, d, env); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	if err := h.Sys.Probe(ctx, d.Label, d); err != nil {
		return fmt.Errorf("health: %w", err)
	}
	if err := h.Sys.WriteEdge(ctx, d.Label, d); err != nil {
		return fmt.Errorf("edge: %w", err)
	}
	return nil
}

func (h *Helper) rollback(ctx context.Context, j jobs.Job, progress func(jobs.State, string)) error {
	rec, ok, err := h.State.Load(j.NS)
	if err != nil || !ok || rec.Previous == "" {
		return errors.New("nothing to roll back to")
	}
	step := h.steps(jobs.Job{ID: j.ID, NS: j.NS, Request: request.Deployment{SHA256: rec.PrevSHA}})
	progress(jobs.Starting, "")
	if rec.PrevDesc.Azure {
		if err := step("azure", h.azureExpect(ctx, j.NS, rec.Label)); err != nil {
			return fmt.Errorf("azure: %w", err)
		}
	}
	if rec.PrevDesc.Azure || rec.Desc.Azure {
		defer func() { _ = h.azureSettle(context.WithoutCancel(ctx), j.NS) }()
	}
	if err := step("switch", h.switchTo(ctx, rec.PrevDesc, rec.Previous, rec.PrevEnv)); err != nil {
		jobs.Log(ctx, h.Sys.Logs(ctx, rec.Label))
		if rec.PrevDesc.Azure {
			_ = step("azure", h.azureSettle(ctx, j.NS))
		}
		if step("restore", h.switchTo(ctx, rec.Desc, rec.Current, rec.Env)) == nil {
			progress(jobs.RolledBack, "current version restored")
			return nil
		}
		return err
	}
	rec.Current, rec.Previous, rec.Env, rec.PrevEnv, rec.Desc, rec.PrevDesc = rec.Previous, rec.Current, rec.PrevEnv, rec.Env, rec.PrevDesc, rec.Desc
	rec.CurBlob, rec.CurSHA, rec.PrevBlob, rec.PrevSHA = rec.PrevBlob, rec.PrevSHA, rec.CurBlob, rec.CurSHA
	if err := step("record", h.State.Save(j.NS, rec)); err != nil {
		return fmt.Errorf("record: %w", err)
	}
	progress(jobs.Healthy, "")
	return nil
}

// ---- the signer's list ---------------------------------------------------------------------------------------------------------

// azureExpect lists a namespace for the version about to start, before it starts: the list otherwise follows the records, which only
// change once a version has proven healthy. It stays in force until azureSettle, so another job's rewrite of the list in the meantime
// cannot drop it. Nothing is ever unlisted early: a version that stops asking leaves the list when it is recorded, and one that fails
// leaves the list as it was.
func (h *Helper) azureExpect(ctx context.Context, ns, label string) error {
	h.azMu.Lock()
	defer h.azMu.Unlock()
	if h.azPending == nil {
		h.azPending = map[string]string{}
	}
	h.azPending[ns] = label
	if err := h.writeAzureLocked(ctx); err != nil {
		delete(h.azPending, ns) // the version will not start, so nothing may list it later
		return err
	}
	return nil
}

// azureSettle drops a job's say and rewrites the list from the records alone.
func (h *Helper) azureSettle(ctx context.Context, ns string) error {
	h.azMu.Lock()
	defer h.azMu.Unlock()
	delete(h.azPending, ns)
	return h.writeAzureLocked(ctx)
}

// syncAzure rewrites the list from the records (and whatever jobs are in flight): at start, after a rebuild.
func (h *Helper) syncAzure(ctx context.Context) error {
	h.azMu.Lock()
	defer h.azMu.Unlock()
	return h.writeAzureLocked(ctx)
}

// writeAzureLocked builds the list from the records on the data disk, the one source of truth, so it is the same after any sequence
// of jobs, a failure or a rebuild. An app is listed when the version on record asked for a token file, and was deployed.
func (h *Helper) writeAzureLocked(ctx context.Context) error {
	labels, err := h.State.Labels()
	if err != nil {
		return err
	}
	want := map[string]signer.App{}
	for label, ns := range labels {
		rec, ok, err := h.State.Load(ns)
		if err != nil {
			return err
		}
		if ok && rec.Current != "" && rec.Label == label && rec.Desc.Azure {
			want[ns] = signer.App{Label: label, OID: ns}
		}
	}
	for ns, label := range h.azPending {
		want[ns] = signer.App{Label: label, OID: ns}
	}
	apps := make([]signer.App, 0, len(want))
	for _, a := range want {
		apps = append(apps, a)
	}
	return h.Sys.SetAzureApps(ctx, apps)
}

func (h *Helper) describe(archive string) (descriptor.Descriptor, error) {
	f, err := os.Open(archive)
	if err != nil {
		return descriptor.Descriptor{}, err
	}
	defer f.Close()
	labels, err := descriptor.ScanArchive(f, h.Cfg.Scan)
	if err != nil {
		return descriptor.Descriptor{}, err
	}
	return descriptor.FromLabels(labels, h.Cfg.Caps)
}
