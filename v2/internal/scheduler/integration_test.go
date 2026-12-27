package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

func synthetic(t *testing.T, m *Monitor) (string, []byte) {
	t.Helper()
	dir := filepath.Join(m.Roots[0].Path, "movies")
	check(t, os.Mkdir(dir, 0700))
	name := filepath.Join(dir, "synthetic.mkv")
	subs := filepath.Join(t.TempDir(), "sample.srt")
	check(t, os.WriteFile(subs, []byte("1\n00:00:00,200 --> 00:00:01,500\nTest caption\n\n"), 0600))
	cmd := exec.CommandContext(t.Context(), "/usr/bin/ffmpeg", "-nostdin", "-v", "error", "-f", "srt", "-i", subs,
		"-f", "lavfi", "-i", "testsrc2=size=256x144:rate=25:duration=3,setparams=color_trc=bt709:color_primaries=bt709:colorspace=bt709",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo:d=3",
		"-map", "1:v", "-map", "2:a", "-map", "0:s", "-c:v", "libx264", "-threads", "1", "-crf", "0",
		"-color_trc", "bt709", "-pix_fmt", "yuv420p", "-c:a", "flac", "-c:s", "copy", name)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v %s", err, out)
	}
	data, err := os.ReadFile(name)
	check(t, err)
	return name, data
}

func TestRealProcessing(t *testing.T) {
	if os.Getenv("SQUEEZARR_TEST_MEDIA") != "1" {
		t.Skip("opt in inside isolated FFmpeg image")
	}
	for _, scenario := range []string{"adjacent", "auto", "preferred", "rollback", "replace", "rejection", "retained", "low_quality", "missing_proof", "geometry"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			m := testMonitor(t, engine.Engine{})
			base := os.Getenv("SQUEEZARR_TEST_SMB_DIR")
			if base != "" {
				useSMB(t, m, base)
			}
			name, before := synthetic(t, m)
			if base != "" {
				time.Sleep(1500 * time.Millisecond)
			}
			m.mode = config.Controlled
			policy := media.ProductionProfiles()[0]
			offer := store.Offer{MaxSourceBytes: maxSourceSize, WorkerID: "local", Roots: []string{"library"}, Encoders: []string{"libx265"}, Overwrite: true}
			if scenario == "auto" || scenario == "preferred" {
				policy.Flags = ""
				policy.Acceleration = &media.Acceleration{Mode: scenario, Codec: "hevc", BitDepth: 10}
				// Only expose verified CPU formats even on a GPU test host.
				caps, err := m.inspection.Preflight(ctx)
				check(t, err)
				offer.Software, offer.Encoders = caps.Software, caps.Encoders
			}
			switch scenario {
			case "adjacent", "auto", "preferred":
				policy.OutputMode = media.Adjacent
				policy.Suffix = ".smaller"
				m.mode = config.Adjacent
			case "rollback":
				m.retentionDays = 7
				policy.Verification = &media.Verification{MinSSIM: .8, MinSampleSSIM: .7}
			case "low_quality", "missing_proof", "geometry":
				policy.Verification = &media.Verification{MinSSIM: 1}
				if scenario != "low_quality" {
					m.inspection = &invalidCandidate{t: t, scenario: scenario}
				}
			case "rejection", "retained":
				policy.DeleteOnReject = scenario == "rejection"
				policy.Rules.MinSavingsBytes = 1 << 30
			}
			settings, err := m.DB.Settings(ctx)
			check(t, err)
			settings.Profiles[0].Enabled = false
			settings.Profiles = append(settings.Profiles, policy)
			_, err = m.DB.SaveSettings(ctx, settings)
			check(t, err)
			scan(t, m)
			work(t, m, store.Probe)
			page, err := m.DB.Files(ctx, store.Filter{})
			check(t, err)
			if page.Total != 1 || page.Items[0].Status != "queued" {
				t.Fatal(page)
			}
			task, err := m.DB.ClaimEncode(ctx, offer)
			check(t, err)
			if task == nil {
				t.Fatal("strict encode missing")
			}
			if task.Fallback != (scenario == "preferred") || task.DeviceID != "" {
				t.Fatal("unexpected CPU selection", task)
			}
			if err := m.execute(ctx, *task); err != nil {
				t.Fatalf("encode: %v", err)
			}
			details, err := m.DB.Details(ctx, task.FileID)
			check(t, err)
			if details.Unsettled || len(details.Results) != 1 {
				t.Fatal(details)
			}
			result := details.Results[0]
			after, err := os.ReadFile(name)
			check(t, err)
			totals, err := m.DB.Totals(ctx)
			check(t, err)
			switch scenario {
			case "adjacent", "auto", "preferred":
				if result.Status != "transcoded" || !bytes.Equal(after, before) || totals.Adjacent != result.OutputBytes {
					t.Fatal(details, totals)
				}
				scan(t, m)
				again, err := m.DB.Totals(ctx)
				check(t, err)
				if again.Counts["total"] != 1 {
					t.Fatal("generated output was scanned")
				}
				m.mode = config.Controlled
				check(t, m.DB.SetPaused(ctx, true))
				details, err = m.DB.Details(ctx, task.FileID)
				check(t, err)
				if !details.Results[0].CanReplace {
					t.Fatal("verified result not eligible")
				}
				if _, err := m.Replace(ctx, result.ID, task.FileID, details.File.Revision-1); !errors.Is(err, store.ErrConflict) {
					t.Fatal("stale manual replacement accepted", err)
				}
				id, err := m.Replace(ctx, result.ID, task.FileID, details.File.Revision)
				check(t, err)
				if err := m.DB.SetPaused(ctx, false); !errors.Is(err, store.ErrPending) {
					t.Fatal("resumed during replacement", err)
				}
				request := <-m.manual
				if id != request.ID {
					t.Fatal("wrong replacement")
				}
				var selected media.Plan
				check(t, json.Unmarshal([]byte(request.Plan), &selected))
				if selected.Encoder != "libx265" || selected.Fallback != task.Fallback || selected.OutputMode != media.Overwrite {
					t.Fatal("replacement lost the verified attempt plan", selected)
				}
				check(t, m.process(ctx, request))
				details, err = m.DB.Details(ctx, task.FileID)
				check(t, err)
				if len(details.Results) != 2 || details.File.Status != "replaced" {
					t.Fatal("manual replacement failed", details)
				}
				installed, err := os.ReadFile(name)
				check(t, err)
				kept, err := os.ReadFile(filepath.Join(m.Roots[0].Path, result.Path))
				check(t, err)
				if !bytes.Equal(kept, installed) || bytes.Equal(installed, before) {
					t.Fatal("installed wrong file")
				}
			case "low_quality", "missing_proof", "geometry":
				expected := map[string]string{"geometry": "frame_geometry", "low_quality": "quality_mean", "missing_proof": "quality_unavailable"}
				if result.Status != "rejected" || result.Reason != expected[scenario] || result.Path != "" || result.OutputBytes == 0 || !bytes.Equal(before, after) {
					t.Fatal(result)
				}
				entries, err := os.ReadDir(filepath.Dir(name))
				check(t, err)
				if len(entries) != 1 {
					t.Fatal("unexpected backup or partial output", entries)
				}
				attempts, err := m.DB.JobAttempts(ctx, task.ID, store.Filter{})
				check(t, err)
				if len(attempts.Items) != 1 || attempts.Items[0].Reason != expected[scenario] {
					t.Fatal(attempts)
				}
				if scenario == "low_quality" && (attempts.Items[0].Verification == nil || len(attempts.Items[0].Verification.Samples) == 0) {
					t.Fatal("missing quality evidence")
				}
			case "rejection", "retained":
				if scenario == "retained" {
					if result.Path != "movies/synthetic.rejected.mkv" {
						t.Fatal("rejection not retained", result.Path)
					}
					if _, err := os.Stat(filepath.Join(m.Roots[0].Path, result.Path)); err != nil {
						t.Fatal(err)
					}
					scan(t, m)
					again, err := m.DB.Totals(ctx)
					check(t, err)
					if again.Counts["total"] != 1 {
						t.Fatal("rescanned retained rejection")
					}
				} else if result.Path != "" {
					t.Fatal("unwanted retained output")
				}
				if result.Status != "rejected" || !bytes.Equal(after, before) || result.Reason != "min_savings" {
					t.Fatal(details)
				}
			default:
				if result.Status != "replaced" || len(after) >= len(before) || details.File.Codec != "hevc" {
					t.Fatal(details)
				}
				if scenario == "rollback" {
					if !result.CanRollback || totals.Saved != 0 || totals.Retained != int64(len(before)) {
						t.Fatal(totals)
					}
					check(t, m.DB.SetPaused(ctx, true))
					if err := m.Rollback(ctx, result.ID, task.FileID, details.File.Revision-1); !errors.Is(err, store.ErrConflict) {
						t.Fatal("stale rollback", err)
					}
					check(t, m.Rollback(ctx, result.ID, task.FileID, details.File.Revision))
					restored, err := os.ReadFile(name)
					check(t, err)
					if !bytes.Equal(restored, before) {
						t.Fatal("rollback did not restore original bytes")
					}
					details, err = m.DB.Details(ctx, task.FileID)
					check(t, err)
					if details.Results[0].ReversedAt == 0 || details.File.Status != "stopped" {
						t.Fatal(details)
					}
				} else {
					if totals.Retained != 0 || totals.Saved != int64(len(before)-len(after)) || result.CanRollback {
						t.Fatal(totals)
					}
					entries, err := os.ReadDir(filepath.Dir(name))
					check(t, err)
					if len(entries) != 1 {
						t.Fatal("unsettled artifacts", entries)
					}
				}
			}
		})
	}
}

