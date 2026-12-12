package helper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"

	"yamstudio.unicorn/deploy/internal/audit"
	"yamstudio.unicorn/deploy/internal/request"
)

// Reconcile brings the host back to what the state on the data disk says, for every bound label: the user (with its recorded uid and
// sub-ids), the database role, the image (fetched again from storage and verified against the recorded sha256 when the store is
// gone), the unit, environment file and tmpfiles entry, and the edge block. It is safe to run at every start: a namespace whose
// service is already running and whose image is present is left alone and only gets its edge block checked. A label that fails does
// not stop the others; the errors are joined, each naming its label and step, never a token or a storage address.
//
// It takes the namespace lock like a job, so a deployment arriving during the pass waits for that namespace's turn.
func (h *Helper) Reconcile(ctx context.Context) error {
	labels, err := h.State.Labels()
	if err != nil {
		return fmt.Errorf("reconcile: %w", err)
	}
	labelNames := make([]string, 0, len(labels))
	for l := range labels {
		labelNames = append(labelNames, l)
	}
	sort.Strings(labelNames)
	var errs []error
	// The signer's list first, so a token is waiting when an app comes up (it is rebuilt from the records, never trusted from before).
	if err := h.syncAzure(ctx); err != nil {
		errs = append(errs, fmt.Errorf("reconcile azure list: %w", err))
	}
	for _, l := range labelNames {
		if err := h.reconcileOne(ctx, labels[l], l); err != nil {
			errs = append(errs, fmt.Errorf("reconcile %s: %w", l, err))
		}
		if ctx.Err() != nil {
			break
		}
	}
	return errors.Join(errs...)
}

func (h *Helper) reconcileOne(ctx context.Context, ns, label string) error {
	l := h.lock(ns)
	l.Lock()
	defer l.Unlock()
	rec, ok, err := h.State.Load(ns)
	if err != nil {
		return fmt.Errorf("record: %w", err)
	}
	if !ok || rec.Current == "" {
		return nil // claimed but never deployed successfully: nothing to bring back
	}
	// The table and the record must agree, and the descriptor must belong to this label, before anything reaches the host.
	if !request.ValidLabel(label) || rec.Label != label || rec.Desc.Label != label {
		return errors.New("record does not match its label")
	}
	step := func(name string, err error) error {
		e := audit.Entry{Event: audit.Reconcile, NS: ns, Step: name, SHA256: rec.CurSHA, Outcome: audit.OK}
		if err != nil {
			e.Outcome, e.Detail = audit.Failed, err.Error()
		}
		audit.Log(h.Log, e)
		return err
	}
	if err := step("user", h.Sys.EnsureUser(ctx, label)); err != nil {
		return fmt.Errorf("user: %w", err)
	}
	if rec.Desc.Database == "postgres" {
		if err := step("database", h.Sys.EnsureDatabase(ctx, label)); err != nil {
			return fmt.Errorf("database: %w", err)
		}
	}
	loaded, err := h.ensureImage(ctx, ns, label, rec.Current, rec.CurBlob, rec.CurSHA)
	if step("image", err) != nil {
		return fmt.Errorf("current image: %w", err)
	}
	var prevErr error
	if rec.Previous != "" {
		// The previous image only serves a rollback: failing to bring it back must not keep the current version down.
		if _, err := h.ensureImage(ctx, ns, label, rec.Previous, rec.PrevBlob, rec.PrevSHA); err != nil {
			prevErr = fmt.Errorf("previous image: %w", err)
		}
	}
	if loaded || !h.Sys.Active(ctx, label) {
		if err := step("start", h.Sys.Start(ctx, label, rec.Current, rec.Desc, rec.Env)); err != nil {
			return fmt.Errorf("start: %w", err)
		}
		if err := step("probe", h.Sys.Probe(ctx, label, rec.Desc)); err != nil {
			return fmt.Errorf("health: %w", err) // the edge is not pointed at an app that does not answer
		}
	}
	if err := step("edge", h.Sys.WriteEdge(ctx, label, rec.Desc)); err != nil {
		return fmt.Errorf("edge: %w", err)
	}
	return prevErr
}

// ensureImage makes sure image is in the namespace user's store. It reports whether it had to load it. The archive is downloaded
// with the recorded name and checked against the recorded sha256 like any deployment, must describe this same label, and must load
// to exactly the recorded image id: anything else is refused, so a rebuild never starts an image the state did not record.
func (h *Helper) ensureImage(ctx context.Context, ns, label, image, blobName, sum string) (bool, error) {
	if h.Sys.HasImage(ctx, label, image) {
		return false, nil
	}
	if blobName == "" || sum == "" {
		return false, errors.New("image missing and no archive recorded for it")
	}
	if err := request.Validate(request.Deployment{Blob: blobName, SHA256: sum}, ns); err != nil {
		return false, err
	}
	path, err := h.Cfg.Blob.Download(ctx, blobName, sum, h.Cfg.WorkDir)
	if err != nil {
		return false, fmt.Errorf("download: %w", err)
	}
	defer os.Remove(path)
	d, err := h.describe(path)
	if err != nil {
		return false, err
	}
	if d.Label != label {
		return false, errors.New("archive describes another label")
	}
	got, err := h.Sys.Load(ctx, label, path)
	if err != nil {
		return false, fmt.Errorf("load: %w", err)
	}
	if got != image {
		return false, errors.New("archive loads to a different image id")
	}
	return true, nil
}
