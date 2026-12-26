package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/coder/websocket"

	"squeezarr/v2/internal/engine"
)

func relayLab(t *testing.T) *lab {
	t.Helper()
	l := newLab(t, func(c *PoolConfig) {
		c.Relay = true
		c.SpoolDir = t.TempDir()
	})
	l.cfg.Relay = true
	return l
}

func checkEmpty(t *testing.T, path string) {
	t.Helper()
	if files, err := os.ReadDir(path); err != nil || len(files) != 0 {
		t.Fatalf("unexpected relay artifacts: %v %v", files, err)
	}
}

func TestRelayUsesPrivateScratchAndReadOnlySource(t *testing.T) {
	l := relayLab(t)
	// The worker sees a writable source mount, as in a legacy installation.
	// The file handed to the media executor must nevertheless be read-only.
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	payload := make([]byte, 3*chunkSize+19)
	rand.Read(payload)
	tools := fakeTools{encode: func(_ context.Context, src, dst *os.File, _ engine.Plan, _ func(engine.Progress)) error {
		if _, err := src.Write([]byte("unsafe")); err == nil {
			return errors.New("writable source descriptor")
		}
		_, err := dst.Write(payload)
		return err
	}}
	go func() { done <- run(ctx, l.cfg, tools, readOnly) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("runner shutdown: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Error("runner is still running")
		}
	})
	waitFor(t, func() bool { return len(l.pool.Workers()) == 1 })
	for i := range 2 {
		out, err := l.pool.Encode(ctx, l.cfg.ID, l.job(), nil)
		if err != nil {
			t.Fatal(err)
		}
		checkEmpty(t, l.pool.cfg.SpoolDir)
		if _, err = out.File.Write([]byte("unsafe")); err == nil {
			t.Fatal("monitor result is writable")
		}
		data, err := io.ReadAll(out.File)
		if err != nil || !bytes.Equal(data, payload) || out.Bytes != int64(len(data)) || out.SHA256 != hashBytes(data) {
			t.Fatalf("invalid transfer %d: bytes=%d err=%v", i, len(data), err)
		}
		if err = out.Close(); err != nil {
			t.Fatal(err)
		}
		if err = out.Close(); err != nil {
			t.Fatal(err)
		}
		l.checkClean(t)
	}
}

func TestRelayRequiresBothPeersAndPrivateScratch(t *testing.T) {
	for _, tc := range []string{"missing-worker-opt-in", "missing-monitor-opt-in", "unprotected-monitor", "unprotected-worker"} {
		t.Run(tc, func(t *testing.T) {
			l := relayLab(t)
			switch tc {
			case "missing-worker-opt-in":
				l.cfg.Relay = false
			case "missing-monitor-opt-in":
				l.pool.cfg.Relay = false
			case "unprotected-monitor", "unprotected-worker":
				dir := l.pool.cfg.SpoolDir
				if tc == "unprotected-worker" {
					dir = l.cfg.SpoolDir
				}
				if err := os.Chmod(dir, 0777); err != nil {
					t.Fatal(err)
				}
			}
			r := l.instance(t)
			r.hello.Relay = l.cfg.Relay
			ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			if err := r.connect(ctx); err == nil || ctx.Err() != nil {
				t.Fatalf("admission did not reject promptly: %v", err)
			}
			if len(l.pool.Workers()) != 0 {
				t.Fatal("rejected worker visible")
			}
			checkEmpty(t, l.pool.cfg.SpoolDir)
			l.checkClean(t)
		})
	}
}

// Negotiate using the real runner, then control the wire only for one result.
func (l *lab) relayPeer(t *testing.T, ctx context.Context) *runner {
	t.Helper()
	r := l.instance(t)
	r.hello.Relay = true
	dir, err := directory(r.cfg.SpoolDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dir.Close() })
	r.spool = dir
	conn, _, err := websocket.Dial(ctx, l.cfg.URL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + l.cfg.Token}}, Subprotocols: []string{subprotocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.conn = conn
	t.Cleanup(func() { conn.CloseNow() })
	if err := r.prove(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(l.pool.Workers()) == 1 })
	return r
}

