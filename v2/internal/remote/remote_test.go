package remote

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

const (
	testSource = "synthetic original"
	testOutput = "synthetic encoded"
)

type fakeTools struct {
	encode func(context.Context, *os.File, *os.File, engine.Plan, func(engine.Progress)) error
}

func (f fakeTools) Preflight(ctx context.Context) (engine.Capabilities, error) {
	return engine.Capabilities{
		FFmpegVersion: "fixture", FFprobeVersion: "fixture", LandlockABI: 4,
		HardwareStatus: engine.HardwareBlocked, Encoders: []string{"libx265", "aac"},
	}, ctx.Err()
}
func (f fakeTools) Encode(ctx context.Context, src, dst *os.File, plan engine.Plan, progress func(engine.Progress)) error {
	if f.encode != nil {
		return f.encode(ctx, src, dst, plan, progress)
	}
	original, err := io.ReadAll(src)
	if err != nil || string(original) != testSource || plan.Format != "matroska" {
		return engine.ErrEncode
	}
	progress(engine.Progress{Frame: 10, Bytes: 5, FPS: 24, OutTimeUS: 500000, Speed: 1})
	_, err = io.WriteString(dst, testOutput)
	return err
}

// Unit tests cannot mount disks. Only the unexported mount check is replaced.
// Openat2, exclusive scratch, directory sync, sockets, hashing and leases are
// real. Separate tests exercise the default read-only enforcement.
func mountedRO(*os.File) bool { return true }

type lab struct {
	pool   *Pool
	cfg    RunnerConfig
	server *httptest.Server
}

func newLab(t *testing.T, configure func(*PoolConfig)) *lab {
	t.Helper()
	base := t.TempDir()
	monitor := config.Root{ID: "films", Name: "Films", Marker: rand.Text(), Path: filepath.Join(base, "monitor")}
	runner := monitor
	runner.Path = filepath.Join(base, "worker")
	for _, r := range []config.Root{monitor, runner} {
		if err := os.Mkdir(r.Path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.Path, storage.MarkerName), []byte(r.Marker+"\n"), 0400); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.Path, "video.mkv"), []byte(testSource), 0400); err != nil {
			t.Fatal(err)
		}
	}
	spool := filepath.Join(base, "spools", "node-a")
	if err := os.MkdirAll(spool, 0700); err != nil {
		t.Fatal(err)
	}
	opts := PoolConfig{Token: rand.Text(), SpoolDir: filepath.Dir(spool), Roots: []config.Root{monitor}, AllowInsecure: true}
	if configure != nil {
		configure(&opts)
	}
	p, err := NewPool(opts)
	if err != nil {
		t.Fatal(err)
	}
	p.isReadOnly = mountedRO
	site := httptest.NewServer(p)
	cfg := RunnerConfig{URL: "ws" + strings.TrimPrefix(site.URL, "http") + Path, ID: "node-a", Name: "Test worker", Token: opts.Token, SpoolDir: spool,
		Roots: []config.Root{runner}, AllowInsecure: true, Slots: 1, Version: defaultVersion}
	t.Cleanup(func() { p.Close(); site.Close() })
	return &lab{pool: p, cfg: cfg, server: site}
}

func waitFor(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for worker state")
}

func (l *lab) start(t *testing.T, tools fakeTools) Worker {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, l.cfg, tools, mountedRO) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("runner ended: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Error("runner did not drain")
		}
	})
	var workers []Worker
	waitFor(t, func() bool {
		select {
		case err := <-done:
			done <- err
			t.Fatalf("runner start: %v", err)
		default:
		}
		workers = l.pool.Workers()
		return len(workers) == 1
	})
	return workers[0]
}

func (l *lab) job() Job {
	return Job{ID: rand.Text(), Lease: rand.Text(), RootID: "films", RelativePath: "video.mkv", ExpectedSHA256: hashBytes([]byte(testSource)),
		Plan: media.Plan{Args: []string{"-map", "0", "-c", "copy", "-c:v", "libx265"}, Format: "matroska", Encoder: "libx265", Extension: "mkv"}, MaxBytes: 1 << 20}
}

func (l *lab) checkClean(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(l.cfg.SpoolDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("spool not empty: %v %v", entries, err)
	}
	for _, r := range []config.Root{l.cfg.Roots[0], l.pool.cfg.Roots[0]} {
		data, err := os.ReadFile(filepath.Join(r.Path, "video.mkv"))
		if err != nil || string(data) != testSource {
			t.Errorf("source modified: %v", err)
		}
	}
}

