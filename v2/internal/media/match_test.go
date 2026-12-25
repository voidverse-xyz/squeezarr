package media

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

func TestProfileDefaultsIndependent(t *testing.T) {
	profiles := Builtins()
	if len(profiles) != 3 || !profiles[0].Enabled || profiles[1].Enabled || profiles[2].Enabled {
		t.Fatalf("incorrect baseline: %+v", profiles)
	}
	for _, p := range profiles {
		if p.OutputMode != Adjacent || p.Filters == nil || p.FileExtensions == nil || !p.IsDefault {
			t.Errorf("unexpected built-in: %+v", p)
		}
		if err := ValidateProfile(p); err != nil {
			t.Errorf("%s: %v", p.ID, err)
		}
	}
	profiles[0].Filters[0] = "custom"
	if Builtins()[0].Filters[0] != AcceptMinimalSize {
		t.Fatal("built-in mutation leaked")
	}
}

func TestRulesRoundTrip(t *testing.T) {
	yes := true
	p := ProductionProfiles()[0]
	p.Rules = Rules{
		ExcludePattern: "/extras/", Containers: []string{"matroska"}, VideoCodecs: []string{"h264"},
		ExcludeVideoCodecs: []string{"hevc", "av1"}, Colors: []string{"sdr"}, BitDepths: []int{8},
		AudioCodecs: []string{"aac"}, Languages: []string{"eng"}, SubtitleLanguages: []string{"spa"},
		MinWidth: 1000, MaxHeight: 1080, MinBytes: 1<<53 + 1, MaxBytes: 1 << 54,
		MinSavingsBytes: 12345, MinSavingsPercent: 1.25,
		HasSubtitles: &yes, ForcedSubtitles: &yes, AllowUnknown: true,
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var restored Profile
	if err = json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored, p) {
		t.Fatalf("round trip lost fields: %s", raw)
	}
	if !Match(restored, "/data/movies/title.mkv", testFacts(t)).Matched {
		t.Errorf("restored rules did not match")
	}
}

func TestPreviewRulesAndPriority(t *testing.T) {
	f := testFacts(t)
	profiles := Builtins()
	profiles[0].Priority = 30
	profiles[1].Enabled = true
	profiles[2].Priority = 30
	profiles[2].CreatedAt = 1
	profiles[2].Enabled = true
	profiles = append(profiles, ProductionProfiles()...)
	got := Preview(profiles, "/data/tv/show.mkv", f)
	var ids []string
	for _, d := range got {
		ids = append(ids, d.ProfileID)
		if d.Matched != (len(d.Reasons) == 0) || d.Reasons == nil {
			t.Fatalf("invalid decision: %+v", d)
		}
	}
	want := []string{"movies-sdr-h264", "tv-sdr-h264", "default-av1", "default-hevc", "default-hevc-lossless"}
	if !slices.Equal(ids, want) || !slices.Equal(got[0].Reasons, []string{"path"}) || !got[1].Matched {
		t.Errorf("wrong sort order or reasons: %+v", got)
	}
	// Multiple matching adjacent profiles are valid. A second overwrite must
	// prevent either competing plan from taking ownership of this source.
	conflict := profiles[4]
	conflict.ID = "second"
	got = Preview(append(profiles, conflict), "/data/tv/show.mkv", f)
	for i, d := range got {
		if i == 1 || i == 2 {
			if d.Matched || !slices.Equal(d.Reasons, []string{"overwrite_conflict"}) {
				t.Errorf("unsafe conflict: %+v", d)
			}
		} else if i > 2 && !d.Matched {
			t.Errorf("adjacent incorrectly blocked: %+v", d)
		}
	}
}

func TestMatchingReasons(t *testing.T) {
	p := ProductionProfiles()[0]
	name := "/data/movies/a.mkv"
	f := testFacts(t)
	if !Match(p, name, f).Matched {
		t.Fatal("reference input does not match")
	}
	p.Enabled = false
	if !slices.Equal(Match(p, name, f).Reasons, []string{"disabled"}) {
		t.Fatal("missing disabled reason")
	}
	p.Enabled = true
	p.Rules.ExcludePattern = "/movies/"
	if !slices.Equal(Match(p, name, f).Reasons, []string{"excluded_path"}) {
		t.Fatal("missing path exclusion")
	}
	p.Rules = Rules{ExcludeVideoCodecs: []string{"H264"}}
	if !slices.Equal(Match(p, name, f).Reasons, []string{"excluded_codec"}) {
		t.Fatal("missing codec exclusion")
	}
	no := false
	p.Rules = Rules{
		Containers: []string{"avi"}, VideoCodecs: []string{"hevc"}, Colors: []string{"hdr"}, BitDepths: []int{10},
		MinWidth: 1921, MaxHeight: 1079, MaxBytes: 1 << 53, MaxDurationMS: 9999, MinBitrate: 4000001,
		AudioCodecs: []string{"flac"}, Languages: []string{"spa"}, SubtitleLanguages: []string{"eng"},
		ForcedSubtitles: &no,
	}
	got := Match(p, "/data/tv/a.mp4", f)
	want := []string{"extension", "path", "container", "video_codec", "color", "bit_depth", "width", "height", "size", "duration", "bitrate", "audio_codec", "language", "subtitle_language", "subtitle_forced"}
	if got.Matched || !slices.Equal(got.Reasons, want) {
		t.Errorf("missing reasons: %+v", got)
	}
}

