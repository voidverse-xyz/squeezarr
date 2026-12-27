package scheduler

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/store"
)

func TestSimulatedDeviceTrial(t *testing.T) {
	m := testMonitor(t, engine.Engine{})
	m.local.Slots = 1
	m.local.Capabilities = engine.Capabilities{Encoders: []string{"hevc_vaapi"}}
	for _, id := range []string{"first", "selected"} {
		m.local.Capabilities.Devices = append(m.local.Capabilities.Devices, media.Device{ID: id, Limit: 1, Formats: []media.Format{{Backend: "vaapi", Encoder: "hevc_vaapi", BitDepth: 8, PixelFormat: "yuv420p", Profile: "Main"}}})
	}
	source := store.Task{RootID: "library", Bytes: 1}
	req := TestRequest{WorkerID: "local", DeviceID: "selected"}
	o, ok := m.testOffer(source, req)
	if !ok || len(o.Devices) != 1 || o.Devices[0].ID != "selected" {
		t.Fatal(o)
	}
	req.DeviceID = "missing"
	if _, ok := m.testOffer(source, req); ok {
		t.Fatal("accepted different device")
	}
	req.WorkerID = "other"
	req.DeviceID = "selected"
	if _, ok := m.testOffer(source, req); ok {
		t.Fatal("accepted different worker")
	}
	original := 26
	a := media.Acceleration{Mode: "hardware", Codec: "hevc", BitDepth: 8, Quality: &media.EncoderQuality{VAAPIQP: &original}}
	p := media.Profile{ID: "test", Name: "Trial", Enabled: true, OutputMode: media.Adjacent, Suffix: ".test", Acceleration: &a}
	facts := media.Facts{Streams: []media.Stream{{Type: "video", Codec: "h264", PixelFormat: "yuv420p"}}}
	override := 27
	if applyOverride(&p, "hevc_vaapi", media.EncoderQuality{NVENCCQ: &override}) || !applyOverride(&p, "hevc_vaapi", media.EncoderQuality{VAAPIQP: &override}) {
		t.Fatal("invalid override policy")
	}
	plan, err := testPlan(p, "clip.mkv", facts, o, "selected")
	check(t, err)
	key, value := plan.QualitySetting()
	if key != "qp" || value != 27 || *a.Quality.VAAPIQP != 26 || plan.DeviceID != "selected" {
		t.Fatal(plan)
	}
}

func TestPausedTrial(t *testing.T) {
	if os.Getenv("SQUEEZARR_TEST_MEDIA") != "1" {
		t.Skip("requires isolated FFmpeg runtime")
	}
	ctx := t.Context()
	m := testMonitor(t, engine.Engine{})
	m.mode = config.Controlled
	m.retentionDays = 7
	m.local.Slots = 1
	caps, err := m.inspection.Preflight(ctx)
	check(t, err)
	m.local.Capabilities = caps
	name, before := synthetic(t, m)
	settings, err := m.DB.Settings(ctx)
	check(t, err)
	p := media.ProductionProfiles()[0]
	p.Enabled = false
	p.Flags = ""
	p.Verification = &media.Verification{MinSSIM: 0.8, MinSampleSSIM: 0.7}
	p.Acceleration = &media.Acceleration{Mode: "cpu", Codec: "hevc", BitDepth: 8}
	settings.Profiles = append(settings.Profiles, p)
	_, err = m.DB.SaveSettings(ctx, settings)
	check(t, err)
	scan(t, m)
	check(t, m.DB.SetPaused(ctx, true))
	page, err := m.DB.Files(ctx, store.Filter{})
	check(t, err)
	file := page.Items[0]
	crf := 21
	req := TestRequest{FileID: file.ID, Revision: file.Revision, ProfileID: p.ID, WorkerID: "local", Quality: &media.EncoderQuality{X265CRF: &crf}}
	id, err := m.TestEncode(ctx, req)
	check(t, err)
	if _, err := m.TestEncode(ctx, req); !errors.Is(err, store.ErrPending) {
		t.Fatal("concurrent test admitted", err)
	}
	task := <-m.manual
	var plan media.Plan
	check(t, json.Unmarshal([]byte(task.Plan), &plan))
	key, value := plan.QualitySetting()
	if task.ID != id || plan.OutputMode != media.Adjacent || key != "crf" || value != 21 {
		t.Fatal(plan)
	}
	check(t, m.process(ctx, task))
	check(t, m.DB.FinishTest(ctx, task))
	<-m.manualSlot
	details, err := m.DB.Details(ctx, file.ID)
	check(t, err)
	if details.Unsettled || len(details.Results) != 1 || details.Results[0].Status != "transcoded" || details.Results[0].Path == task.Path {
		t.Fatal(details)
	}
	after, err := os.ReadFile(name)
	check(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("trial changed original")
	}
	settings, err = m.DB.Settings(ctx)
	check(t, err)
	saved := settings.Profiles[len(settings.Profiles)-1]
	if saved.Enabled || saved.OutputMode != media.Overwrite || saved.Acceleration.Quality != nil {
		t.Fatal("modified installed policy")
	}
	if paused, err := m.DB.Paused(ctx); err != nil || !paused {
		t.Fatal("queue resumed", err)
	}
	attempts, err := m.DB.JobAttempts(ctx, id, store.Filter{})
	check(t, err)
	if len(attempts.Items) != 1 || attempts.Items[0].Verification == nil || len(attempts.Items[0].Verification.Samples) == 0 || attempts.Items[0].QualityValue != 21 {
		t.Fatal("missing verification or override history", attempts)
	}
	// Preserve the pre-existing probe until explicitly stopped. The adjacent
	// test can be installed only through a separate revision-bound command.
	result := details.Results[0]
	if result.CanReplace {
		t.Fatal("pending probe did not block replacement")
	}
	check(t, m.FileAction(ctx, file.ID, details.File.Revision, "stop"))
	details, err = m.DB.Details(ctx, file.ID)
	check(t, err)
	if !details.Results[0].CanReplace {
		t.Fatal("authorized comparison unavailable", details)
	}
	_, err = m.Replace(ctx, result.ID, file.ID, details.File.Revision)
	check(t, err)
	check(t, m.process(ctx, <-m.manual))
	<-m.manualSlot
	details, err = m.DB.Details(ctx, file.ID)
	check(t, err)
	if len(details.Results) != 2 || !details.Results[0].CanRollback {
		t.Fatal("replacement lost rollback", details)
	}
	check(t, m.Rollback(ctx, details.Results[0].ID, file.ID, details.File.Revision))
	restored, err := os.ReadFile(name)
	check(t, err)
	if !bytes.Equal(restored, before) {
		t.Fatal("rollback did not restore source")
	}
}
