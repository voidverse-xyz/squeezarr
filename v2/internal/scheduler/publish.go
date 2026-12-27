package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/remote"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

func (m *Monitor) publisher(r config.Root, p *store.PublicationSession) publication.Publisher {
	return publication.Publisher{Root: r, Controlled: m.mode == config.Controlled, Save: p.Save, Reserved: p.Reserved,
		OnLease: func(ctx context.Context, event publication.LeaseEvent) {
			m.reportLease(ctx, p.Task, event)
		},
	}
}

func (m *Monitor) publish(ctx context.Context, t store.Task, root config.Root, plan media.Plan, before media.Facts, out remote.Output, rejection string) error {
	if err := m.DB.Stage(ctx, t, store.Verifying); err != nil {
		return err
	}
	session := store.PublicationSession{Store: m.DB, Task: t, RetentionDays: m.retentionDays, RejectedBy: rejection}
	if rejection != "" {
		plan = store.RetainedPlan(plan)
	}
	publisher := m.publisher(root, &session)
	retention := publication.Zero
	if m.retentionDays > 0 {
		retention = publication.Retain
	}
	smb, err := publication.OnSMB(root.Path)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	delivered := m.homeLAN && t.WorkerID != "local"
	candidate := out.File
	if delivered != (candidate == nil) {
		return remote.ErrProtocol
	}
	if smb && !delivered {
		// Only shared-spool and manual SMB results need a private monitor copy.
		if t.ManualResult != "" || t.WorkerID != "local" {
			candidate, err = m.privateCandidate(ctx, out)
			if err != nil {
				return err
			}
			defer candidate.Close()
		}
		facts, err := m.verifyCandidate(ctx, t, root, candidate, plan, before, out.Bytes, out.SHA256)
		if err != nil {
			return m.verificationFailure(ctx, t, root, facts, err)
		}
		if err := m.DB.Current(ctx, t); err != nil {
			return err
		}
		session.Verified = &facts
	}
	req := publication.Request{
		Source: t.Path, Identity: t.Identity, SourceDigest: before.Digest,
		OutputDigest: out.SHA256, Plan: plan, Retention: retention, Verified: session.Verified,
	}
	var j publication.Journal
	if !delivered && smb {
		if err := m.DB.Stage(ctx, t, store.Transferring); err != nil {
			return err
		}
	}
	if delivered {
		j, err = publisher.Adopt(ctx, req, t.Lease, out.Bytes)
	} else {
		j, err = publisher.Prepare(ctx, req, candidate)
	}
	if err != nil {
		return m.afterError(ctx, j.ID, err)
	}
	// A runner must confirm the handoff before its output is considered.
	if err := out.Close(); err != nil {
		return m.afterError(ctx, j.ID, err)
	}
	if session.Verified == nil {
		stage, err := publisher.OpenStage(ctx, j)
		if err != nil {
			return m.afterError(ctx, j.ID, err)
		}
		after, err := m.verifyCandidate(ctx, t, root, stage, plan, before, j.Output.Bytes, j.Output.Digest)
		stage.Close()
		if err != nil {
			if ctx.Err() != nil {
				return m.afterError(ctx, j.ID, ctx.Err())
			}
			if _, abortErr := publisher.Abort(ctx, j); abortErr != nil {
				return m.afterError(ctx, j.ID, abortErr)
			}
			return m.verificationFailure(ctx, t, root, after, err)
		}
		session.Verified = &after
	}
	if err := m.DB.Stage(ctx, t, store.Publishing); err != nil {
		return m.afterError(ctx, j.ID, err)
	}
	if _, err = publisher.Commit(ctx, j); err != nil {
		return m.afterError(ctx, j.ID, err)
	}
	return nil
}

func (m *Monitor) verifyCandidate(ctx context.Context, t store.Task, root config.Root, f *os.File, plan media.Plan, before media.Facts, size int64, digest string) (media.Facts, error) {
	after, err := m.inspect(ctx, f, size, digest)
	if err != nil {
		return media.Facts{Bytes: size}, err
	}
	if err := media.Verify(plan, before, after); err != nil {
		// Verify returns only internal, fixed reason codes.
		return after, media.RejectReason(err.Error())
	}
	if err := m.DB.Current(ctx, t); err != nil {
		return after, err
	}
	if err := m.DB.Stage(ctx, t, store.Quality); err != nil {
		return after, err
	}
	select {
	case m.verification <- struct{}{}:
		defer func() { <-m.verification }()
	case <-ctx.Done():
		return after, ctx.Err()
	}
	enrolled, err := storage.Open(root)
	if err != nil {
		return after, storageFault{storage.Reason(err)}
	}
	defer enrolled.Close()
	source, err := enrolled.Source(t.Path, t.Identity)
	if err != nil {
		return after, storageFault{storage.Reason(err)}
	}
	defer source.Close()
	report, err := m.inspection.CompareVideo(ctx, source, f, plan, before, after)
	if err == nil {
		err = report.Check(plan.Verification)
		report.Reason, _ = media.RejectedBy(err)
	}
	if err == nil || report.Reason != "" {
		if saveErr := m.DB.RecordVerification(ctx, t, report); saveErr != nil {
			return after, saveErr
		}
	}
	if err != nil {
		return after, err
	}
	return after, m.DB.Current(ctx, t)
}

