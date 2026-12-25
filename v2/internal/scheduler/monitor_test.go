package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

func TestMain(m *testing.M) {
	if engine.IsLauncher() {
		os.Exit(engine.Launch())
	}
	os.Exit(m.Run())
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testMonitor(t *testing.T, tools Inspector) *Monitor {
	t.Helper()
	ctx := t.Context()
	root := config.Root{ID: "library", Name: "Synthetic", Group: "lab", Path: t.TempDir(), Marker: "test", VirtualPath: "/data"}
	check(t, os.WriteFile(filepath.Join(root.Path, storage.MarkerName), []byte(root.Marker), 0600))
	db, err := store.Open(ctx, t.TempDir())
	check(t, err)
	t.Cleanup(func() { db.Close() })
	defaults, err := json.Marshal(store.Defaults())
	check(t, err)
	roots := []config.Root{root}
	check(t, db.Start(ctx, roots, defaults))
	monitor := New(db, roots, tools, "test", "test")
	monitor.local.Status = "idle"
	monitor.scratch = t.TempDir()
	check(t, monitor.Check(ctx, root.ID))
	check(t, db.SetPaused(ctx, false))
	return monitor
}

func work(t *testing.T, m *Monitor, kind store.Kind) {
	t.Helper()
	worked, err := m.step(t.Context(), kind)
	check(t, err)
	if !worked {
		t.Fatalf("no %s available", kind)
	}
}

func scan(t *testing.T, m *Monitor) {
	t.Helper()
	_, err := m.RequestScans(t.Context())
	check(t, err)
	work(t, m, store.Scan)
}

type interruptedProbe struct {
	engine.Engine
	enter   chan struct{}
	release chan struct{}
}

func (f interruptedProbe) Probe(ctx context.Context, _ *os.File, _ bool) (json.RawMessage, error) {
	close(f.enter)
	select {
	case <-f.release:
		return nil, engine.ErrInvalidMedia
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestStorageLossMidProbeHoldsEntireBacklog(t *testing.T) {
	ctx := t.Context()
	tools := interruptedProbe{enter: make(chan struct{}), release: make(chan struct{})}
	m := testMonitor(t, tools)
	root := m.Roots[0]
	for i := range 130 {
		name := filepath.Join(root.Path, fmt.Sprintf("sample-%d.mkv", i))
		check(t, os.WriteFile(name, []byte("placeholder"), 0600))
	}
	scan(t, m)
	done := make(chan error, 1)
	go func() { _, err := m.step(ctx, store.Probe); done <- err }()
	select {
	case <-tools.enter:
	case <-time.After(3 * time.Second):
		t.Fatal("probe never started")
	}
	marker := filepath.Join(root.Path, storage.MarkerName)
	check(t, os.Rename(marker, marker+".hidden"))
	close(tools.release)
	check(t, <-done)
	if worked, err := m.step(ctx, store.Probe); worked || err != nil {
		t.Fatal("dispatched after marker disappeared", err)
	}
	stats, err := m.DB.Totals(ctx)
	check(t, err)
	if stats.Counts["pending"] != 130 || stats.Counts["failed"] != 0 {
		t.Fatal(stats)
	}
	roots, err := m.DB.Roots(ctx, m.Roots)
	check(t, err)
	if roots[0].Status != "held" || roots[0].Reason != "sentinel_missing" {
		t.Fatal(roots)
	}
	check(t, os.Rename(marker+".hidden", marker))
	check(t, m.Check(ctx, root.ID))
	if worked, err := m.step(ctx, store.Probe); worked || err != nil {
		t.Fatal("resumed without two independent checks", err)
	}
}

func TestStopWhileProbingRejectsLateCompletion(t *testing.T) {
	ctx := t.Context()
	tools := interruptedProbe{enter: make(chan struct{}), release: make(chan struct{})}
	m := testMonitor(t, tools)
	check(t, os.WriteFile(filepath.Join(m.Roots[0].Path, "example.mkv"), []byte("fixture"), 0600))
	scan(t, m)
	done := make(chan error, 1)
	go func() { _, err := m.step(ctx, store.Probe); done <- err }()
	select {
	case <-tools.enter:
	case <-time.After(3 * time.Second):
		t.Fatal("probe never started")
	}
	page, err := m.DB.Files(ctx, store.Filter{})
	check(t, err)
	file := page.Items[0]
	items := []store.Selection{{ID: file.ID, Revision: file.Revision}, {ID: "missing", Revision: 1}}
	results, err := m.Batch(ctx, items, "stop")
	check(t, err)
	if results[0] != nil || !errors.Is(results[1], store.ErrMissing) {
		t.Fatal(results)
	}
	select {
	case err := <-done:
		check(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("probe did not stop")
	}
	details, err := m.DB.Details(ctx, file.ID)
	check(t, err)
	if details.File.Status != "stopped" || details.Jobs[0].Status != "cancelled" {
		t.Fatal(details)
	}
	if err := m.FileAction(ctx, file.ID, file.Revision, "requeue"); !errors.Is(err, store.ErrConflict) {
		t.Fatal("stale action", err)
	}
}
