package scheduler

import (
	"context"
	"errors"

	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/remote"
	"squeezarr/v2/internal/store"
)

// A missing root stops the group immediately. A worker fault only cools that
// worker down. Neither consumes a library of jobs while a dependency is down.
func (m *Monitor) settleError(ctx context.Context, t store.Task, err error) error {
	var fault storageFault
	switch {
	case errors.As(err, &fault):
		return m.DB.Suspend(ctx, t, fault.reason)
	case errors.Is(err, store.ErrReserved):
		return m.DB.HoldJob(ctx, t, "destination_reserved")
	case errors.Is(err, store.ErrPaused), errors.Is(err, store.ErrHeld), errors.Is(err, store.ErrConflict), errors.Is(err, context.Canceled):
		return m.DB.Release(ctx, t, "admission_changed")
	case errors.Is(err, engine.ErrUnavailable), errors.Is(err, engine.ErrIsolation):
		// The worker protocol reports remote tool failures separately.
		// A local inspector outage must not charge the assigned remote
		// worker or consume this file's retry allowance.
		m.inspectorUnavailable(ctx)
		return m.DB.Release(ctx, t, "probe_unavailable")
	case errors.Is(err, remote.ErrCapacity) && !errors.Is(err, remote.ErrCleanup):
		// The current job no longer fits. Keep the worker available for
		// smaller jobs and allow another worker to claim this one.
		return m.DB.Release(ctx, t, "worker_capacity")
	case errors.Is(err, remote.ErrUnavailable), errors.Is(err, remote.ErrStalled), errors.Is(err, remote.ErrProtocol),
		errors.Is(err, remote.ErrCleanup), errors.Is(err, remote.ErrStorage), errors.Is(err, remote.ErrSource):
		m.coolDown(t.WorkerID)
		return m.DB.Retry(ctx, t, "worker_unavailable")
	case errors.Is(err, engine.ErrStorage):
		return m.DB.Suspend(ctx, t, "root_unavailable")
	case errors.Is(err, engine.ErrInvalidPlan):
		return m.DB.HoldJob(ctx, t, "invalid_profile")
	case errors.Is(err, engine.ErrOutputLimit):
		return m.DB.HoldJob(ctx, t, "output_limit")
	case errors.Is(err, engine.ErrInvalidMedia):
		return m.DB.HoldJob(ctx, t, "verification_failed")
	case errors.Is(err, engine.ErrEncode):
		if t.DeviceID != "" {
			m.coolDown(t.WorkerID + "/" + t.DeviceID)
		} else {
			m.coolDown(t.WorkerID)
		}
		return m.DB.Retry(ctx, t, "transcode_retry")
	default:
		return m.DB.Retry(ctx, t, "operation_error")
	}
}
