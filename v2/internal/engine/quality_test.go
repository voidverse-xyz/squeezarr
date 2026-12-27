package engine

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"squeezarr/v2/internal/media"
)

func TestVisualFixtures(t *testing.T) {
	requireTools(t)
	e := Engine{}
	generate := func(filter string, crf string) *os.File {
		path := filepath.Join(t.TempDir(), "test.mkv")
		cmd := exec.CommandContext(t.Context(), "/usr/bin/ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i", filter, "-c:v", "libx264", "-threads", "1", "-crf", crf, "-pix_fmt", "yuv420p", path)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(err, string(b))
		}
		return openSource(t, path)
	}
	const pattern = "testsrc2=s=320x180:r=24000/1001:d=4"
	const black = "color=black:s=320x180:r=24000/1001:d=4"
	for _, tc := range []struct{ name, source, output, crf, want string }{
		{"detail", pattern, pattern, "19", ""},
		{"black", pattern, black, "20", "unexpected_black"},
		{"freeze", pattern, "smptebars=s=320x180:r=24000/1001:d=4", "20", "unexpected_freeze"},
		{"static", "smptebars=s=320x180:r=24000/1001:d=4", "smptebars=s=320x180:r=24000/1001:d=4", "20", ""},
		{"dark", black, black, "20", ""},
		{"fade", pattern + ",fade=out:24:72", pattern + ",fade=out:24:72", "22", ""},
		{"poor", pattern, pattern, "51", "quality_worst"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := generate(tc.source, "0"), generate(tc.output, tc.crf)
			before, after := decode(t, e, src), decode(t, e, dst)
			raw, err := os.ReadFile(src.Name())
			if err != nil {
				t.Fatal(err)
			}
			p := media.Plan{Args: []string{"-map", "0", "-c", "copy", "-c:v", "libx264"}, Verification: &media.Verification{MinSSIM: .94, MinSampleSSIM: .88}}
			result, err := e.CompareVideo(t.Context(), src, dst, p, before, after)
			t.Logf("mean %.5f worst %.5f samples %d reason %v", result.MeanSSIM, result.WorstSSIM, len(result.Samples), err)
			code, _ := media.RejectedBy(err)
			if code != tc.want || (err != nil) != (tc.want != "") || len(result.Samples) < 3 {
				t.Fatal(result, err)
			}
			if b, err := os.ReadFile(src.Name()); err != nil || !bytes.Equal(raw, b) {
				t.Fatal("original modified")
			}
		})
	}
}

func balancedSource(t *testing.T, e Engine, size string, variable bool) (*os.File, media.Facts) {
	t.Helper()
	dir := t.TempDir()
	name := filepath.Join(dir, "source.mkv")
	sub, meta, note := filepath.Join(dir, "caption.srt"), filepath.Join(dir, "chapters"), filepath.Join(dir, "note.ttf")
	for file, data := range map[string]string{sub: "1\n00:00:00,200 --> 00:00:01,500\nSynthetic subtitle\n\n", meta: ";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=1500\ntitle=Opening\n", note: "test attachment"} {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	filter := ""
	if variable {
		filter = ",select=not(eq(mod(n\\,5)\\,2))"
	}
	cmd := exec.CommandContext(t.Context(), "/usr/bin/ffmpeg", "-v", "error", "-nostdin",
		"-f", "lavfi", "-i", "testsrc2=size="+size+":rate=24000/1001:duration=3"+filter+",setparams=color_trc=bt709:color_primaries=bt709:colorspace=bt709",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=5.1:d=3", "-i", sub, "-i", meta,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-map_chapters", "3", "-c:v", "libx264", "-threads", "2", "-profile:v", "high",
		"-fps_mode:v", "passthrough", "-metadata:s:v", "title=Motion", "-metadata:s:v", "language=eng", "-disposition:v", "default", "-crf", "14", "-color_trc", "bt709", "-color_primaries", "bt709", "-colorspace", "bt709",
		"-c:a", "eac3", "-c:s", "copy", "-attach", note, "-metadata:s:t", "mimetype=application/x-truetype-font", name)
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(data))
	}
	src := openSource(t, name)
	before := decode(t, e, src)
	if len(before.Chapters) != 1 || len(before.Streams) != 4 || before.Streams[1].Channels != 6 || before.Streams[1].Codec != "eac3" {
		t.Fatal(before)
	}
	v := before.Streams[0]
	if v.Profile != "High" || v.Title != "Motion" || v.Language != "eng" || v.Disposition["default"] != 1 || v.TimelineHash == "" || variable && v.Frames != 58 || !variable && v.Frames != 72 {
		t.Fatal("unexpected H.264 source", v)
	}
	return src, before
}

// The CPU reference is independent of the opt-in physical VA-API trials.
func TestBalancedReference(t *testing.T) {
	requireTools(t)
	e := Engine{}
	src, before := balancedSource(t, e, "1920x1080", false)
	p := balancedProfile(t)
	original := fileDigest(t, src)
	t.Run("software", func(t *testing.T) {
		cpu := p
		cpu.Acceleration = &media.Acceleration{Mode: "cpu", Codec: "hevc", BitDepth: 8}
		f := media.Format{Encoder: "libx265", Backend: "cpu", BitDepth: 8, Profile: "Main", PixelFormat: "yuv420p"}
		checkBalanced(t, e, src, before, cpu, Capabilities{Encoders: []string{f.Encoder}, Software: []media.Format{f}})
	})
	if fileDigest(t, src) != original {
		t.Fatal("source changed")
	}
}

