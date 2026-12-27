package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/store"
)

// Block exactly one boundary of a real local transcode. The scheduler must
// revoke the durable lease and cancel the execution context in either order.
type gatedInspector struct {
	engine.Engine
	boundary    string
	inspections int
	entered     chan struct{}
}

func (g *gatedInspector) wait(ctx context.Context) error {
	close(g.entered)
	<-ctx.Done()
	return ctx.Err()
}

func (g *gatedInspector) Probe(ctx context.Context, file *os.File, deep bool) (json.RawMessage, error) {
	if deep {
		g.inspections++
		if g.inspections == 1 && g.boundary == "inspecting" || g.inspections == 2 && g.boundary == "verifying" {
			return nil, g.wait(ctx)
		}
	}
	return g.Engine.Probe(ctx, file, deep)
}

func (g *gatedInspector) Encode(ctx context.Context, src, dst *os.File, plan engine.Plan, progress func(engine.Progress)) error {
	if g.boundary == "encoding" {
		return g.wait(ctx)
	}
	return g.Engine.Encode(ctx, src, dst, plan, progress)
}

func (g *gatedInspector) CompareVideo(ctx context.Context, src, dst *os.File, p media.Plan, before, after media.Facts) (media.QualityReport, error) {
	if g.boundary == "quality" {
		return media.QualityReport{}, g.wait(ctx)
	}
	return g.Engine.CompareVideo(ctx, src, dst, p, before, after)
}

func TestStopDuringRealPublicationPipeline(t *testing.T) {
	if os.Getenv("SQUEEZARR_TEST_MEDIA") != "1" {
		t.Skip("opt in inside isolated FFmpeg image")
	}
	for _, stage := range []string{"inspecting", "encoding", "verifying", "quality"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			tools := &gatedInspector{boundary: stage, entered: make(chan struct{})}
			m := testMonitor(t, tools)
			m.mode = config.Controlled
			name, original := synthetic(t, m)
			settings, err := m.DB.Settings(ctx)
			check(t, err)
			settings.Profiles[0].Enabled = false
			settings.Profiles = append(settings.Profiles, media.ProductionProfiles()[0])
			_, err = m.DB.SaveSettings(ctx, settings)
			check(t, err)
			scan(t, m)
			work(t, m, store.Probe)
			task, err := m.DB.Claim(ctx, store.Transcode, "local")
			check(t, err)
			if task == nil {
				t.Fatal("missing strict encode")
			}
			done := make(chan error, 1)
			go func() { done <- m.process(ctx, *task) }()
			select {
			case <-tools.entered:
			case err := <-done:
				t.Fatal("pipeline stopped before boundary", err)
			case <-ctx.Done():
				t.Fatal("timed out reaching boundary")
			}
			job, err := m.DB.Job(ctx, task.ID)
			check(t, err)
			if job.Stage != stage {
				t.Fatal("wrong stage", job.Stage)
			}
			current, err := m.DB.Details(ctx, task.FileID)
			check(t, err)
			if current.Unsettled != (stage == "verifying" || stage == "quality") {
				t.Fatal("unexpected stage ownership")
			}
			check(t, m.FileAction(ctx, task.FileID, current.File.Revision, "stop"))
			select {
			case err := <-done:
				check(t, err)
			case <-ctx.Done():
				t.Fatal("stop did not reach the active inspector")
			}
			details, err := m.DB.Details(ctx, task.FileID)
			check(t, err)
			if details.Unsettled || details.File.Status != "stopped" || len(details.Results) != 0 {
				t.Fatal("stop left an active journal or a result", details.File)
			}
			if err := m.DB.Current(ctx, *task); !errors.Is(err, store.ErrStale) {
				t.Fatal("stale owner survived stop", err)
			}
			job, err = m.DB.Job(ctx, task.ID)
			check(t, err)
			if job.Status != "cancelled" || job.Stage != "" {
				t.Fatal("job still active", job.Status)
			}
			entries, err := os.ReadDir(filepath.Dir(name))
			check(t, err)
			data, err := os.ReadFile(name)
			check(t, err)
			if !bytes.Equal(data, original) || len(entries) != 1 {
				t.Fatal("stop changed original or leaked stage")
			}
			scratch, err := os.ReadDir(m.scratch)
			check(t, err)
			if len(scratch) != 0 {
				t.Fatal("stop left scratch behind")
			}
		})
	}
}

func TestRealBadMediaIsolatedFromHealthyProbe(t *testing.T) {
	if os.Getenv("SQUEEZARR_TEST_MEDIA") != "1" {
		t.Skip("opt in inside isolated FFmpeg image")
	}
	m := testMonitor(t, engine.Engine{})
	healthy, original := synthetic(t, m)
	broken := filepath.Join(filepath.Dir(healthy), "damaged.mkv")
	check(t, os.WriteFile(broken, []byte("truncated media payload"), 0600))
	scan(t, m)
	work(t, m, store.Probe)
	work(t, m, store.Probe)
	totals, err := m.DB.Totals(t.Context())
	check(t, err)
	if totals.Counts["failed"] != 1 || totals.Counts["queued"] != 1 {
		t.Fatal("probe failure crossed file boundary", totals)
	}
	data, err := os.ReadFile(healthy)
	check(t, err)
	if !bytes.Equal(data, original) {
		t.Fatal("healthy file changed")
	}
}
