package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// One loop owns both startup and recovery. Healthy tools do not need
// repeated synthetic encodes. A runtime fault closes admission until a
// fresh preflight passes, even on monitors with no local encode slots.
func (m *Monitor) preflight(ctx context.Context, interval time.Duration) {
	for ctx.Err() == nil {
		caps, err := m.inspection.Preflight(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			m.inspectorUnavailable(ctx)
		} else {
			m.mu.Lock()
			m.local.Capabilities = caps
			m.local.Status = "idle"
			m.mu.Unlock()
			m.Wake()
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
			if !m.verifierReady() {
				break
			}
		}
	}
}

func (m *Monitor) inspectorUnavailable(ctx context.Context) {
	m.mu.Lock()
	changed := m.local.Status != "unavailable"
	m.local.Status = "unavailable"
	m.local.Capabilities.Encoders = []string{}
	m.local.Capabilities.Devices = nil
	m.local.Capabilities.Software = nil
	m.local.Capabilities.HardwareStatus = ""
	m.mu.Unlock()
	if !changed {
		return
	}
	slog.Warn("local media tools unavailable")
	if err := m.DB.Record(ctx, "error", "probe_unavailable", "", "local"); err != nil {
		slog.Error("cannot record media tool failure")
	}
}

// The operator can boot read-only to inspect existing state. Insufficient
// authority must not turn a recoverable journal into a permanent conflict.
var errRecoveryMode = errors.New("recovery_mode_required")

// Every affected group is fenced in Store.Start, before any API call or
// dispatch. Let each wait for fresh mount evidence independently. Filesystem
// operations on one unavailable group must not block unrelated queues.
func (m *Monitor) recoverGroup(ctx context.Context, name string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		ready, err := m.DB.CanReconcile(ctx, name)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("cannot inspect recovery state", "group", name)
			}
			return
		}
		if ready {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
	if ctx.Err() != nil {
		return
	}
	err := m.recoverRemovals(ctx, name)
	if err == nil {
		err = m.recoverPublications(ctx, name)
	}
	if err == nil {
		err = m.DB.FinishRecovery(ctx, name)
	}
	if err != nil {
		if ctx.Err() == nil {
			reason := "recovery_required"
			if errors.Is(err, errRecoveryMode) {
				reason = errRecoveryMode.Error()
			}
			slog.Error("storage recovery blocked", "group", name, "reason", reason)
			if recordErr := m.DB.Record(ctx, "error", reason, "", name); recordErr != nil {
				slog.Error("cannot record recovery hold")
			}
		}
		return
	}
	m.Wake()
}
