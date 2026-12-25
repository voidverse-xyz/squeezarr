package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/store"
)

type transientInspector struct {
	engine.Engine
	failures int
}

func (i *transientInspector) Preflight(context.Context) (engine.Capabilities, error) {
	if i.failures > 0 {
		i.failures--
		return engine.Capabilities{}, engine.ErrUnavailable
	}
	return engine.Capabilities{Encoders: []string{"libx265"}}, nil
}

func (*transientInspector) Probe(context.Context, *os.File, bool) (json.RawMessage, error) {
	return nil, engine.ErrUnavailable
}

func TestMediaPreflightRecoversWithoutFloodingEventLog(t *testing.T) {
	tools := &transientInspector{failures: 3}
	m := testMonitor(t, tools)
	m.local.Status = "checking"
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.preflight(ctx, time.Millisecond)
	}()
	defer func() { cancel(); <-done }()
	waitReady := func() {
		t.Helper()
		for !m.inspectorReady() {
			select {
			case <-ctx.Done():
				t.Fatal("preflight did not recover")
			case <-m.wake:
			}
		}
		if len(m.Workers()[0].Capabilities.Encoders) != 1 {
			t.Fatal("missing recovered capabilities")
		}
	}
	waitReady()
	events, err := m.DB.Events(ctx, store.Filter{Search: "probe_unavailable"})
	check(t, err)
	if events.Total != 1 {
		t.Fatal("duplicate failure events", events.Total)
	}
	m.inspectorUnavailable(ctx)
	waitReady()
}

func TestToolLossProtectsProbeBacklog(t *testing.T) {
	m := testMonitor(t, &transientInspector{})
	m.local.Slots = 1
	ctx := t.Context()
	for i := range 129 {
		name := filepath.Join(m.Roots[0].Path, fmt.Sprintf("sample-%d.mkv", i))
		check(t, os.WriteFile(name, []byte("fixture"), 0600))
	}
	scan(t, m)
	work(t, m, store.Probe)
	if worked, err := m.step(ctx, store.Probe); worked || err != nil || len(m.capacity()) != 0 {
		t.Fatal("new work admitted after tool failure", err)
	}
	stats, err := m.DB.Totals(ctx)
	check(t, err)
	if stats.Counts["pending"] != 129 || stats.Counts["failed"] != 0 {
		t.Fatal(stats)
	}
}

func TestVerifierOutageDoesNotExhaustRemoteRetries(t *testing.T) {
	m := testMonitor(t, &transientInspector{})
	ctx := t.Context()
	root := m.Roots[0]
	check(t, os.WriteFile(filepath.Join(root.Path, "clip.mkv"), []byte("fixture"), 0600))
	scan(t, m)
	probe, err := m.DB.Claim(ctx, store.Probe, "local")
	check(t, err)
	if probe == nil {
		t.Fatal("missing probe")
	}
	plan := media.Plan{ProfileID: "lab", OutputMode: media.Adjacent, RequiredEncoders: []string{"libx265"}}
	check(t, m.DB.CompleteProbe(ctx, *probe, media.Facts{Bytes: probe.Bytes}, 1, []store.Candidate{{Plan: plan}}, ""))
	// More than the normal execution fault budget, across two workers.
	for i := range 5 {
		worker := fmt.Sprintf("worker-%d", i%2)
		task, err := m.DB.ClaimEncode(ctx, store.Offer{MaxSourceBytes: maxSourceSize, WorkerID: worker, Roots: []string{root.ID}, Encoders: []string{"libx265"}})
		check(t, err)
		if task == nil {
			t.Fatal("worker lost its retry allowance")
		}
		_, err = m.inspect(ctx, nil, task.Bytes, "")
		if err != engine.ErrUnavailable {
			t.Fatal("expected verifier failure", err)
		}
		check(t, m.settleError(ctx, *task, err))
		if m.verifierReady() || m.blocked(worker) || m.Workers()[0].Status != "unavailable" {
			t.Fatal("outage charged to the wrong worker")
		}
		m.local.Status = "idle" // Simulate successful revalidation before the next claim.
	}
}
