package media

import (
	"slices"
	"strings"
	"testing"
)

func TestVAAPIArgs(t *testing.T) {
	for _, tt := range []struct{ raw, want string }{
		{"-c:v hevc_vaapi -qp 24 -pix_fmt p010le", "-c:v hevc_vaapi -qp 24 -filter:v format=p010le,hwupload"},
		{"-c:v:0 h264_vaapi -pix_fmt:v:0 nv12 -c:a aac", "-c:v:0 h264_vaapi -c:a aac -filter:v:0 format=nv12,hwupload"},
		{"-c:v hevc_vaapi -pix_fmt:v yuv420p10le -profile:v main10", "-c:v hevc_vaapi -profile:v main10 -filter:v format=p010le,hwupload"},
		{"-c:v h264_vaapi", "-c:v h264_vaapi -filter:v format=nv12,hwupload"},
	} {
		raw := strings.Fields(tt.raw)
		args, hw, err := EncoderArgs(raw)
		if err != nil || !hw || strings.Join(args, " ") != tt.want || strings.Join(raw, " ") != tt.raw {
			t.Errorf("%s: %v %v", tt.raw, args, err)
		}
	}
	sw := strings.Fields("-map 0 -c copy -c:v libx265 -crf 21")
	if args, hw, err := EncoderArgs(sw); err != nil || hw || !slices.Equal(args, sw) {
		t.Fatal("software plan changed")
	}
	for _, raw := range []string{
		"-c:v h264_vaapi -pix_fmt p010le", "-c:v hevc_vaapi -pix_fmt yuv444p", "-c:v hevc_vaapi -profile:v main10",
		"-c:v hevc_vaapi -preset fast", "-c:v hevc_vaapi -crf 25", "-c:v hevc_vaapi -qp 52",
		"-c:v hevc_vaapi -c:v:0 copy", "-c:v:0 hevc_vaapi -c:v:1 h264_vaapi",
		"-c:v hevc_vaapi -vf hwupload", "-c:v hevc_vaapi -vaapi_device /dev/dri/card0",
		"-c:v hevc_vaapi -init_hw_device vaapi", "-c:v hevc_vaapi -filter:v format=nv12,hwupload",
	} {
		if _, _, err := EncoderArgs(strings.Fields(raw)); err == nil {
			t.Errorf("unsafe or incompatible flags: %s", raw)
		}
	}
}

func TestAMDTemplate(t *testing.T) {
	templates := Templates()
	p := templates[len(templates)-1]
	if p.Enabled || p.IsDefault || p.FallbackFlags != "" || !p.RequireSDRH264 || p.OutputMode != Adjacent || p.DeleteOnReject {
		t.Fatal("GPU template must be opt-in and preserve originals")
	}
	p.Enabled = true
	plan, err := BuildPlan(p, "/data/movies/video.mkv", testFacts(t))
	if err != nil || plan.Encoder != "hevc_vaapi" || plan.Suffix == "" || plan.Fallback {
		t.Fatalf("invalid AMD template %+v %v", plan, err)
	}
}

func TestVAAPIFallback(t *testing.T) {
	p := Builtins()[0]
	p.Flags = "-c:v hevc_vaapi -qp 24 -pix_fmt:v p010le"
	p.FallbackFlags = "-c:v libx265 -pix_fmt:v yuv420p10le -crf 22"
	f := testFacts(t)
	primary, err := BuildPlan(p, "video.mkv", f)
	if err != nil || primary.Encoder != "hevc_vaapi" {
		t.Fatal(primary, err)
	}
	alt, err := BuildFallbackPlan(p, "video.mkv", f)
	if err != nil || !alt.Fallback || alt.Encoder != "libx265" {
		t.Fatal(alt, err)
	}
	p.FallbackFlags = "-c:v libx265 -pix_fmt:v yuv420p"
	if _, err := BuildPlan(p, "video.mkv", f); err == nil {
		t.Fatal("fallback changed bit depth")
	}
}
