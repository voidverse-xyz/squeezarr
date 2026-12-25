package media

import (
	"slices"
	"strings"
	"testing"
)

func TestProductionPlan(t *testing.T) {
	f := testFacts(t)
	for i, p := range ProductionProfiles() {
		directory := []string{"movies", "tv"}[i]
		crf := []string{"20", "22"}[i]
		plan, err := BuildPlan(p, "/data/"+directory+"/feature.mkv", f)
		if err != nil {
			t.Fatal(err)
		}
		want := "-map 0 -c copy -c:v libx265 -crf " + crf + " -preset slow -pix_fmt yuv420p10le -threads 2"
		if strings.Join(plan.Args, " ") != want || plan.Format != "matroska" || plan.Extension != "mkv" || plan.Encoder != "libx265" ||
			!plan.RequireSDRH264 || !plan.DeleteOnReject || plan.OutputMode != Overwrite || !slices.Equal(plan.Filters, []string{AcceptMinimalSize}) {
			t.Errorf("incorrect policy: %+v", plan)
		}
		p.Filters[0] = SameFile
		if plan.Filters[0] != AcceptMinimalSize {
			t.Fatal("profile edit changed plan")
		}
		if _, err := BuildPlan(p, "/data/"+directory+"/feature.mp4", f); err == nil {
			t.Error("profile mismatch was bypassed")
		}
		if _, err := BuildFallbackPlan(p, "/data/"+directory+"/feature.mkv", f); err == nil {
			t.Error("unrequested hardware fallback")
		}
	}
}

func TestBuiltinsAndCustomDefaultsPreserveTracks(t *testing.T) {
	f := testFacts(t)
	presets := Builtins()
	for i, p := range presets {
		p.Enabled = true
		plan, err := BuildPlan(p, "feature.mkv", f)
		if err != nil {
			t.Fatal(err)
		}
		if plan.OutputMode != Adjacent || plan.Suffix == "" {
			t.Errorf("invalid destination: %+v", plan)
		}
		tracks, err := expectedTracks(plan.Args, f.Streams)
		if err != nil {
			t.Fatal(err)
		}
		if tracks[0].encoder != []string{"libx265", "libsvtav1", "libx265"}[i] ||
			tracks[1].encoder != []string{"aac", "libopus", "flac"}[i] || tracks[2].encoder != "copy" {
			t.Errorf("incorrect stream plan: %+v", tracks)
		}
	}
	p := presets[0]
	p.Flags = "-c:v libx264 -crf 18"
	plan, err := BuildPlan(p, "feature.mkv", f)
	if err != nil || strings.Join(plan.Args, " ") != "-map 0 -c copy -c:v libx264 -crf 18" {
		t.Errorf("missing explicit stream mapping: %+v, %v", plan, err)
	}
	p.Suffix = ""
	if _, err = BuildPlan(p, "feature.MKV", f); err == nil {
		t.Error("accepted adjacent output resolving to the source")
	}
}

func TestExplicitHardwareFallback(t *testing.T) {
	p := Builtins()[0]
	p.Flags = "-map 0 -c copy -c:v hevc_nvenc -preset p5 -qp 23 -pix_fmt p010le"
	p.FallbackFlags = "-map 0 -c copy -c:v libx265 -crf 22 -preset slow -pix_fmt yuv420p10le"
	f := testFacts(t)
	primary, err := BuildPlan(p, "a.mkv", f)
	if err != nil || primary.Encoder != "hevc_nvenc" || primary.Fallback {
		t.Fatalf("bad hardware plan: %+v %v", primary, err)
	}
	fallback, err := BuildFallbackPlan(p, "a.mkv", f)
	if err != nil || fallback.Encoder != "libx265" || !fallback.Fallback {
		t.Fatalf("bad fallback plan: %+v %v", fallback, err)
	}
	p.FallbackFlags = "-c:v libx264"
	if _, err := BuildFallbackPlan(p, "a.mkv", f); err == nil {
		t.Error("fallback changed codec")
	}
	p.FallbackFlags = "-c:v libx265 -pix_fmt yuv420p"
	if _, err := BuildFallbackPlan(p, "a.mkv", f); err == nil {
		t.Error("fallback silently downgraded color depth")
	}
}

