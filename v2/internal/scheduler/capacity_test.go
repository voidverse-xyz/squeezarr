package scheduler

import (
	"errors"
	"math"
	"testing"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/remote"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

func TestCapacityReservesOutstandingClaims(t *testing.T) {
	c := capacity{offer: store.Offer{WorkerID: "one"}, slots: 3, available: 30 << 20}
	active := map[string]*store.Task{
		"first":  {WorkerID: "one", Bytes: 5 << 20},
		"second": {WorkerID: "one", Bytes: 1},
		"other":  {WorkerID: "two", Bytes: 30 << 20},
	}
	// 30 MiB minus 10 MiB and the 8 MiB minimum leaves a 6 MiB source.
	if got := c.maxSourceBytes(active); got != 6<<20 {
		t.Fatalf("unexpected remaining capacity %d", got)
	}
	c.slots = 2
	if c.maxSourceBytes(active) != 0 {
		t.Fatal("overbooked worker")
	}
	c.available = minimumOutput - 1
	if c.maxSourceBytes(nil) != 0 {
		t.Fatal("worker cannot fit even a minimum allocation")
	}
	c.available = math.MaxInt64
	if c.maxSourceBytes(nil) != maxSourceSize {
		t.Fatal("unbounded scratch budget")
	}
}

func TestRelayCapacitySharesMonitorScratchAcrossWorkers(t *testing.T) {
	const mb = 1 << 20
	// This snapshot has 10 MiB reserved locally and 8 MiB on each of two
	// runners. All three results must eventually fit on the monitor.
	active := map[string]*store.Task{
		"first":  {WorkerID: "local", Bytes: 5 * mb},
		"second": {WorkerID: "one", Bytes: 1},
		"third":  {WorkerID: "two", Bytes: 4 * mb},
	}
	for _, tc := range []struct {
		name, worker       string
		available, scratch int64
		slots              int
		want               int64
	}{
		{"local counts remote allocations", "local", 40, 40, 2, 7},
		{"remote counts all allocations once", "one", 40, 40, 2, 7},
		{"private spool limits worker", "one", 18, 40, 2, 5},
		{"other workers use no private space or slots", "three", 8, 40, 1, 4},
		{"no room for minimum output", "three", 64, 33, 1, 0},
		{"scratch shrank below reservation", "local", 16, 16, 2, 0},
		{"no slot", "two", 40, 40, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := capacity{offer: store.Offer{WorkerID: tc.worker}, slots: tc.slots,
				available: tc.available * mb, relay: true, scratch: tc.scratch * mb}
			if got := c.maxSourceBytes(active); got != tc.want*mb {
				t.Fatalf("max source bytes %d, want %d", got, tc.want*mb)
			}
		})
	}
	// Every offer in a dispatch cycle must see claims made earlier in it.
	c := capacity{offer: store.Offer{WorkerID: "next"}, slots: 1, available: 64 * mb, relay: true, scratch: 40 * mb}
	active["fourth"] = &store.Task{WorkerID: "three", Bytes: 1}
	if c.maxSourceBytes(active) != 0 {
		t.Fatal("overbooked monitor scratch within a dispatch cycle")
	}
}

func TestCapacitySkipsOversizedFilesAndProtectsRetryAllowance(t *testing.T) {
	m := testMonitor(t, nil)
	ctx := t.Context()
	root := m.Roots[0].ID
	_, err := m.DB.RequestScan(ctx, root)
	check(t, err)
	scan, err := m.DB.Claim(ctx, store.Scan, "local")
	check(t, err)
	if scan == nil {
		t.Fatal("missing scan")
	}
	files := []storage.Observation{
		{Path: "large.mkv", Identity: "large", Bytes: 20 << 20},
		{Path: "small.mkv", Identity: "small", Bytes: 4 << 20},
	}
	check(t, m.DB.Observe(ctx, *scan, files))
	check(t, m.DB.CompleteScan(ctx, *scan))
	plan := media.Plan{ProfileID: "lab", OutputMode: media.Adjacent, RequiredEncoders: []string{"libx265"}}
	for range files {
		probe, err := m.DB.Claim(ctx, store.Probe, "local")
		check(t, err)
		if probe == nil {
			t.Fatal("missing probe")
		}
		candidate := store.Candidate{Plan: plan}
		if probe.Path == "small.mkv" {
			candidate.Priority = 20 // Force the dispatcher to look past the large file.
		}
		check(t, m.DB.CompleteProbe(ctx, *probe, media.Facts{Bytes: probe.Bytes}, 1, []store.Candidate{candidate}, ""))
	}

	offer := store.Offer{WorkerID: "small", Roots: []string{root}, Encoders: []string{"libx265"}}
	if task, err := m.DB.ClaimEncode(ctx, offer); err != nil || task != nil {
		t.Fatal("missing free space admitted work", task, err)
	}
	offer.MaxSourceBytes = sourceLimit(minimumOutput)
	for range 5 {
		task, err := m.DB.ClaimEncode(ctx, offer)
		check(t, err)
		if task == nil || task.Path != "small.mkv" {
			t.Fatal("eligible file skipped or lost retry allowance", task)
		}
		check(t, m.settleError(ctx, *task, remote.ErrCapacity))
		if m.blocked(offer.WorkerID) {
			t.Fatal("temporary shortfall blocked the worker")
		}
	}
	offer.WorkerID = "large"
	offer.MaxSourceBytes = sourceLimit(40 << 20)
	task, err := m.DB.ClaimEncode(ctx, offer)
	check(t, err)
	if task == nil || task.Path != "large.mkv" || task.Attempts != 1 {
		t.Fatal("oversized file consumed earlier attempts", task)
	}
}

func TestLocalScratchShortfallAtHandoff(t *testing.T) {
	m := testMonitor(t, nil)
	_, err := m.encode(t.Context(), store.Task{WorkerID: "local"}, media.Plan{}, "", math.MaxInt64-freeReserve, nil)
	if !errors.Is(err, remote.ErrCapacity) {
		t.Fatalf("expected temporary capacity failure, got %v", err)
	}
}