func useSMB(t *testing.T, m *Monitor, base string) {
	t.Helper()
	if ok, err := publication.OnSMB(base); err != nil || !ok {
		t.Fatal("expected an SMB test mount", err)
	}
	dir, err := os.MkdirTemp(base, "scheduler-")
	check(t, err)
	t.Cleanup(func() { check(t, os.RemoveAll(dir)) })
	m.Roots[0].Path = dir
	check(t, os.WriteFile(filepath.Join(dir, storage.MarkerName), []byte(m.Roots[0].Marker), 0600))
}

// Fault injection at the monitor after an otherwise valid encode.
type invalidCandidate struct {
	engine.Engine
	t        *testing.T
	scenario string
}

func (i *invalidCandidate) ValidateVideo(ctx context.Context, f *os.File, facts media.Facts) error {
	if i.scenario == "geometry" && facts.Codec == "hevc" {
		return media.RejectReason("frame_geometry")
	}
	return i.Engine.ValidateVideo(ctx, f, facts)
}

func (i *invalidCandidate) CompareVideo(context.Context, *os.File, *os.File, media.Plan, media.Facts, media.Facts) (media.QualityReport, error) {
	if i.scenario == "geometry" {
		i.t.Fatal("invalid geometry reached quality comparison")
	}
	return media.QualityReport{}, nil
}
