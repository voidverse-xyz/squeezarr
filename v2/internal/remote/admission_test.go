package remote

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"math"
	"os"
	"testing"
	"time"

	"github.com/coder/websocket"

	"squeezarr/v2/internal/engine"
)

func TestCancellationDuringSharedWritePreservesOtherSlot(t *testing.T) {
	l := newLab(t, nil)
	l.cfg.Slots = 2
	w := l.start(t, fakeTools{})
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()

	// Keep the socket writer occupied with one real offer while another
	// assignment reserves the second slot and waits for the same writer.
	first := l.job()
	o := offer{
		Owner:  owner{ID: first.ID, Lease: first.Lease, Scratch: rand.Text()},
		RootID: first.RootID, RelativePath: first.RelativePath, ExpectedSHA256: first.ExpectedSHA256,
		Args: first.Plan.Args, Extension: first.Plan.Extension, MaxBytes: first.MaxBytes,
	}
	s, a, err := l.pool.reserve(ctx, w.ID, first, o)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := s.conn.Writer(ctx, websocket.MessageText)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(frame{Version: protocol, Session: s.session, Type: "offer", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(wire); err != nil {
		t.Fatal(err)
	}

	second, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := l.pool.Encode(second, w.ID, l.job(), nil)
		done <- err
	}()
	waitFor(t, func() bool {
		workers := l.pool.Workers()
		return len(workers) == 1 && workers[0].Busy == 2
	})
	cancel()
	select {
	case err := <-done:
		t.Fatalf("cancelled the shared write before delivery was known: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCleanup) {
			t.Fatalf("second slot did not retire cleanly: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("lease cancellation timed out")
	}
	result, err := l.pool.await(ctx, s, a, nil)
	if err != nil || result.SHA256 != hashBytes([]byte(testOutput)) {
		t.Fatalf("unrelated slot lost: %v", err)
	}
	if err := l.pool.release(s, a, false); err != nil {
		t.Fatal(err)
	}
	if workers := l.pool.Workers(); len(workers) != 1 || workers[0].Session != w.Session || workers[0].Busy != 0 {
		t.Fatal("cancellation evicted the session")
	}
	l.checkClean(t)
}

func TestCapacityDeclineKeepsActiveLease(t *testing.T) {
	l := newLab(t, nil)
	l.cfg.Slots = 2
	first := l.job()
	started := make(chan struct{})
	finish := make(chan struct{})
	w := l.start(t, fakeTools{encode: func(ctx context.Context, _, dst *os.File, plan engine.Plan, _ func(engine.Progress)) error {
		if plan.MaxBytes != first.MaxBytes {
			return engine.ErrInvalidPlan
		}
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-finish:
			_, err := dst.WriteString(testOutput)
			return err
		}
	}})
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	done := make(chan error, 1)
	go func() {
		out, err := l.pool.Encode(ctx, w.ID, first, nil)
		if err == nil {
			err = out.Close()
		}
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first encode did not start")
	}

	// Simulate stale free-space telemetry without allocating or filling a disk.
	l.pool.mu.Lock()
	l.pool.peers[w.ID].worker.AvailableBytes = math.MaxInt64
	l.pool.mu.Unlock()
	second := l.job()
	second.MaxBytes = math.MaxInt64 - first.MaxBytes
	if _, err := l.pool.Encode(ctx, w.ID, second, nil); !errors.Is(err, ErrCapacity) || errors.Is(err, ErrCleanup) {
		t.Fatalf("expected scoped capacity decline, got %v", err)
	}
	workers := l.pool.Workers()
	if len(workers) != 1 || workers[0].Session != w.Session || workers[0].Busy != 1 || workers[0].AvailableBytes != 0 {
		t.Fatal("capacity decline lost the active lease or retained stale telemetry")
	}
	if _, err := l.pool.Encode(ctx, w.ID, l.job(), nil); !errors.Is(err, ErrCapacity) {
		t.Fatalf("admission did not wait for fresh capacity evidence: %v", err)
	}
	close(finish)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("active encode failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("active encode did not drain")
	}
	l.checkClean(t)
}

func TestProgressRequiresForwardMovement(t *testing.T) {
	var last progress
	for _, sample := range []struct {
		stage                       string
		bytes, frames, microseconds int64
		advanced                    bool
	}{
		{"source", 100, 0, 0, true},
		{"encoding", 0, 1, 10, true},
		{"source", 200, 0, 0, false},
		{"encoding", 0, 1, 10, false},
		{"encoding", 100, 0, 5, true},
		{"encoding", 20, 1, 10, false},
		{"encoding", 100, 0, 5, false},
		{"encoding", 100, 2, 20, true},
		{"digest", 1, 0, 0, true},
		{"encoding", 200, 3, 30, false},
		{"digest", 1, 0, 0, false},
		{"digest", 2, 0, 0, true},
	} {
		p := progress{Stage: sample.stage, Sample: engine.Progress{Bytes: sample.bytes, Frame: sample.frames, OutTimeUS: sample.microseconds}}
		if last.advance(p) != sample.advanced {
			t.Errorf("unexpected stall watchdog decision for %+v", sample)
		}
	}
}
