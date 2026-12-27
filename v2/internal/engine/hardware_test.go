package engine

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/media"
)

func verifiedHEVC(encoder string, depth int) media.Format {
	f := media.Format{Encoder: encoder, Backend: media.Backend(encoder), BitDepth: depth, PixelFormat: "yuv420p", Profile: "Main"}
	if depth == 10 {
		f.PixelFormat = "yuv420p10le"
		f.Profile = "Main 10"
	}
	return f
}

func TestSimulatedMixedGPUs(t *testing.T) {
	t.Setenv("SQUEEZARR_GPU_SLOTS", "2")
	c := Capabilities{LandlockABI: 5, HardwareStatus: HardwareBlocked, Encoders: []string{"libx265"}, Software: []media.Format{verifiedHEVC("libx265", 10)}}
	devices := []gpu{
		{device: media.Device{ID: "drm-0000:01:00.0", Vendor: "AMD", Driver: "amdgpu"}, accessible: true},
		{device: media.Device{ID: "drm-0000:02:00.0", Vendor: "Intel", Driver: "xe"}, accessible: true},
		{device: media.Device{ID: "nvidia-0000:03:00.0", Vendor: "NVIDIA"}, uuid: "test", accessible: true},
		{device: media.Device{ID: "drm-0000:04:00.0", Vendor: "Other"}, accessible: true},
		{device: media.Device{ID: "renderD130", Vendor: "AMD"}},
	}
	seen := map[string]map[string]bool{}
	c.checkHardware(t.Context(), devices, func(_ context.Context, s sample, out *media.Format) error {
		if seen[s.device.id] == nil {
			seen[s.device.id] = map[string]bool{}
		}
		seen[s.device.id][s.device.backend] = true
		if s.codec != "hevc" || s.depth == 10 && s.device.backend == "vaapi" {
			return ErrEncode
		}
		*out = verifiedHEVC(s.encoder, s.depth)
		return nil
	})
	if !c.ValidEncoders() || !c.HasGPU() || len(c.Devices) != 5 || len(c.Encoders) != 4 {
		t.Fatalf("invalid capabilities %+v", c)
	}
	for i, n := range []int{1, 3, 2, 1, 0} {
		d := c.Devices[i]
		if d.Limit != 2 || len(d.Formats) != n || len(d.Errors) == 0 || seen[d.ID]["qsv"] != (i == 1) || seen[d.ID]["nvenc"] != (i == 2) || seen[d.ID]["vaapi"] != (i != 2 && i != 4) {
			t.Fatal("unexpected device trials", d, seen)
		}
	}
}

func TestHardwareFailureKeepsCPU(t *testing.T) {
	for _, abi := range []int{4, 5} {
		c := Capabilities{LandlockABI: abi, HardwareStatus: HardwareBlocked, Encoders: []string{"libx265"}}
		c.checkHardware(t.Context(), []gpu{{device: media.Device{ID: "renderD140", Vendor: "AMD"}, accessible: true}},
			func(context.Context, sample, *media.Format) error {
				if abi == 4 {
					t.Fatal("insufficient Landlock ABI")
				}
				return ErrIsolation
			})
		if !c.ValidEncoders() || c.HasGPU() || (c.HardwareStatus == HardwareFailed) != (abi == 5) || c.Devices[0].Formats == nil {
			t.Fatal(c)
		}
	}
}