func TestUnknownMetadataIsExplicit(t *testing.T) {
	f := testFacts(t)
	f.Bitrate = 0
	f.Streams[1].Language = "und"
	p := Builtins()[0]
	p.Rules = Rules{MinBitrate: 1000, Languages: []string{"eng"}}
	if got := Match(p, "a.mkv", f); got.Matched || !slices.Equal(got.Reasons, []string{"bitrate", "language", "unknown_metadata"}) {
		t.Fatalf("unexpected reasons: %+v", got)
	}
	p.Rules.AllowUnknown = true
	if !Match(p, "a.mkv", f).Matched {
		t.Errorf("optional unknown did not match")
	}
	p.Rules.Containers = []string{"matroska"}
	f.Container = ""
	if Match(p, "a.mkv", f).Matched {
		t.Errorf("critical unknown bypassed")
	}
	f.Container = "matroska"
	f.Streams = f.Streams[:1]
	if Match(p, "a.mkv", f).Matched {
		t.Errorf("missing audio confused with unknown language")
	}
}

func TestMalformedProfilesFailClosed(t *testing.T) {
	for _, mutate := range []func(*Profile){
		func(p *Profile) { p.Name = " " },
		func(p *Profile) { p.ID = "../foo" },
		func(p *Profile) { p.Priority = -1 },
		func(p *Profile) { p.Priority = 1000 },
		func(p *Profile) { p.Prefix = "/absolute" },
		func(p *Profile) { p.Suffix = "../sibling" },
		func(p *Profile) { p.Suffix = "a\\b" },
		func(p *Profile) { p.OutputExtension = ".mkv/other" },
		func(p *Profile) { p.OutputExtension = "m3u8" },
		func(p *Profile) { p.OutputMode = "unsafe" },
		func(p *Profile) { p.FileExtensions = []string{"mkv", ""} },
		func(p *Profile) { p.MatchPattern = "(?=unsupported)" },
		func(p *Profile) { p.Rules.ExcludePattern = "[" },
		func(p *Profile) { p.Rules.VideoCodecs = []string{"h264", ""} },
		func(p *Profile) { p.Rules.MinHeight = 1080; p.Rules.MaxHeight = 720 },
		func(p *Profile) { p.Rules.MinBytes = -1 },
		func(p *Profile) { p.Rules.MinSavingsPercent = 101 },
		func(p *Profile) { p.Filters = []string{"unrecognized"} },
		func(p *Profile) { p.Filters = []string{SameFile, SameFile} },
		func(p *Profile) { p.FallbackFlags = "-i input" },
	} {
		p := ProductionProfiles()[0]
		mutate(&p)
		if ValidateProfile(p) == nil || Match(p, "/data/movies/a.mkv", testFacts(t)).Matched {
			t.Errorf("accepted invalid profile: %+v", p)
		}
	}
	p := ProductionProfiles()[0]
	if _, err := Compile([]Profile{p, p}); err == nil {
		t.Errorf("duplicate profile IDs accepted")
	}
}

func TestPreviewUsesTheSameTrackAndOutputRulesAsDispatch(t *testing.T) {
	f := testFacts(t)
	for _, flags := range []string{"-map 0:v -c:v libx265", "-movflags +faststart -c:v libx264", "-map 0 -c copy -pix_fmt yuv420p10le"} {
		p := Builtins()[0]
		p.Flags = flags
		d := Preview([]Profile{p}, "feature.mkv", f)[0]
		if _, err := BuildPlan(p, "feature.mkv", f); err == nil || d.Matched || !slices.Equal(d.Reasons, []string{"invalid_profile"}) {
			t.Errorf("unsafe plan %q previewed as %+v, plan error %v", flags, d, err)
		}
	}
}