func TestPreviewRejectsIncompatibleFallbackBeforeDispatch(t *testing.T) {
	p := Builtins()[0]
	p.Flags = "-map 0 -c copy -c:v hevc_qsv -b:v 8M -pix_fmt p010le"
	p.FallbackFlags = "-map 0:v -c copy -c:v libx265 -crf 22 -pix_fmt yuv420p10le"
	matcher, err := Compile([]Profile{p})
	if err != nil {
		t.Fatal(err)
	}
	f := testFacts(t)
	if d := matcher.Preview("a.mkv", f)[0]; d.Matched || !slices.Equal(d.Reasons, []string{"incompatible_fallback"}) {
		t.Fatalf("fallback drops audio and subtitles: %+v", d)
	}
	for _, build := range []func(Profile, string, Facts) (Plan, error){BuildPlan, BuildFallbackPlan} {
		if _, err := build(p, "a.mkv", f); err != errIncompatibleFallback {
			t.Errorf("planner disagrees with preview: %v", err)
		}
	}
	// The very same compiled mapping preserves every track of a silent video.
	f.Streams = f.Streams[:1]
	if d := matcher.Preview("b.mkv", f)[0]; !d.Matched {
		t.Errorf("compatible fallback rejected: %+v", d)
	}
	if _, err := BuildFallbackPlan(p, "b.mkv", f); err != nil {
		t.Fatal(err)
	}
}

func TestIncompatibleFallbackCannotResolveOverwriteConflict(t *testing.T) {
	p := ProductionProfiles()[0]
	other := p
	other.ID = "other"
	other.FallbackFlags = "-c:v libx264"
	decisions := Preview([]Profile{p, other}, "/data/movies/a.mkv", testFacts(t))
	for i, reason := range []string{"overwrite_conflict", "incompatible_fallback"} {
		if d := decisions[i]; d.Matched || !slices.Equal(d.Reasons, []string{reason}) {
			t.Errorf("unsafe overwrite decision: %+v", d)
		}
	}
}

func TestAllRequiredEncoders(t *testing.T) {
	p := Builtins()[0]
	for flags, want := range map[string][]string{
		p.Flags:                                {"libx265", "aac"},
		"":                                     {},
		"-c copy -c:a libopus":                 {"libopus"},
		"-c:v libx264 -c:v:0 libx264 -c:a aac": {"libx264", "aac"},
	} {
		p.Flags = flags
		plan, err := BuildPlan(p, "feature.mkv", testFacts(t))
		if err != nil || plan.RequiredEncoders == nil || !slices.Equal(plan.RequiredEncoders, want) {
			t.Errorf("flags %q: encoders %v, want %v, error %v", flags, plan.RequiredEncoders, want, err)
		}
	}
}

func TestStreamMappingRequiresOneOutputPerTrack(t *testing.T) {
	f := testFacts(t)
	p := Builtins()[0]
	p.Flags = "-map 0:a? -map 0:v:0 -map 0:s? -c copy -c:v:0 libx265"
	plan, err := BuildPlan(p, "a.mkv", f)
	if err != nil {
		t.Fatal(err)
	}
	tracks, err := expectedTracks(plan.Args, f.Streams)
	if err != nil {
		t.Fatal(err)
	}
	if tracks[0].input.Type != "audio" || tracks[1].encoder != "libx265" || tracks[2].input.Type != "subtitle" {
		t.Errorf("wrong output track order: %+v", tracks)
	}
	for _, flags := range []string{
		"-map 0:v -map 0:a -c copy",
		"-map 0 -map 0:s -c copy",
		"-map 0 -map 0:a:99 -c copy",
		"-map 0 -c copy -ac 2",
		"-map 0 -c copy -pix_fmt yuv420p10le",
		"-map 0 -c copy -c:v:1 libx265",
	} {
		p.Flags = flags
		if _, err := BuildPlan(p, "feature.mkv", f); err == nil {
			t.Errorf("accepted incomplete or incompatible plan %q", flags)
		}
	}
}