func TestRejectInconsistentClaims(t *testing.T) {
	for _, mutate := range []func(*Capabilities){
		func(c *Capabilities) { c.LandlockABI = 4 },
		func(c *Capabilities) { c.HardwareStatus = HardwareBlocked },
		func(c *Capabilities) { c.HardwareStatus = HardwareFailed },
		func(c *Capabilities) { c.Devices = append(c.Devices, c.Devices[0]) },
		func(c *Capabilities) { c.Encoders = append(c.Encoders, "hevc_vaapi") },
		func(c *Capabilities) { c.Encoders = append(c.Encoders, "hevc_qsv") },
		func(c *Capabilities) { c.Devices[0].ID = "../renderD128" },
		func(c *Capabilities) { c.Devices[0].Vendor = "AMD" },
		func(c *Capabilities) { c.Devices[0].Limit = 0 },
		func(c *Capabilities) { c.Devices[0].Errors = []string{HardwareBlocked} },
		func(c *Capabilities) { c.Devices[0].Errors = []string{"hevc_qsv:10"} },
		func(c *Capabilities) { d := &c.Devices[0]; d.Formats = append(d.Formats, d.Formats[0]) },
		func(c *Capabilities) { c.Devices[0].Formats[0].Profile = "Main" },
		func(c *Capabilities) { c.Devices[0].Formats[0].BitDepth = 8 },
		func(c *Capabilities) { c.Devices[0].Formats[0].Backend = "nvenc" },
		func(c *Capabilities) { c.Software = c.Devices[0].Formats },
		func(c *Capabilities) { c.Devices = nil },
	} {
		c := Capabilities{LandlockABI: 5, HardwareStatus: HardwareVerified, Encoders: []string{"hevc_qsv"},
			Devices: []media.Device{{ID: "drm-0000:02:00.0", Vendor: "Intel", Limit: 1, Formats: []media.Format{verifiedHEVC("hevc_qsv", 10)}}}}
		if !c.ValidEncoders() {
			t.Fatal("valid claim rejected")
		}
		mutate(&c)
		if c.ValidEncoders() {
			t.Fatalf("accepted inconsistent claim %+v", c)
		}
	}
}

func TestOnlyDiscoveredDevices(t *testing.T) {
	for _, path := range []string{"/dev/dri/card0", "/dev/dri/renderD127", "/dev/dri/renderD0128", "/dev/dri/renderD256", "/dev/nvidiactl", "/dev/nvidia255", "/dev/null"} {
		if _, ok := inspectGPU(path); ok {
			t.Error("accepted", path)
		}
	}
	for _, node := range []deviceNode{{"/dev/null", unix.Mkdev(226, 128)}, {"/proc/self/exe", unix.Mkdev(195, 0)}} {
		if fd, err := node.open(); err == nil {
			unix.Close(fd)
			t.Fatal("invalid device accepted")
		}
	}
	for _, tc := range []struct{ id, encoder string }{{"/dev/dri/renderD128", "hevc_vaapi"}, {"../gpu", "hevc_qsv"}, {"", "hevc_nvenc"}, {"renderD130", "libx265"}} {
		plan := Plan{DeviceID: tc.id, Format: "matroska", MaxBytes: 1, Flags: []string{"-map", "0", "-c", "copy", "-c:v", tc.encoder}}
		if err := (Engine{}).Encode(t.Context(), nil, nil, plan, nil); !errors.Is(err, ErrInvalidPlan) {
			t.Error("untrusted mapping", tc, err)
		}
	}
}

func TestBackendInitialization(t *testing.T) {
	for _, backend := range []string{"vaapi", "qsv", "nvenc"} {
		g := selectedGPU{backend: backend, gpu: gpu{nodes: []deviceNode{{path: "/dev/dri/renderD142"}}, uuid: "GPU-fixture"}}
		args, env := g.configure([]string{"-nostdin"}, childEnv())
		if backend == "nvenc" {
			if !slices.Contains(env, "CUDA_VISIBLE_DEVICES=GPU-fixture") || !slices.Contains(args, "cuda=cu:0") {
				t.Fatal(args, env)
			}
		} else if !slices.Contains(args, "vaapi=va:/dev/dri/renderD142") || slices.Contains(args, "qsv=qs@va") != (backend == "qsv") {
			t.Fatal(args)
		}
	}
}

