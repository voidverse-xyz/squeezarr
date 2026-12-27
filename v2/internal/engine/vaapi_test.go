package engine

import (
	"bytes"
	"os"
	"slices"
	"testing"

	"squeezarr/v2/internal/media"
)

func TestAMDVerifiedRender(t *testing.T) {
	if os.Getenv("SQUEEZARR_TEST_AMD") != "1" {
		t.Skip("requires AMD render node")
	}
	e := Engine{}
	caps, err := e.Preflight(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, d := range caps.Devices {
		if d.Vendor == "AMD" && len(d.Formats) > 0 {
			id = d.ID
			break
		}
	}
	if id == "" {
		t.Fatal("no verified AMD device")
	}
	src := sampleMovie(t, e)
	original, err := os.ReadFile(src.Name())
	if err != nil {
		t.Fatal(err)
	}
	before := decode(t, e, src)
	for _, tc := range []struct{ encoder, format string }{
		{"h264_vaapi", "nv12"}, {"hevc_vaapi", "nv12"}, {"hevc_vaapi", "p010le"},
	} {
		t.Run(tc.encoder+"_"+tc.format, func(t *testing.T) {
			p := media.Builtins()[0]
			p.Flags = "-map 0 -c copy -c:v " + tc.encoder + " -pix_fmt:v " + tc.format + " -qp 24 -g:v 24"
			plan, err := media.BuildPlan(p, "fixture.mkv", before)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(plan.RequiredEncoders, []string{tc.encoder}) {
				t.Fatal(plan.RequiredEncoders)
			}
			output := newScratch(t)
			var last Progress
			if err := e.Encode(t.Context(), src, output, Plan{DeviceID: id, Flags: plan.Args, Format: plan.Format, MaxBytes: 4 << 20}, func(p Progress) { last = p }); err != nil {
				t.Fatal(err)
			}
			if err := output.Close(); err != nil {
				t.Fatal(err)
			}
			candidate := openSource(t, output.Name())
			after := decode(t, e, candidate)
			if err := e.ValidateVideo(t.Context(), candidate, after); err != nil {
				t.Fatal(err)
			}
			if tc.encoder == "hevc_vaapi" {
				checkAMDRemuxes(t, e, candidate, after)
			}
			if last.Frame != 75 || len(after.Streams) != 3 {
				t.Fatalf("frames %v, streams %v", last.Frame, len(after.Streams))
			}
			if err := media.Verify(plan, before, after); err != nil {
				t.Fatalf("verification %v; video before=%+v after=%+v", err, before.Streams[0], after.Streams[0])
			}
		})
	}
	b, err := os.ReadFile(src.Name())
	if err != nil || !bytes.Equal(original, b) {
		t.Fatal("source changed")
	}
}
