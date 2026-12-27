package media

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
)

func TestBalancedPolicy(t *testing.T) {
	var p Profile
	for _, v := range Templates() {
		if v.ID == "balanced-hevc" {
			p = v
		}
	}
	if p.Enabled || p.OutputMode != Overwrite || !p.DeleteOnReject || p.Rules.MinSavingsPercent != 25 || p.Acceleration.Mode != "hardware" || p.Acceleration.BitDepth != 8 || p.Verification == nil {
		t.Fatal(p)
	}
	p.Enabled = true
	f := testFacts(t)
	if Match(p, "movie.mkv", f).Matched {
		t.Fatal("ambiguous color")
	}
	f.Streams[0].Space = "bt709"
	f.Streams[0].Primaries = "bt709"
	for _, color := range []string{"smpte2084", "arib-std-b67", "unknown", ""} {
		f.Streams[0].Transfer = color
		if Match(p, "movie.mkv", f).Matched {
			t.Fatal(color)
		}
	}
	f.Streams[0].Transfer = "bt709"
	for _, side := range []string{"DOVI configuration record", "Mastering display metadata", "HDR10+"} {
		f.Streams[0].SideData = []string{side}
		if Match(p, "movie.mkv", f).Matched {
			t.Fatal(side)
		}
	}
	f.Streams[0].SideData = nil
	for _, codec := range []string{"hevc", "av1"} {
		f.Streams[0].Codec = codec
		if Match(p, "movie.mkv", f).Matched {
			t.Fatal(codec)
		}
	}
	f.Streams[0].Codec = "h264"
	base, err := BuildPlan(p, "movie.mkv", f)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := Resolve(base, "node", []string{"libx265"}, nil, nil); ok {
		t.Fatal("silent fallback")
	}
	if CheckSavings(base, Facts{Bytes: 100}, Facts{Bytes: 75}) != nil || CheckSavings(base, Facts{Bytes: 100}, Facts{Bytes: 76}) == nil {
		t.Fatal("25% gate")
	}
	for _, qp := range []int{26, 27} {
		if qp == 27 {
			base.Acceleration.Quality.VAAPIQP = &qp
		}
		gpu := Device{ID: "gpu", Limit: 1, Formats: []Format{{Encoder: "hevc_vaapi", Backend: "vaapi", BitDepth: 8, Profile: "Main", PixelFormat: "yuv420p"}}}
		selected, ok := Resolve(base, "amd", []string{"hevc_vaapi"}, nil, []Device{gpu})
		key, value := selected.QualitySetting()
		if !ok || key != "qp" || value != float64(qp) || !SameSelection(base, selected, "amd") || ValidateArgs(selected.Args) != nil {
			t.Fatal(selected)
		}
		flags, hw, err := EncoderArgs(selected.Args)
		if err != nil || !hw || !slices.Contains(flags, "format=nv12,hwupload") {
			t.Fatal(flags, err)
		}
		selected.Args = append(selected.Args, "-crf", "22")
		if SameSelection(base, selected, "amd") {
			t.Fatal("modified flags accepted")
		}
	}
}

func TestQualityOptions(t *testing.T) {
	for _, name := range []string{"hevc_vaapi", "hevc_nvenc", "hevc_qsv", "libx264", "libx265"} {
		for _, n := range []int{-1, 0, 1, 27, 51, 52} {
			a := Acceleration{Mode: "auto", Codec: Codec(name), BitDepth: 8, Quality: &EncoderQuality{}}
			q := a.Quality
			switch name {
			case "hevc_vaapi":
				q.VAAPIQP = &n
			case "hevc_nvenc":
				q.NVENCCQ = &n
			case "hevc_qsv":
				q.QSVQuality = &n
			case "libx264":
				q.X264CRF = &n
			case "libx265":
				q.X265CRF = &n
			}
			ok := n <= 51 && (n > 0 || n == 0 && Backend(name) == "cpu")
			if a.validQuality() != ok {
				t.Fatal(name, n)
			}
			if !ok {
				continue
			}
			p := Plan{Args: a.args(name)}
			if _, value := p.QualitySetting(); value != float64(n) {
				t.Fatal(name, p.Args)
			}
		}
	}
	legacy := Acceleration{Codec: "hevc", BitDepth: 10, Mode: "hardware"}
	raw, _ := json.Marshal(legacy)
	if strings.Contains(string(raw), "quality") || !slices.Equal(legacy.args("hevc_vaapi"), strings.Fields("-map 0 -c copy -c:v hevc_vaapi -pix_fmt:v yuv420p10le -qp 24")) {
		t.Fatal("legacy behavior changed")
	}
}

func TestIndependentQualityGates(t *testing.T) {
	v := &Verification{MinSSIM: .94, MinSampleSSIM: .88}
	for _, tc := range []struct {
		mean, worst float64
		want        string
	}{{.98, .87, "quality_worst"}, {.93, .91, "quality_mean"}, {.94, .88, ""}, {math.NaN(), .9, "quality_unavailable"}} {
		r := QualityReport{MeanSSIM: tc.mean, WorstSSIM: tc.worst, Samples: []QualitySample{{Frames: 20, SSIM: tc.worst}}}
		if reason, _ := RejectedBy(r.Check(v)); reason != tc.want {
			t.Fatal(reason)
		}
	}
	if (QualityReport{}).Check(v) == nil {
		t.Fatal("missing evidence")
	}
}