// Begin the handoff and hold the first block until the test replies.
func (l *lab) beginRelay(t *testing.T, ctx context.Context, r *runner, data []byte) (position, context.CancelFunc, <-chan error) {
	t.Helper()
	lease, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		out, err := l.pool.Encode(lease, l.cfg.ID, l.job(), nil)
		if err == nil {
			out.Close()
		}
		done <- err
	}()
	o, err := expect[offer](ctx, r.link, "offer")
	if err != nil || r.send(ctx, "ack", o.Owner) != nil {
		t.Fatal("invalid offer")
	}
	res := result{Owner: o.Owner, Bytes: int64(len(data)), SHA256: hashBytes(data)}
	if err := r.send(ctx, "result", res); err != nil {
		t.Fatal(err)
	}
	request, err := expect[position](ctx, r.link, "fetch")
	if err != nil || request.Owner != o.Owner || request.Offset != 0 {
		t.Fatalf("wrong fetch: %v", err)
	}
	return request, cancel, done
}

func sendBlock(t *testing.T, ctx context.Context, r *runner, request position, data []byte) {
	t.Helper()
	h, err := r.header("chunk", request)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.write(ctx, websocket.MessageBinary, append(append(h, '\n'), data...)); err != nil {
		t.Fatal(err)
	}
}

func TestRelayHeartbeatAndCancellationAfterPartialTransfer(t *testing.T) {
	l := relayLab(t)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	r := l.relayPeer(t, ctx)
	data := make([]byte, chunkSize+7)
	first, cancel, done := l.beginRelay(t, ctx, r, data)
	beat := pulse{Sequence: 1, Leases: []string{first.Owner.Lease}, Metrics: Resources()}
	if err := r.send(ctx, "heartbeat", beat); err != nil {
		t.Fatal(err)
	}
	reply, err := expect[renewal](ctx, r.link, "renew")
	if err != nil || len(reply.Leases) != 1 || reply.Leases[0] != first.Owner.Lease {
		t.Fatalf("relay blocked heartbeat: %v", err)
	}
	sendBlock(t, ctx, r, first, data[:chunkSize])
	next, err := expect[position](ctx, r.link, "fetch")
	if err != nil || next.Owner != first.Owner || next.Offset != chunkSize {
		t.Fatalf("wrong second block: %v", err)
	}
	cancel()
	ack, err := expect[owner](ctx, r.link, "cancel")
	if err != nil || ack != first.Owner {
		t.Fatalf("cancel not delivered: %v", err)
	}
	// A reply already in flight when cancellation was sent may still reach
	// the monitor. It must never publish or invalidate an unrelated lease.
	sendBlock(t, ctx, r, next, data[chunkSize:])
	if err := r.send(ctx, "released", released{Owner: ack, Clean: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCleanup) {
			t.Fatal("partial transfer was not cancelled cleanly", err)
		}
	case <-ctx.Done():
		t.Fatal("cancelled transfer still active")
	}
	if workers := l.pool.Workers(); len(workers) != 1 || workers[0].Busy != 0 {
		t.Fatal("late block disrupted the session")
	}
	checkEmpty(t, l.pool.cfg.SpoolDir)
	l.checkClean(t)
}

func TestRelayRefusesPartialStaleOrCancelledOutput(t *testing.T) {
	for _, tc := range []string{"cancel", "disconnect", "digest", "stalled", "offset", "owner", "oversized", "truncated"} {
		t.Run(tc, func(t *testing.T) {
			l := relayLab(t)
			l.pool.cfg.StallTimeout = 500 * time.Millisecond
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			r := l.relayPeer(t, ctx)
			data := []byte(testOutput)
			request, cancel, failed := l.beginRelay(t, ctx, r, data)
			switch tc {
			case "cancel":
				cancel()
			case "disconnect":
				r.conn.CloseNow()
			case "digest":
				data[0] ^= 1
			case "offset":
				request.Offset++
			case "owner":
				request.Owner.Scratch = rand.Text()
			case "oversized":
				data = append(data, '!')
			case "truncated":
				data = data[:len(data)-1]
			}
			if tc != "stalled" && tc != "disconnect" && tc != "cancel" {
				sendBlock(t, ctx, r, request, data)
			}
			want := ErrUnavailable
			switch tc {
			case "cancel", "digest", "stalled":
				want = map[string]error{"cancel": context.Canceled, "digest": ErrProtocol, "stalled": ErrStalled}[tc]
				ack, err := expect[owner](ctx, r.link, "cancel")
				if err != nil || ack != request.Owner || r.send(ctx, "released", released{Owner: ack, Clean: true}) != nil {
					t.Fatalf("failed transfer did not cancel the lease: %v", err)
				}
			}
			select {
			case err := <-failed:
				if !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
			case <-ctx.Done():
				t.Fatal("failed transfer still active")
			}
			checkEmpty(t, l.pool.cfg.SpoolDir)
			l.checkClean(t)
		})
	}
}
