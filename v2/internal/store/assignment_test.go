package store

import (
	"encoding/json"
	"fmt"
	"testing"

	"squeezarr/v2/internal/media"
)

// Synthetic capability reports, not hardware probes.
func simulatedOffer(worker, encoder string, depth int) Offer {
	format := media.Format{Encoder: encoder, Backend: media.Backend(encoder), BitDepth: depth, Profile: "Main", PixelFormat: "yuv420p"}
	if depth == 10 {
		format.Profile, format.PixelFormat = "Main 10", "yuv420p10le"
	}
	o := Offer{WorkerID: worker, Session: "generation", Roots: []string{"movies"}, Encoders: []string{encoder}, MaxSourceBytes: 10}
	if format.Backend == "cpu" {
		o.Software = []media.Format{format}
	} else {
		o.Devices = []media.Device{{ID: "gpu0", Vendor: worker, Limit: 1, Formats: []media.Format{format}}}
	}
	return o
}

func universalCandidate(t *testing.T, mode string) Candidate {
	t.Helper()
	p := media.Profile{ID: "universal", Name: "Universal", Enabled: true, OutputMode: media.Adjacent, Suffix: ".converted", Acceleration: &media.Acceleration{Mode: mode, Codec: "hevc", BitDepth: 10}}
	facts := media.Facts{Streams: []media.Stream{{Type: "video", Codec: "h264", PixelFormat: "yuv420p"}}}
	plan, err := media.BuildPlan(p, "clip.mkv", facts)
	require(t, err)
	c := Candidate{Plan: plan}
	if media.HasFallback(p) {
		alt, err := media.BuildFallbackPlan(p, "clip.mkv", facts)
		require(t, err)
		c.Fallback = &alt
	}
	return c
}

func TestSimulatedMixedEncoderPool(t *testing.T) {
	ctx := t.Context()
	db := setup(t)
	seed(t, db, 1)
	probe, err := db.Claim(ctx, Probe, "local")
	require(t, err)
	candidate := universalCandidate(t, "preferred")
	require(t, db.CompleteProbe(ctx, *probe, media.Facts{}, 1, []Candidate{candidate}, ""))
	cpu := simulatedOffer("cpu", "libx265", 10)
	amd := simulatedOffer("amd", "hevc_vaapi", 8)
	intel := simulatedOffer("intel", "hevc_qsv", 10)
	nvidia := simulatedOffer("nvidia", "hevc_nvenc", 10)
	nvidia.Roots = []string{"tv"}
	task, err := db.ClaimEncode(ctx, cpu, amd, nvidia, intel)
	require(t, err)
	if task == nil || task.WorkerID != "intel" || task.WorkerSession != intel.Session || task.DeviceID != "gpu0" || task.Fallback {
		t.Fatalf("unexpected assignment %+v", task)
	}
	var selected media.Plan
	require(t, json.Unmarshal([]byte(task.Plan), &selected))
	if selected.Encoder != "hevc_qsv" || !media.SameSelection(candidate.Plan, selected, task.WorkerID) {
		t.Fatal(selected)
	}
	require(t, db.Release(ctx, *task, "admission_changed"))
	_, err = db.RegisterWorker(ctx, "intel", "Intel", "simulated")
	require(t, err)
	require(t, db.PauseWorker(ctx, "intel", true))
	nvidia.Roots = []string{"movies"}
	next, err := db.ClaimEncode(ctx, cpu, amd, intel, nvidia)
	require(t, err)
	if next == nil || next.WorkerID != "nvidia" || next.Fallback {
		t.Fatal(next)
	}
	require(t, db.Release(ctx, *next, "admission_changed"))
	fallback, err := db.ClaimEncode(ctx, cpu, amd, intel)
	require(t, err)
	if fallback == nil || fallback.WorkerID != "cpu" || !fallback.Fallback || fallback.DeviceID != "" {
		t.Fatal(fallback)
	}
	attempts, err := db.JobAttempts(ctx, task.ID, Filter{})
	require(t, err)
	if attempts.Total != 3 {
		t.Fatal(attempts)
	}
	for i, encoder := range []string{"libx265", "hevc_nvenc", "hevc_qsv"} {
		a := attempts.Items[i]
		if a.Encoder != encoder || a.Backend != media.Backend(encoder) || a.Fallback != (i == 0) || (a.GPUID == "gpu0") != (i > 0) {
			t.Fatal(a)
		}
	}
	details, err := db.Details(ctx, task.FileID)
	require(t, err)
	if len(details.Attempts) < 3 || details.Attempts[0] != attempts.Items[0] {
		t.Fatal(details.Attempts)
	}
}

func TestHardwareOnlyQueuePagesAndLatePause(t *testing.T) {
	ctx := t.Context()
	db := setup(t)
	seed(t, db, 1)
	probe, err := db.Claim(ctx, Probe, "local")
	require(t, err)
	gpu := universalCandidate(t, "hardware")
	plans := make([]Candidate, assignmentPage)
	for i := range plans {
		plans[i] = gpu
		plans[i].Plan.ProfileID = fmt.Sprintf("gpu-%d", i)
	}
	plans = append(plans, universalCandidate(t, "cpu"))
	require(t, db.CompleteProbe(ctx, *probe, media.Facts{}, 1, plans, ""))
	cpu := simulatedOffer("cpu", "libx265", 10)
	amd := simulatedOffer("amd", "hevc_vaapi", 8)
	task, err := db.ClaimEncode(ctx, cpu, amd)
	require(t, err)
	if task == nil || task.ProfileID != "universal" || task.Fallback {
		t.Fatal(task)
	}
	require(t, db.Reject(ctx, *task, "min_savings", 1))
	if task, err = db.ClaimEncode(ctx, cpu, amd); err != nil || task != nil {
		t.Fatal("hardware-only job downgraded", task, err)
	}
	amd = simulatedOffer("amd", "hevc_vaapi", 10)
	choice, _, err := db.nextAssignment(ctx, []Offer{amd}, &queuePosition{priority: -1})
	require(t, err)
	if choice == nil {
		t.Fatal("missing verified hardware assignment")
	}
	require(t, db.SetPaused(ctx, true))
	if task, err = db.claim(ctx, Transcode, choice.worker, choice); err != nil || task != nil {
		t.Fatal("late pause bypassed", task, err)
	}
	require(t, db.SetPaused(ctx, false))
	task, err = db.ClaimEncode(ctx, amd)
	require(t, err)
	if task == nil || task.Attempts != 1 || task.DeviceID != "gpu0" || task.ProfileID != "gpu-0" {
		t.Fatal(task)
	}
}
