package scheduler

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

func disconnected(err error) bool {
	for _, cause := range []error{
		unix.EIO, unix.ESTALE, unix.EHOSTDOWN, unix.EHOSTUNREACH, unix.ENETDOWN,
		unix.ENETUNREACH, unix.ENETRESET, unix.ENOTCONN, unix.ECONNRESET,
		unix.ECONNABORTED, unix.EPIPE, unix.ETIMEDOUT, unix.EREMOTEIO,
		storage.ErrUnenrolled, context.DeadlineExceeded,
	} {
		if errors.Is(err, cause) {
			return true
		}
	}
	return false
}

func (m *Monitor) holdPublication(ctx context.Context, p store.Publication, failure error) error {
	if !p.Journal.OnSMB() || (!disconnected(failure) && !errors.Is(failure, store.ErrHeld)) {
		return m.DB.RequireRecovery(ctx, p)
	}
	root, ok := m.root(p.Task.RootID)
	if !ok {
		return store.ErrHeld
	}
	if err := m.DB.DeferPublication(ctx, p); err != nil {
		return err
	}
	// Only enqueue the failed owner. Other live transfers in this group
	// may still be unwinding. A restart rebuilds the queue from SQLite.
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.interrupted[root.Group] == nil {
		m.interrupted[root.Group] = make(map[string]bool)
	}
	m.interrupted[root.Group][p.Journal.ID] = true
	return nil
}

// One watcher per group calls this after its health check. A marker alone
// never authorizes a retry: reload the durable intent and verify every name.
func (m *Monitor) resumeTransfers(ctx context.Context, group string) error {
	m.mu.Lock()
	pending, exists := m.interrupted[group]
	ids := make([]string, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	if !exists {
		return nil
	}
	ready, err := m.DB.CanReconcile(ctx, group)
	if err != nil || !ready {
		return err
	}
	for _, id := range ids {
		p, err := m.DB.Publication(ctx, id)
		if err != nil {
			return err
		}
		if !p.Settled {
			if err := m.reconcile(ctx, p); err != nil {
				if ctx.Err() != nil || errors.Is(err, errRecoveryMode) {
					return err
				}
				return m.holdPublication(ctx, p, err)
			}
		}
		m.mu.Lock()
		delete(pending, id)
		m.mu.Unlock()
	}
	if err := m.DB.FinishRecovery(ctx, group); err != nil {
		if errors.Is(err, store.ErrPending) {
			return nil
		}
		return err
	}
	m.mu.Lock()
	if len(pending) == 0 {
		delete(m.interrupted, group)
	}
	m.mu.Unlock()
	m.Wake()
	return nil
}