func TestNVIDIATelemetry(t *testing.T) {
	xml := []byte(`<nvidia_smi_log><gpu><uuid>GPU-fixture</uuid><utilization><gpu_util>32 %</gpu_util><encoder_util>0 %</encoder_util></utilization><fb_memory_usage><total>256 MiB</total><used>70 MiB</used></fb_memory_usage></gpu></nvidia_smi_log>`)
	var v media.Telemetry
	readNVIDIA(xml, "another", &v)
	if v.GPUPercent != nil {
		t.Fatal("unrelated GPU reading")
	}
	readNVIDIA(xml, "GPU-fixture", &v)
	if v.GPUPercent == nil || *v.GPUPercent != 32 || v.VideoPercent == nil || *v.VideoPercent != 0 || v.MemoryBytes == nil || *v.MemoryBytes != 70<<20 || v.MemoryLimitBytes == nil || *v.MemoryLimitBytes != 256<<20 {
		t.Fatal(v)
	}
	for _, s := range []string{"", "[N/A]", "-1", "101", "NaN", "Inf"} {
		if percent(s) != nil {
			t.Fatal(s)
		}
	}
}

func TestPhysicalGPU(t *testing.T) {
	if os.Getenv("SQUEEZARR_TEST_GPU") != "1" {
		t.Skip("requires a real GPU exposed to the runtime")
	}
	e := Engine{}
	c, err := e.Preflight(t.Context())
	if err != nil || !c.HasGPU() {
		t.Fatal(c, err)
	}
	src := sampleMovie(t, e)
	original := fileDigest(t, src)
	before := decode(t, e, src)
	for _, d := range c.Devices {
		for _, f := range d.Formats {
			t.Run(d.ID+"_"+f.Encoder+"_"+f.PixelFormat, func(t *testing.T) {
				profile := media.Builtins()[0]
				profile.Flags = "-map 0 -c copy " + strings.Join(media.VideoFlags(f.Encoder, f.BitDepth), " ")
				plan, err := media.BuildPlan(profile, "fixture.mkv", before)
				if err != nil {
					t.Fatal(err)
				}
				out := newScratch(t)
				if err := e.Encode(t.Context(), src, out, Plan{DeviceID: d.ID, Flags: plan.Args, Format: plan.Format, MaxBytes: 4 << 20}, nil); err != nil {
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
				if d.Vendor == "AMD" && f.Encoder == "hevc_vaapi" {
					checkAMDRemuxes(t, e, candidate, after)
				}
				if fileDigest(t, src) != original {
					t.Fatal("source changed")
				}
				if err := media.Verify(plan, before, after); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestPCIModel(t *testing.T) {
	const db = "1002  AMD\n\t1234  Test A\n\t\t1234 abcd  Not the GPU\n8086  Intel\n\t1234  Test B\n"
	if pciModel(strings.NewReader(db), "8086", "1234") != "Test B" || pciModel(strings.NewReader(db), "1002", "abcd") != "" {
		t.Fatal("PCI vendor or model mismatch")
	}
}

func TestTrialDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{media.RejectReason("hevc_sps_conflict"), "hevc_sps_conflict"},
		{media.RejectReason("hevc_sps_invalid"), "hevc_sps_invalid"},
		{media.RejectReason("frame_geometry"), "frame_geometry"},
		{media.RejectReason("frame_format"), "frame_format"},
		{errHardwareInit, "hardware_init"}, {errDevicePermission, HardwareBlocked},
		{ErrIsolation, "isolation_unavailable"}, {context.DeadlineExceeded, "encoder_timeout"}, {ErrInvalidMedia, "decoder_failed"},
		{media.RejectReason("unexpected/private"), "encoder_failed"}, {errors.New("sensitive text"), "encoder_failed"},
	} {
		if got := trialFailure(tc.err); got != tc.want || !trialReason(got) {
			t.Fatal(got, tc.want)
		}
	}
	for _, tc := range []struct {
		msg  string
		want error
	}{
		{"Permission denied\namdgpu: drmGetDevice2 failed.\nNo usable encoding entrypoint", errHardwareInit},
		{"Permission denied\namdgpu: drmGetDevice2 failed.\nEncode failure", ErrEncode},
		{"Permission denied\namdgpu: drmGetDevice2 failed.\nCannot open input: Permission denied", ErrStorage},
		{"Cannot open /dev/dri/renderD128: Permission denied", errDevicePermission},
	} {
		s := stderrSummary{gpu: true}
		s.Write([]byte(tc.msg))
		if got := s.classify(false, 1<<8); got != tc.want {
			t.Fatal(got, tc.want)
		}
	}
}
