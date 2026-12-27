package engine

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if IsLauncher() {
		os.Exit(Launch())
	}
	os.Exit(m.Run())
}

func requireTools(t *testing.T) {
	t.Helper()
	if os.Getenv("SQUEEZARR_TEST_MEDIA") != "1" {
		t.Skip("set SQUEEZARR_TEST_MEDIA=1 in the non-root runtime image to run media tests")
	}
}

func TestPreflight(t *testing.T) {
	requireTools(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	caps, err := (Engine{}).Preflight(ctx)
	t.Logf("preflight %+v", caps)
	if err != nil {
		t.Fatal(err)
	}
	for _, codec := range []string{"libx265", "libx264", "aac", "libopus", "flac", "libsvtav1"} {
		if !slices.Contains(caps.Encoders, codec) {
			t.Errorf("missing %s", codec)
		}
	}
	if caps.LandlockABI < 3 || caps.FFprobeVersion == "" || caps.FFmpegVersion == "" {
		t.Fatal("missing host evidence")
	}
	if !caps.ValidEncoders() || (os.Getenv("SQUEEZARR_TEST_AMD") == "1" && !caps.HasGPU()) {
		t.Fatal("missing encoder policy")
	}
	if len(discover()) == 0 && caps.HardwareStatus != HardwareBlocked {
		t.Fatal("GPU advertised without a render node")
	}
}

func TestHardwareAccessBlocked(t *testing.T) {
	caps := Capabilities{HardwareStatus: HardwareBlocked, Encoders: []string{"libx265", "aac"}}
	if !caps.ValidEncoders() {
		t.Fatal("valid software capability rejected")
	}
	for _, encoder := range []string{"h264_qsv", "hevc_qsv", "av1_qsv", "h264_nvenc", "hevc_nvenc", "av1_nvenc"} {
		caps.Encoders = []string{"libx265", encoder}
		if caps.ValidEncoders() {
			t.Errorf("accepted unsupported encoder %s", encoder)
		}
		// A second video track cannot bypass the gate. The invalid plan
		// must fail before validating handles or invoking a process.
		plan := Plan{Format: "matroska", MaxBytes: 1024, Flags: []string{
			"-map", "0", "-c", "copy", "-c:v:0", "libx265", "-c:v:1", encoder, "-b:v:1", "8M",
		}}
		err := (Engine{}).Encode(t.Context(), nil, nil, plan, nil)
		if !errors.Is(err, ErrInvalidPlan) {
			t.Errorf("direct %s attempt: %v", encoder, err)
		}
	}
}

func TestCancellationBeforeStart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := (Engine{}).Probe(ctx, nil, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