func (m *Monitor) verificationFailure(ctx context.Context, t store.Task, root config.Root, after media.Facts, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var fault storageFault
	if errors.As(err, &fault) || errors.Is(err, store.ErrStale) || errors.Is(err, store.ErrHeld) {
		return err
	}
	if errors.Is(err, engine.ErrStorage) || errors.Is(err, engine.ErrUnavailable) || errors.Is(err, engine.ErrIsolation) {
		return err
	}
	if err := sameSource(root, t); err != nil {
		return err
	}
	reason := "verification_failed"
	if code, ok := media.RejectedBy(err); ok {
		reason = code
	}
	return m.DB.Reject(ctx, t, reason, after.Bytes)
}

func publishError(err error) error {
	switch {
	case errors.Is(err, publication.ErrUnsupported), errors.Is(err, publication.ErrLease), errors.Is(err, unix.EOPNOTSUPP):
		return storageFault{"publication_unsupported"}
	case errors.Is(err, publication.ErrChanged), errors.Is(err, publication.ErrConflict):
		return storageFault{"source_changed"}
	case disconnected(err), errors.Is(err, unix.EROFS), errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT), errors.Is(err, unix.ENOENT), errors.Is(err, unix.EACCES):
		return storageFault{storage.Reason(err)}
	default:
		return err
	}
}

func (m *Monitor) afterError(ctx context.Context, id string, cause error) error {
	if id == "" {
		return publishError(cause)
	}
	// Caller cancellation must not prevent a rollback. Limit the independent
	// repair attempt. A second interruption is handled on the next startup.
	repair, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	p, err := m.DB.Publication(repair, id)
	if errors.Is(err, store.ErrMissing) {
		return publishError(cause)
	}
	if err != nil {
		return err
	}
	if !p.Settled {
		// A failed acquisition cannot have crossed the commit gate. Preserve
		// the verified stage and defer repair instead of spending a second
		// retry budget immediately or deleting evidence on exhaustion.
		if p.Journal.OnSMB() && p.Journal.Phase == publication.Staged &&
			(errors.Is(cause, publication.ErrLeaseExhausted) || errors.Is(cause, publication.ErrLeaseInterrupted)) {
			if err := m.deferPublication(repair, p); err != nil {
				return err
			}
			return storageFault{"publication_recovery"}
		}
		if err := m.reconcile(repair, p); err != nil {
			// A large file can exhaust the independent repair budget. Persist
			// the hold in a separate transaction even after that deadline.
			hold, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer done()
			if err := m.holdPublication(hold, p, err); err != nil {
				return err
			}
			return storageFault{"publication_recovery"}
		}
	}
	switch p.Journal.Phase {
	case publication.Committed, publication.RemovingBackup:
		return nil
	}
	return publishError(cause)
}

func (m *Monitor) reconcile(ctx context.Context, p store.Publication) error {
	r, ok := m.root(p.Task.RootID)
	if !ok {
		return store.ErrHeld
	}
	if m.mode == config.Disabled || p.Journal.Mode == media.Overwrite && m.mode != config.Controlled {
		return errRecoveryMode
	}
	session := store.PublicationSession{Store: m.DB, Task: p.Task, Previous: p.Journal.Phase}
	_, err := m.publisher(r, &session).Reconcile(ctx, p.Journal)
	return err
}

func (m *Monitor) recoverPublications(ctx context.Context, group string) error {
	after := ""
	for {
		batch, err := m.DB.Recovery(ctx, group, after)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, p := range batch {
			if err := m.reconcile(ctx, p); err != nil {
				if errors.Is(err, errRecoveryMode) || ctx.Err() != nil {
					return err
				}
				if err := m.holdPublication(ctx, p, err); err != nil {
					return err
				}
			}
			after = p.Journal.ID
		}
	}
}

func (m *Monitor) expireBackups(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.expireNext(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("backup retained pending review")
			}
		}
	}
}

func (m *Monitor) expireNext(ctx context.Context) error {
	if m.mode != config.Controlled {
		return store.ErrHeld
	}
	record, err := m.DB.DueBackup(ctx)
	if err != nil || record == nil {
		return err
	}
	root, ok := m.root(record.Task.RootID)
	if !ok {
		return store.ErrHeld
	}
	session := store.PublicationSession{Store: m.DB, Task: record.Task, Previous: record.Journal.Phase}
	_, err = m.publisher(root, &session).Expire(ctx, record.Journal)
	if err != nil {
		if err = m.afterError(ctx, record.Journal.ID, err); err != nil {
			return errors.Join(err, m.DB.DeferExpiry(ctx, *record))
		}
	}
	return m.DB.Record(ctx, "info", "backup_expired", root.ID, record.Task.FileID)
}

func (m *Monitor) Rollback(ctx context.Context, id, fileID string, revision int64) error {
	if m.mode != config.Controlled {
		return store.ErrHeld
	}
	record, err := m.DB.Publication(ctx, id)
	if err != nil {
		return err
	}
	if record.Task.FileID != fileID || !record.Journal.HasBackup() {
		return store.ErrConflict
	}
	root, ok := m.root(record.Task.RootID)
	if !ok {
		return store.ErrHeld
	}
	record.Task.Epoch, err = m.DB.Epoch(ctx, root.ID)
	if err != nil {
		return err
	}
	session := store.PublicationSession{Store: m.DB, Task: record.Task, FileRevision: revision}
	j, err := m.publisher(root, &session).Reverse(ctx, record.Journal)
	if err != nil {
		return m.afterError(ctx, j.ID, err)
	}
	return nil
}