func TestAMDMatrix(t *testing.T) {
	if os.Getenv("SQUEEZARR_TEST_AMD") != "1" {
		t.Skip("requires physical AMD GPU")
	}
	requireTools(t)
	e := Engine{}
	caps, err := e.Preflight(t.Context())
	if err != nil || !caps.ValidEncoders() {
		t.Fatal(err, caps)
	}
	tested := false
	for _, d := range caps.Devices {
		if d.Vendor != "AMD" || d.Driver != "amdgpu" {
			continue
		}
		tested = true
		for _, size := range []string{"1920x1080", "854x478", "1280x720", "2560x1440", "3840x2160"} {
			t.Run(d.ID+"-"+size, func(t *testing.T) {
				src, before := balancedSource(t, e, size, size == "854x478" || size == "1280x720")
				original := fileDigest(t, src)
				for _, target := range []struct {
					codec string
					depth int
				}{{"hevc", 8}, {"hevc", 10}, {"h264", 8}} {
					for _, qp := range []int{26, 27} {
						t.Run(fmt.Sprintf("%s-%dbit-QP%d", target.codec, target.depth, qp), func(t *testing.T) {
							p := balancedProfile(t)
							if target.codec == "h264" {
								// Exercise the ordinary single-process encoder separately from the HEVC template.
								p = media.Profile{ID: "avc-check", Name: "AVC", Enabled: true, Priority: 5, OutputMode: media.Adjacent, Suffix: ".avc", OutputExtension: "mkv", RequireBT709: true, Verification: p.Verification}
							}
							p.Acceleration = &media.Acceleration{Codec: target.codec, Mode: "device", DeviceID: d.ID, WorkerID: "local", BitDepth: target.depth, Quality: &media.EncoderQuality{VAAPIQP: &qp}}
							checkBalanced(t, e, src, before, p, caps)
							if fileDigest(t, src) != original {
								t.Fatal("source changed")
							}
						})
					}
				}
			})
		}
	}
	if !tested {
		t.Fatal("missing physical AMD GPU")
	}
}

func checkBalanced(t *testing.T, e Engine, src *os.File, before media.Facts, p media.Profile, caps Capabilities) {
	t.Helper()
	base, err := media.BuildPlan(p, src.Name(), before)
	if err != nil {
		t.Fatal(err)
	}
	plan, ok := media.Resolve(base, "local", caps.Encoders, caps.Software, caps.Devices)
	if !ok || plan.DeviceID != p.Acceleration.DeviceID {
		t.Fatal("requested target unavailable")
	}
	out := newScratch(t)
	if err := e.Encode(t.Context(), src, out, Plan{DeviceID: plan.DeviceID, Flags: plan.Args, Format: plan.Format, MaxBytes: 64 << 20}, nil); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	candidate := openSource(t, out.Name())
	after := decode(t, e, candidate)
	if err := e.ValidateVideo(t.Context(), candidate, after); err != nil {
		t.Fatal(err)
	}
	if err := media.Verify(plan, before, after); err != nil {
		t.Fatal(err, before.Streams[0], after.Streams[0])
	}
	report, err := e.CompareVideo(t.Context(), src, candidate, plan, before, after)
	control, value := plan.QualitySetting()
	t.Logf("%s %s %.0f, bytes %d -> %d, SSIM %.5f worst %.5f", plan.Encoder, control, value, before.Bytes, after.Bytes, report.MeanSSIM, report.WorstSSIM)
	if err != nil {
		t.Fatal(err, report)
	}
	if plan.Encoder == "hevc_vaapi" {
		checkAMDRemuxes(t, e, candidate, after)
	}
}

func TestScoreWindows(t *testing.T) {
	p := scoreParser{duration: 7200}
	for i := 0; i < 7200; i++ {
		if err := p.line(fmt.Sprintf("frame:%d pts:%d pts_time:%d", i, i, i)); err != nil {
			t.Fatal(err)
		}
		score := "1"
		if i == 40 || i == 41 {
			score = "0.64"
		}
		if err := p.line("lavfi.ssim.All=" + score); err != nil {
			t.Fatal(err)
		}
	}
	samples := p.samples()
	if len(samples) != 20 || samples[0].TimeMS != 40000 || samples[0].SSIM != .64 || p.total/float64(p.frames) < .99 {
		t.Fatal(samples)
	}
	if p.line("frame:7200 pts:7200 pts_time:1e80") == nil {
		t.Fatal("unbounded timestamp")
	}
}

func TestComparisonDescriptors(t *testing.T) {
	src := openSource(t, newScratch(t).Name())
	dst := openSource(t, newScratch(t).Name())
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	for _, files := range [][]*os.File{{src, src, w}, {src, newScratch(t), w}, {src, dst, r}, {src, dst, dst}} {
		if validateComparison(files) == nil {
			t.Fatal("unsafe comparison handles")
		}
	}
	if err := validateComparison([]*os.File{src, dst, w}); err != nil {
		t.Fatal(err)
	}
}

func TestLocalizedFreeze(t *testing.T) {
	for _, static := range []bool{true, false} {
		var check visualCheck
		for n := 0; n < 14; n++ {
			for i := range check.current {
				check.current[i] = 100
			}
			if !static && n%2 == 1 || static && n >= 5 {
				// Only 64 of 2304 reference pixels change.
				for row := range 8 {
					for col := range 8 {
						check.current[row*2*thumbWidth+col] = 150
					}
				}
			}
			check.observe()
			check.previous = check.current
		}
		if check.frozen == static {
			t.Fatal("incorrect freeze decision", static)
		}
	}
}

func balancedProfile(t *testing.T) media.Profile {
	t.Helper()
	var p media.Profile
	for _, template := range media.Templates() {
		if template.ID == "balanced-hevc" {
			p = template
		}
	}
	p.Enabled = true
	return p
}