func TestRunnerTransferAndPause(t *testing.T) {
	l := newLab(t, func(c *PoolConfig) {
		c.OnRegister = func(w Worker) (bool, error) { return w.ID == "node-a", nil }
	})
	w := l.start(t, fakeTools{})
	job := l.job()
	job.Session = w.Session
	p := l.pool
	if !w.Paused || w.Busy != 0 || w.Slots != 1 || w.AvailableBytes < job.MaxBytes || w.LastSeen <= 0 || w.Version != defaultVersion || !slices.Equal(w.Roots, []string{"films"}) {
		t.Fatalf("bad registration: %+v", w)
	}
	l.checkClean(t)
	if len(p.Eligible("films", job.Plan)) != 0 {
		t.Fatal("paused worker eligible")
	}
	if _, err := p.Encode(t.Context(), w.ID, job, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("pause bypassed: %v", err)
	}
	if err := p.Pause(w.ID, false); err != nil {
		t.Fatal(err)
	}
	w.Roots[0] = "other"
	w.Capabilities.Encoders[0] = "other"
	if len(p.Eligible("films", job.Plan)) != 1 || len(p.Eligible("other", job.Plan)) != 0 {
		t.Fatal("exported worker aliases internal slices")
	}
	unsupported := job.Plan
	unsupported.Args = append(slices.Clone(job.Plan.Args), "-c:a", "flac")
	if len(p.Eligible("films", unsupported)) != 0 {
		t.Fatal("unsupported audio encoder admitted")
	}

	out, err := p.Encode(t.Context(), w.ID, job, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if len(p.Eligible("films", job.Plan)) != 0 || p.Workers()[0].Busy != 1 {
		t.Fatal("slot reused during transfer")
	}
	if _, err := p.Encode(t.Context(), w.ID, l.job(), nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("slot overbooked: %v", err)
	}
	if _, err := out.File.Write([]byte("x")); err == nil {
		t.Error("monitor was handed writable output")
	}
	data, err := io.ReadAll(out.File)
	if err != nil || string(data) != testOutput || out.Bytes != int64(len(data)) || out.SHA256 != hashBytes(data) {
		t.Fatalf("invalid output: %q %v", data, err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if len(p.Eligible("films", job.Plan)) != 1 {
		t.Fatal("slot never released")
	}
	l.checkClean(t)
}

func TestHardwareFallbackRequiresExplicitPlan(t *testing.T) {
	l := newLab(t, nil)
	w := l.start(t, fakeTools{})
	job := l.job()
	facts := media.Facts{Streams: []media.Stream{{Type: "video", Codec: "h264"}}}
	profile := media.Builtins()[0]
	profile.Flags = "-map 0 -c copy -c:v hevc_qsv -b:v 8M -pix_fmt p010le"
	primary, err := media.BuildPlan(profile, job.RelativePath, facts)
	if err != nil {
		t.Fatal(err)
	}
	job.Plan = primary
	if len(l.pool.Eligible(job.RootID, primary)) != 0 {
		t.Fatal("hardware-only plan reported eligible")
	}
	if _, err := l.pool.Encode(t.Context(), w.ID, job, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("hardware-only plan assigned: %v", err)
	}
	l.checkClean(t)

	profile.FallbackFlags = "-map 0 -c copy -c:v libx265 -crf 22 -pix_fmt yuv420p10le"
	fallback, err := media.BuildFallbackPlan(profile, job.RelativePath, facts)
	if err != nil {
		t.Fatal(err)
	}
	if !fallback.Fallback || len(l.pool.Eligible(job.RootID, fallback)) != 1 {
		t.Fatal("compatible software plan was not eligible")
	}
	job.Plan = fallback
	out, err := l.pool.Encode(t.Context(), w.ID, job, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	l.checkClean(t)
}

func TestCancellationDrainsAndRetainsWorker(t *testing.T) {
	started := make(chan struct{})
	ended := make(chan struct{})
	sample := make(chan engine.Progress, 1)
	l := newLab(t, nil)
	w := l.start(t, fakeTools{encode: func(ctx context.Context, _, dst *os.File, _ engine.Plan, notify func(engine.Progress)) error {
		defer close(ended)
		dst.WriteString("partial")
		notify(engine.Progress{Frame: 13, Bytes: 7})
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := l.pool.Encode(ctx, w.ID, l.job(), func(p engine.Progress) { sample <- p })
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("encode not started")
	}
	select {
	case p := <-sample:
		if p.Frame != 13 {
			t.Error("wrong progress")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing progress")
	}
	if err := l.pool.Pause(w.ID, true); err != nil {
		t.Fatal(err)
	}
	if l.pool.Workers()[0].Busy != 1 {
		t.Fatal("pause interrupted current job")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCleanup) {
			t.Fatalf("cancel failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not settle")
	}
	select {
	case <-ended:
	default:
		t.Error("cancel returned before process exit")
	}
	if workers := l.pool.Workers(); len(workers) != 1 || workers[0].Busy != 0 || !workers[0].Paused {
		t.Fatal("cancel lost or resumed worker")
	}
	l.checkClean(t)
}

func TestStallTimeout(t *testing.T) {
	l := newLab(t, func(c *PoolConfig) { c.StallTimeout = 80 * time.Millisecond })
	w := l.start(t, fakeTools{encode: func(ctx context.Context, _, _ *os.File, _ engine.Plan, _ func(engine.Progress)) error {
		<-ctx.Done()
		return ctx.Err()
	}})
	if _, err := l.pool.Encode(t.Context(), w.ID, l.job(), nil); !errors.Is(err, ErrStalled) || errors.Is(err, ErrCleanup) {
		t.Fatalf("stall did not cancel: %v", err)
	}
	l.checkClean(t)
}

func TestRunnerRejectsSourceAndReenrolls(t *testing.T) {
	l := newLab(t, nil)
	w := l.start(t, fakeTools{})
	stale := l.job()
	stale.ExpectedSHA256 = hashBytes([]byte("different mount"))
	if _, err := l.pool.Encode(t.Context(), w.ID, stale, nil); !errors.Is(err, ErrSource) {
		t.Fatalf("source mismatch: %v", err)
	}
	waitFor(t, func() bool { workers := l.pool.Workers(); return len(workers) == 1 && workers[0].Session != w.Session })
	job := l.job()
	job.Session = w.Session
	if _, err := l.pool.Encode(t.Context(), w.ID, job, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stale session accepted: %v", err)
	}
	l.checkClean(t)
}