func TestValidateArgs(t *testing.T) {
	for _, flags := range []string{
		"-map 0 -c:v:0 libx265 -pix_fmt yuv420p10le -c:a copy -threads 2",
		"-c:v libx264 -preset veryfast -crf 20.5 -g 48 -level:v 4.1 -profile:v high -r 24000/1001 -movflags +faststart",
		"-map 0:v -map 0:a? -map 0:s? -c copy -c:v libx265 -x265-params lossless=1",
		"-c:a aac -b:a 192k -ac 2 -ar 48000 -channel_layout stereo",
		"-c:v libsvtav1 -svtav1-params lp=2:enable-overlays=0 -preset 6",
		"-c:v libx265 -x265-params aq-mode=2:aq-strength=1.3:bframes=4",
	} {
		if err := ValidateArgs(strings.Fields(flags)); err != nil {
			t.Errorf("rejected safe options %q: %v", flags, err)
		}
	}
	for _, flags := range []string{
		"ffmpeg -c:v libx265", "foo.mkv", "-f mp4", "-i input", "-filter_complex null",
		"-y", "-nostdin", "-map 1", "-map -0:s", "-map 0:a:99999", "-map 0:s? ../path",
		"-map 0 out.mkv -c copy", "-c:v", "-c:v:a libx265", "-c:s libx265",
		"-c:v http:example", "-c:a:0 file:audio", "-c:\x00v copy", "-threads -1", "-threads 512",
		"-preset -i", "-movflags file:foo", "-r 1/0", "-r 1/2/tmp", "-crf 12 -qp 1", "-crf 100",
		"-x265-params csv=foo", "-x264-params stats=report", "-svtav1-params lp=2:lp=4",
		"-x265-params lossless=1:analysis-save=data", "-x265-params lossless=1:stats=s",
		"-map 0 -c:v libx264 -c:v libx265", "-crf NaN", "-vsync auto -fps_mode cfr",
		"-c:v libx265 -c copy", "-crf:v 24 -qp:v:0 21", "-r 1/123456789",
		"-c:v libx264 -x265-params lossless=1",
		"-map 0 -map 0:a?", "-map 0:v -map 0:v:0", "-qp 1.2",
		"-c:v libx265 -x265-params lp=3", "-c:v libsvtav1 -svtav1-params pools=1",
		"-threads 1\x00", strings.Repeat("-map 0 ", 31),
	} {
		if err := ValidateArgs(strings.Fields(flags)); err == nil {
			t.Errorf("unsafe flags accepted: %q", flags)
		}
	}
	if ValidateArgs([]string{"-c:v", "libx265 -i input"}) == nil {
		t.Error("embedded option accepted")
	}
	if ValidateArgs([]string{"-map", "0", "-c:v", "libx265", ""}) == nil {
		t.Error("empty token accepted")
	}
}

func FuzzValidateArgs(f *testing.F) {
	for _, flags := range []string{Builtins()[0].Flags, ProductionProfiles()[0].Flags, "-map 0 -i unknown", "-x265-params csv=path"} {
		f.Add(flags)
	}
	f.Fuzz(func(t *testing.T, flags string) {
		if err := validateFlags(flags); err != nil {
			return
		}
		for _, arg := range strings.Fields(flags) {
			if strings.ContainsAny(arg, "/\\\x00") && frameRate(arg) == 0 {
				t.Fatalf("accepted unexpected path token %q", arg)
			}
		}
	})
}

func TestMuxerAllowlist(t *testing.T) {
	for ext, want := range map[string]string{".MKV": "matroska", "webm": "webm", "ts": "mpegts", "m2ts": "mpegts", "wmv": "asf", "mov": "mov", "avi": "avi", "flv": "flv", "mp4": "mp4"} {
		if got, err := Muxer(ext); err != nil || got != want {
			t.Errorf("%s got %s, %v", ext, got, err)
		}
	}
	for _, ext := range []string{"", "..mkv", "mkv ", "./mkv", "hls", "tee", "concat", "image2"} {
		if _, err := Muxer(ext); err == nil {
			t.Errorf("accepted dangerous output %q", ext)
		}
	}
}
