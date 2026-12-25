package scheduler

import (
	"context"
	"errors"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/store"
)

func (m *Monitor) remover(session *store.RemovalSession) (publication.Remover, error) {
	root, ok := m.root(session.Plan().RootID)
	if !ok || m.mode != config.Controlled {
		return publication.Remover{}, store.ErrHeld
	}
	return publication.Remover{Root: root, Controlled: true, Save: session.Save}, nil
}

// Deletion previews either one active adjacent result or the source together
// with every active adjacent result. No user-supplied path participates.
func (m *Monitor) Deletion(ctx context.Context, fileID, resultID string, revision int64) (store.DeleteScope, error) {
	if m.mode != config.Controlled {
		return store.DeleteScope{}, store.ErrHeld
	}
	session, err := m.DB.SelectRemoval(ctx, fileID, resultID, revision, "")
	if err != nil {
		return store.DeleteScope{}, err
	}
	remover, err := m.remover(session)
	if err != nil {
		return store.DeleteScope{}, err
	}
	checked, err := remover.Inspect(ctx, session.Plan())
	if err != nil {
		return store.DeleteScope{}, removalError(err)
	}
	return session.Preview(ctx, checked, remover.Root.VirtualPath)
}

func (m *Monitor) Delete(ctx context.Context, fileID, resultID string, revision int64, confirmation string) error {
	if m.mode != config.Controlled {
		return store.ErrHeld
	}
	if confirmation == "" {
		return store.ErrConflict
	}
	session, err := m.DB.SelectRemoval(ctx, fileID, resultID, revision, confirmation)
	if err != nil {
		return err
	}
	remover, err := m.remover(session)
	if err != nil {
		return err
	}
	journal, err := remover.Remove(ctx, session.Plan())
	if err == nil {
		return nil
	}

	// Reload the durable decision even if the request was cancelled while a
	// commit acknowledgment was in flight. Never repeat a blind removal.
	repair, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	committed, failure := m.reconcileRemoval(repair, journal.ID)
	if errors.Is(failure, store.ErrMissing) {
		return removalError(err)
	}
	if failure != nil {
		holdCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		if hold := m.DB.RequireRemovalReview(holdCtx, journal.ID); hold != nil {
			return hold
		}
		return store.ErrPending
	}
	if committed {
		return nil
	}
	return removalError(err)
}

func removalError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrHeld), errors.Is(err, store.ErrPending):
		return err
	case errors.Is(err, publication.ErrChanged), errors.Is(err, publication.ErrConflict),
		errors.Is(err, publication.ErrInvalid):
		return store.ErrConflict
	default:
		return store.ErrHeld
	}
}

func (m *Monitor) reconcileRemoval(ctx context.Context, id string) (bool, error) {
	session, j, err := m.DB.InterruptedRemoval(ctx, id)
	if err != nil {
		return false, err
	}
	remover, err := m.remover(session)
	if err != nil {
		return false, err
	}
	if err := session.AuthorizeRecovery(ctx); err != nil {
		return false, err
	}
	final, err := remover.Reconcile(ctx, j)
	return final.Phase == publication.RemovalClean, err
}

func (m *Monitor) recoverRemovals(ctx context.Context, group string) error {
	after := ""
	for {
		ids, err := m.DB.PendingRemovals(ctx, group, after)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		if m.mode != config.Controlled {
			return errRecoveryMode
		}
		for _, id := range ids {
			if _, err := m.reconcileRemoval(ctx, id); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err := m.DB.RequireRemovalReview(ctx, id); err != nil {
					return err
				}
			}
			after = id
		}
	}
}
