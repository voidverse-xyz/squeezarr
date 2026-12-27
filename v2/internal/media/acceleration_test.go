package media

import (
	"slices"
	"strings"
	"testing"
)

func TestUniversalProfileModes(t *testing.T) {
	p := Builtins()[0]
	p.Flags = ""
	gpu := Format{Encoder: "hevc_qsv", Backend: "qsv", BitDepth: 10, Profile: "Main 10", PixelFormat: "yuv420p10le"}
	cpu := gpu
	cpu.Encoder, cpu.Backend = "libx265", "cpu"
	device := Device{ID: "drm-0000:00:02.0", Vendor: "Intel", Formats: []Format{gpu}, Limit: 1}
	encoders := []string{gpu.Encoder, cpu.Encoder}
	for _, mode := range []string{"auto", "preferred", "hardware", "cpu", "backend", "device"} {
		t.Run(mode, func(t *testing.T) {
			a := &Acceleration{Mode: mode, Codec: "hevc", BitDepth: 10}
			if mode == "device" {
				a.WorkerID, a.DeviceID = "node", device.ID
			}
			if mode == "backend" {
				a.Backend = "qsv"
			}
			p.Acceleration = a
			plan, err := BuildPlan(p, "film.mkv", testFacts(t))
			if err != nil {
				t.Fatal(err)
			}
			if plan.Encoder != "" || len(plan.Args) != 0 {
				t.Fatal("premature encoder binding")
			}
			actual, ok := Resolve(plan, "node", encoders, []Format{cpu}, []Device{device})
			if !ok || (actual.DeviceID != "") != (mode != "cpu") || !SameSelection(plan, actual, "node") {
				t.Fatal("selection", actual)
			}
			if mode == "device" && SameSelection(plan, actual, "wrong") {
				t.Fatal("device used across workers")
			}
			actual.Args = append(actual.Args, "-threads", "2")
			if SameSelection(plan, actual, "node") {
				t.Fatal("accepted altered assignment")
			}
			_, ok = Resolve(plan, "node", encoders, []Format{cpu}, nil)
			if ok != (mode == "auto" || mode == "cpu") {
				t.Fatal("unexpected CPU admission")
			}
			alt, err := BuildFallbackPlan(p, "film.mkv", testFacts(t))
			if (err == nil) != (mode == "preferred") {
				t.Fatal("unexpected fallback", err)
			}
			if err == nil {
				selected, ok := Resolve(alt, "node", encoders, []Format{cpu}, []Device{device})
				if !ok || !selected.Fallback || selected.Encoder != "libx265" || !slices.Contains(selected.Args, "yuv420p10le") {
					t.Fatal(selected)
				}
			}
		})
	}
}

func TestBackendArguments(t *testing.T) {
	if len(HardwareEncoders()) != 11 {
		t.Fatal(HardwareEncoders())
	}
	for _, name := range HardwareEncoders() {
		for _, depth := range []int{8, 10} {
			if Codec(name) == "h264" && depth == 10 {
				continue
			}
			args := VideoFlags(name, depth)
			out, hw, err := EncoderArgs(args)
			if err != nil || !hw || !slices.Contains(out, "-filter:v") || !strings.Contains(out[len(out)-1], "hwupload") {
				t.Fatal(name, args, out, err)
			}
			if (depth == 10) != strings.Contains(out[len(out)-1], "p010le") {
				t.Fatal("depth", out)
			}
		}
	}
	for _, raw := range []string{"-c:v hevc_qsv -cq 20", "-c:v hevc_nvenc -global_quality 23", "-c:v hevc_nvenc -gpu 1", "-c:v hevc_qsv -filter:v hwupload", "-c:v hevc_qsv -c:v:1 av1_nvenc", "-c:v av1_vaapi -init_hw_device vaapi", "-c:v h264_qsv -pix_fmt p010le"} {
		if ValidateArgs(strings.Fields(raw)) == nil {
			t.Fatal(raw)
		}
	}
	for _, a := range []Acceleration{{Mode: "device", Codec: "hevc", BitDepth: 8, WorkerID: "node", DeviceID: "../foo"}, {Mode: "backend", Codec: "vp9", BitDepth: 8, Backend: "nvenc"}, {Mode: "cpu", Codec: "h264", BitDepth: 10}, {Mode: "auto", Codec: "av1", BitDepth: 12}} {
		if a.valid() {
			t.Fatal(a)
		}
	}
}
