package media

import (
	"errors"
	"fmt"
	"math"
	"testing"
)

func testReports(t *testing.T) (Plan, Facts, Facts) {
	t.Helper()
	in, out := testFacts(t), testFacts(t)
	for _, f := range []*Facts{&in, &out} {
		if err := AttachPacketEvidence(f, testEvidence()); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := BuildPlan(ProductionProfiles()[0], "/data/movies/a.mkv", in)
	if err != nil {
		t.Fatal(err)
	}
	out.Bytes = in.Bytes / 2
	out.Codec = "hevc"
	out.BitDepth = 10
	out.Streams[0].Codec = "hevc"
	out.Streams[0].PixelFormat = "yuv420p10le"
	out.Streams[0].BitDepth = 10
	out.Streams[0].Evidence.Hash = "encoded"
	return plan, in, out
}

func TestVerifiedProductionEncode(t *testing.T) {
	plan, in, out := testReports(t)
	// A real Matroska remux can move a stream by less than a frame.
	out.DurationMS += 21
	out.Streams[0].Evidence.FirstPTS += 0.021
	out.Streams[0].Evidence.LastEnd += 0.021
	if err := Verify(plan, in, out); err != nil {
		t.Fatal(err)
	}
}

func TestUnsafeOutputsFailVerification(t *testing.T) {
	for _, tc := range []struct {
		label   string
		corrupt func(*Facts)
	}{
		{"empty output", func(f *Facts) { f.Bytes = 0 }},
		{"wrong muxer", func(f *Facts) { f.Container = "mov" }},
		{"wrong codec", func(f *Facts) { f.Streams[0].Codec = "h264" }},
		{"wrong depth", func(f *Facts) { f.Streams[0].BitDepth = 8 }},
		{"wrong pixel format", func(f *Facts) { f.Streams[0].PixelFormat = "yuv444p10le" }},
		{"lost color", func(f *Facts) { f.Streams[0].Transfer = "" }},
		{"wrong resolution", func(f *Facts) { f.Streams[0].Width = 1280 }},
		{"lost chapter", func(f *Facts) { f.Chapters = nil }},
		{"lost forced flag", func(f *Facts) { f.Streams[2].Disposition["forced"] = 0 }},
		{"duration mismatch", func(f *Facts) { f.DurationMS -= 501 }},
		{"unknown duration", func(f *Facts) { f.DurationMS = 0 }},
		{"unchanged header with missing frames", func(f *Facts) { f.Streams[0].Frames -= 2 }},
		{"empty audio", func(f *Facts) { f.Streams[1].Frames = 0 }},
		{"lost audio channels", func(f *Facts) { f.Streams[1].Channels = 1 }},
		{"missing subtitles", func(f *Facts) { f.Streams = f.Streams[:2] }},
		{"changed language", func(f *Facts) { f.Streams[2].Language = "eng" }},
		{"changed subtitle data", func(f *Facts) { f.Streams[2].Evidence.Hash = "corrupt" }},
		{"changed audio data", func(f *Facts) { f.Streams[1].Evidence.Hash = "corrupt" }},
		{"empty copy report", func(f *Facts) { f.Streams[1].Evidence = nil }},
		{"missing video timing", func(f *Facts) { f.Streams[0].Evidence.TimingKnown = false }},
		{"large internal gap", func(f *Facts) { f.Streams[0].Evidence.MaxGap = 1.5 }},
		{"missing packet", func(f *Facts) { f.Streams[0].Evidence.Packets-- }},
		{"early last frame with stretched duration", func(f *Facts) { f.Streams[0].Evidence.LastPTS = 7 }},
		{"truncated tail", func(f *Facts) { f.Streams[0].Evidence.LastPTS = 7; f.Streams[0].Evidence.LastEnd = 7.1 }},
		{"invalid timestamp", func(f *Facts) { f.Streams[0].Evidence.LastEnd = math.Inf(1) }},
	} {
		t.Run(tc.label, func(t *testing.T) {
			plan, in, out := testReports(t)
			tc.corrupt(&out)
			err := Verify(plan, in, out)
			if _, rejected := RejectedBy(err); err == nil || rejected {
				t.Fatalf("unsafe output got result %v", err)
			}
		})
	}
}

func TestHardwareChromaLayout(t *testing.T) {
	p, in, out := testReports(t)
	p.Args = []string{"-map", "0", "-c", "copy", "-c:v", "hevc_nvenc", "-pix_fmt", "p010le"}
	if err := Verify(p, in, out); err != nil {
		t.Fatal(err)
	}
	out.Streams[0].PixelFormat = "yuv422p10le"
	if err := Verify(p, in, out); err == nil {
		t.Error("accepted a changed chroma subsampling format")
	}
}

func TestStreamDurationFallbackAndTrackMetadata(t *testing.T) {
	p, in, out := testReports(t)
	in.Streams[0].DurationMS = 10_000
	if err := Verify(p, in, out); err != nil {
		t.Fatalf("valid packet span rejected: %v", err)
	}
	out.Streams[0].DurationMS = 8500
	if err := Verify(p, in, out); err == nil {
		t.Error("conflicting duration accepted")
	}
	out.Streams[0].DurationMS = 0
	for _, change := range []func(*Stream){
		func(s *Stream) { s.SampleAspect = "16:15" },
		func(s *Stream) { s.ColorRange = "pc" },
		func(s *Stream) { s.Title = "commentary" },
	} {
		before := in.Streams[0]
		change(&in.Streams[0])
		if err := Verify(p, in, out); err == nil {
			t.Error("lost track metadata")
		}
		in.Streams[0] = before
	}
	font := Stream{Index: 4, Type: "attachment", Codec: "ttf", DataHash: "sample", AttachmentName: "caption.ttf", MIMEType: "font/ttf"}
	in.Streams = append(in.Streams, font)
	out.Streams = append(out.Streams, font)
	if err := Verify(p, in, out); err != nil {
		t.Fatal(err)
	}
	out.Streams[3].AttachmentName = ""
	if err := Verify(p, in, out); err == nil {
		t.Error("lost attachment identity")
	}
}

func TestImplicitVideoConversionsAndSideData(t *testing.T) {
	p, in, out := testReports(t)
	p.Args = []string{"-map", "0", "-c", "copy", "-c:v", "libx265"}
	p.RequireSDRH264 = false
	in.Streams[0].PixelFormat, in.Streams[0].BitDepth = "yuv420p12le", 12
	if err := Verify(p, in, out); err == nil {
		t.Error("accepted implicit reduction in color depth")
	}
	in.Streams[0].PixelFormat, in.Streams[0].BitDepth = "yuv420p10le", 10
	if err := Verify(p, in, out); err != nil {
		t.Fatal(err)
	}
	rotation := func(degrees string) Stream {
		facts, err := ParseProbe([]byte(`{"streams":[{"codec_type":"video","side_data_list":[{"side_data_type":"Display Matrix","rotation":` + degrees + `}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return facts.Streams[0]
	}
	before, after := rotation("90"), rotation("180")
	in.Streams[0].SideData, in.Streams[0].SideDataHash = before.SideData, before.SideDataHash
	out.Streams[0].SideData, out.Streams[0].SideDataHash = after.SideData, after.SideDataHash
	if err := Verify(p, in, out); err == nil {
		t.Error("accepted a changed display rotation")
	}
}

func TestChangedSourceCannotPassOriginalPlan(t *testing.T) {
	plan, in, out := testReports(t)
	in.Streams[0].Transfer = "smpte2084"
	out.Streams[0].Transfer = "smpte2084"
	if err := Verify(plan, in, out); err == nil {
		t.Fatal("strict SDR policy lost after dispatch")
	}
}

func TestExplicitFrameRateCoverage(t *testing.T) {
	p, in, out := testReports(t)
	p.Args = append(p.Args, "-r", "30")
	out.Streams[0].FrameRate = 30
	out.Streams[0].Frames = 300
	if err := Verify(p, in, out); err != nil {
		t.Fatal(err)
	}
	out.Streams[0].Frames = 280
	if err := Verify(p, in, out); err == nil {
		t.Error("missed dropped frames during rate conversion")
	}
}

func TestRejectionFiltersAndExactSavings(t *testing.T) {
	first := func(plan Plan, in, out Facts, want string) {
		t.Helper()
		err := CheckSavings(plan, in, out)
		if want == "" {
			if err != nil {
				t.Errorf("unexpected rejection: %v", err)
			}
			return
		}
		if reason, ok := RejectedBy(fmt.Errorf("policy: %w", err)); !ok || reason != want {
			t.Errorf("got %v, want rejection %q", err, want)
		}
	}
	in := Facts{Bytes: 1000, Digest: "identical"}
	out := in
	first(Plan{Filters: []string{AcceptMinimalSize, SameFile}}, in, out, AcceptMinimalSize)
	first(Plan{Filters: []string{SameFile, AcceptMinimalSize}}, in, out, SameFile)
	out.Digest = "other"
	first(Plan{Filters: []string{SameFile}}, in, out, "")
	out.Digest = ""
	if err := CheckSavings(Plan{Filters: []string{SameFile}}, in, out); err == nil {
		t.Fatal("missing digest accepted")
	}
	out.Bytes = 1500
	first(Plan{}, in, out, "")
	first(Plan{Filters: []string{AcceptMinimalSize}}, in, out, AcceptMinimalSize)
	first(Plan{MinSavingsBytes: 500, MinSavingsPercent: 25}, in, Facts{Bytes: 501}, "min_savings")
	first(Plan{MinSavingsBytes: 500, MinSavingsPercent: 25}, in, Facts{Bytes: 500}, "")
	in.Bytes = 9000000000000000000
	out.Bytes = 8887500000000000000
	first(Plan{MinSavingsPercent: 1.25}, in, out, "")
	out.Bytes++
	first(Plan{MinSavingsPercent: 1.25}, in, out, "min_savings")
	if _, ok := RejectedBy(errors.New(AcceptMinimalSize)); ok {
		t.Fatal("message text mistaken for rejection")
	}
}

func TestRejectWrongHEVCProfile(t *testing.T) {
	plan, in, out := testReports(t)
	plan.Acceleration = &Acceleration{Mode: "hardware", Codec: "hevc", BitDepth: 10}
	out.Streams[0].Profile = "Main"
	if code, _ := RejectedBy(Verify(plan, in, out)); code != "wrong_hevc_profile" {
		t.Fatal(code)
	}
	out.Streams[0].Profile = "Main 10"
	if err := Verify(plan, in, out); err != nil {
		t.Fatal(err)
	}
}
