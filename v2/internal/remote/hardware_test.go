package remote

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"

	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
)

type simulatedGPU struct{ fakeTools }

func (simulatedGPU) Preflight(context.Context) (engine.Capabilities, error) {
	f := media.Format{Encoder: "hevc_qsv", Backend: "qsv", PixelFormat: "yuv420p10le", Profile: "Main 10", BitDepth: 10}
	return engine.Capabilities{
		FFmpegVersion: "fixture", FFprobeVersion: "fixture", LandlockABI: 5, HardwareStatus: engine.HardwareVerified,
		Encoders: []string{"hevc_qsv"}, Devices: []media.Device{{ID: "drm-0000:03:00.0", Vendor: "Intel", Driver: "xe", Limit: 1, Formats: []media.Format{f}}},
	}, nil
}

func TestSimulatedGPUAssignment(t *testing.T) {
	l := newLab(t, nil)
	l.cfg.Slots = 2
	finish := make(chan struct{})
	w := l.start(t, simulatedGPU{fakeTools{encode: func(ctx context.Context, _ *os.File, dst *os.File, p engine.Plan, _ func(engine.Progress)) error {
		if p.DeviceID != "drm-0000:03:00.0" {
			return engine.ErrInvalidPlan
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-finish:
		}
		_, err := io.WriteString(dst, testOutput)
		return err
	}}})
	job := l.job()
	job.Plan.DeviceID = w.Capabilities.Devices[0].ID
	job.Plan.Args = append([]string{"-map", "0", "-c", "copy"}, media.VideoFlags("hevc_qsv", 10)...)
	job.Plan.Encoder = "hevc_qsv"
	for _, id := range []string{"", "/dev/dri/renderD128", "drm-0000:04:00.0"} {
		bad := job
		bad.Plan.DeviceID = id
		if len(l.pool.Eligible(job.RootID, bad.Plan)) != 0 {
			t.Fatal("accepted invalid or missing device", id)
		}
	}
	incompatible := job
	incompatible.Plan.Args = append([]string{"-map", "0", "-c", "copy"}, media.VideoFlags("hevc_qsv", 8)...)
	if _, err := l.pool.Encode(t.Context(), w.ID, incompatible, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatal("untested depth accepted", err)
	}
	type response struct {
		out Output
		err error
	}
	done := make(chan response, 1)
	go func() { out, err := l.pool.Encode(t.Context(), w.ID, job, nil); done <- response{out, err} }()
	waitFor(t, func() bool {
		workers := l.pool.Workers()
		return len(workers) == 1 && workers[0].Sessions[job.Plan.DeviceID] == 1
	})
	close(finish)
	reply := <-done
	if reply.err != nil {
		t.Fatal(reply.err)
	}
	out := reply.out
	if l.pool.Workers()[0].Sessions[job.Plan.DeviceID] != 0 {
		t.Fatal("transfer counted as encode")
	}
	if len(l.pool.Eligible(job.RootID, job.Plan)) != 0 {
		t.Fatal("reserved device offered twice")
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if len(l.pool.Eligible(job.RootID, job.Plan)) != 1 {
		t.Fatal("device reservation leaked")
	}
	l.checkClean(t)
}

func TestTelemetryScope(t *testing.T) {
	caps, _ := (simulatedGPU{}).Preflight(t.Context())
	id := caps.Devices[0].ID
	percent := 101.0
	m := Metrics{Telemetry: []media.Telemetry{{ID: id, GPUPercent: &percent}}}
	if m.validTelemetry(caps.Devices) {
		t.Fatal("invalid load")
	}
	percent = 0
	if !m.validTelemetry(caps.Devices) {
		t.Fatal("zero reading rejected")
	}
	m.Telemetry[0].ID = "other"
	if m.validTelemetry(caps.Devices) {
		t.Fatal("unregistered device")
	}
}
