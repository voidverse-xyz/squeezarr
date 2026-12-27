package engine

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Exercise the same kernel policy in a separate process. The current user
// owns all fixture files and can write them before confinement. The helper
// never receives a real media path or any system credentials.
func TestKernelEnforcesIsolation(t *testing.T) {
	requireTools(t)
	t.Run("software", func(t *testing.T) { checkIsolation(t, false, false) })
	if os.Getenv("SQUEEZARR_TEST_AMD") == "1" {
		t.Run("amd", func(t *testing.T) { checkIsolation(t, true, false) })
		t.Run("amd_pipe", func(t *testing.T) { checkIsolation(t, true, true) })
	}
}

func checkIsolation(t *testing.T, amd, pipe bool) {
	dir := t.TempDir()
	sourceName := filepath.Join(dir, "source")
	otherName := filepath.Join(dir, "other")
	for _, name := range []string{sourceName, otherName} {
		if err := os.WriteFile(name, []byte("unchanged"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	source := openSource(t, sourceName)
	scratch := newScratch(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestIsolationChild$")
	cmd.Env = append(childEnv(), "SQUEEZARR_RESTRICTION_TEST="+dir)
	if amd {
		cmd.Env = append(cmd.Env, "SQUEEZARR_TEST_AMD=1")
	}
	cmd.ExtraFiles = []*os.File{source, scratch}
	if pipe {
		cmd.Env = append(cmd.Env, "SQUEEZARR_PIPE_TEST=1")
		cmd.ExtraFiles = cmd.ExtraFiles[:1]
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, name := range []string{sourceName, otherName} {
		b, err := os.ReadFile(name)
		if err != nil || string(b) != "unchanged" {
			t.Fatal("fixture modified")
		}
	}
	b, err := os.ReadFile(scratch.Name())
	if err != nil || pipe && len(b) != 0 || !pipe && string(b) != "permitted" {
		t.Fatal("scratch write failed")
	}
}

func TestIsolationChild(t *testing.T) {
	dir := os.Getenv("SQUEEZARR_RESTRICTION_TEST")
	if dir == "" {
		return
	}
	runtime.LockOSThread()
	// This test exits in a disposable child. Never return the confined
	// thread to the runtime's pool.
	amd := os.Getenv("SQUEEZARR_TEST_AMD") == "1"
	var selected *selectedGPU
	devices := discover()
	if amd {
		for _, g := range devices {
			if g.device.Vendor == "AMD" && g.accessible {
				selected = &selectedGPU{g, "vaapi"}
				break
			}
		}
		if selected == nil {
			t.Fatal("missing AMD render node")
		}
	}
	pipe := os.Getenv("SQUEEZARR_PIPE_TEST") == "1"
	count, limit := 2, uint64(1024)
	if pipe {
		count, limit = 1, 0
	}
	if err := confine("/usr/bin/ffmpeg", count, limit, selected); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(sourceName); err != nil || string(b) != "unchanged" {
		t.Fatal("missing read permission")
	}
	if pipe {
		if !selected.pipeOutput() || os.WriteFile(scratchName, []byte("unexpected"), 0600) == nil {
			t.Fatal("unexpected output access")
		}
	} else if err := os.WriteFile(scratchName, []byte("permitted"), 0600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "source")
	other := filepath.Join(dir, "other")
	for _, g := range devices {
		device, err := os.OpenFile(g.nodes[0].path, os.O_RDWR, 0)
		if err == nil {
			device.Close()
		}
		if (selected != nil && selected.device.ID == g.device.ID) != (err == nil) {
			t.Fatal("unexpected device access", g.device.ID, err)
		}
	}
	_, ioctlErr := unix.IoctlGetInt(sourceFD, unix.TIOCINQ)
	_, readOther := os.ReadFile(other)
	_, network := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	for op, err := range map[string]error{
		"unselected read": readOther,
		"non-DRM ioctl":   ioctlErr,
		"create":          os.WriteFile(filepath.Join(dir, "unexpected"), nil, 0600),
		"modify":          os.WriteFile(sourceName, []byte("unexpected"), 0600),
		"chmod":           os.Chmod(source, 0400),
		"rename":          os.Rename(source, filepath.Join(dir, "moved")),
		"unlink":          os.Remove(other),
		"network":         network,
	} {
		if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) {
			t.Errorf("%s: %v", op, err)
		}
	}
}

func TestInvalidDescriptorsAreRejected(t *testing.T) {
	scratch := newScratch(t)
	source := openSource(t, scratch.Name())
	if err := validateHandles([]*os.File{nil}); !errors.Is(err, ErrInvalidSource) {
		t.Fatal(err)
	}
	if err := validateHandles([]*os.File{scratch}); !errors.Is(err, ErrInvalidSource) {
		t.Fatal(err)
	}
	if err := validateHandles([]*os.File{openSource(t, t.TempDir())}); !errors.Is(err, ErrInvalidSource) {
		t.Fatal(err)
	}
	if err := validateHandles([]*os.File{source, scratch}); !errors.Is(err, ErrInvalidScratch) {
		t.Fatal(err)
	}
	if err := validateHandles([]*os.File{source, source}); !errors.Is(err, ErrInvalidScratch) {
		t.Fatal(err)
	}
	output := newScratch(t)
	if err := validateHandles([]*os.File{source, output}); err != nil {
		t.Fatal(err)
	}
	if _, err := output.WriteString("existing"); err != nil {
		t.Fatal(err)
	}
	if err := validateHandles([]*os.File{source, output}); !errors.Is(err, ErrInvalidScratch) {
		t.Fatal(err)
	}
	alias := newScratch(t)
	if err := os.Link(alias.Name(), alias.Name()+".another"); err != nil {
		t.Fatal(err)
	}
	if err := validateHandles([]*os.File{source, alias}); !errors.Is(err, ErrInvalidScratch) {
		t.Fatal(err)
	}
}

func TestNoAmbientConfiguration(t *testing.T) {
	t.Setenv("SQUEEZARR_PASSWORD", "test-only")
	t.Setenv("FFREPORT", "test-only")
	if strings.Contains(strings.Join(childEnv(), " "), "test-only") {
		t.Fatal("inherited operator environment")
	}
	if resolve("ffmpeg", "ffmpeg") != "/usr/bin/ffmpeg" {
		t.Fatal("untrusted lookup")
	}
}

func TestUntrustedPlansRejectedBeforeLaunch(t *testing.T) {
	for _, plan := range []Plan{
		{Flags: []string{"-i", "extra"}, Format: "matroska", MaxBytes: 1},
		{Format: "matroska", MaxBytes: 1},
		{Flags: []string{"-map", "0"}, Format: "matroska", MaxBytes: 1},
		{Flags: []string{"-c", "copy"}, Format: "matroska", MaxBytes: 1},
		{Flags: []string{"-c", "copy"}, Format: "concat", MaxBytes: 1},
		{Flags: []string{"-map", "0"}, Format: "matroska"},
		{Flags: []string{"-map", "0", "extra"}, Format: "mp4", MaxBytes: 1},
		{Flags: []string{"-x265-params", "stats=other"}, Format: "mp4", MaxBytes: 1},
	} {
		err := (Engine{}).Encode(t.Context(), nil, nil, plan, nil)
		if !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("accepted invalid plan %v", err)
		}
	}
}

// The synthetic selected device is /dev/null. Allowed ioctl requests reach
// that device and return ENOTTY. Denied requests fail earlier with EPERM.
func TestSimulatedGPUIsolation(t *testing.T) {
	requireTools(t)
	if abi, err := landlockVersion(); err != nil || abi < 5 {
		t.Skip("requires Landlock ioctl mediation")
	}
	for _, backend := range []string{"vaapi", "qsv", "nvenc"} {
		t.Run(backend, func(t *testing.T) {
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestSimulatedGPUChild$")
			cmd.Env = append(childEnv(), "SQUEEZARR_TEST_MEDIA=1", "SQUEEZARR_MOCK_BACKEND="+backend)
			src := newScratch(t)
			cmd.ExtraFiles = []*os.File{openSource(t, src.Name()), newScratch(t)}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		})
	}
}

func TestSimulatedGPUChild(t *testing.T) {
	backend := os.Getenv("SQUEEZARR_MOCK_BACKEND")
	if backend == "" {
		return
	}
	runtime.LockOSThread()
	g := selectedGPU{backend: backend, gpu: gpu{nodes: []deviceNode{{"/dev/null", unix.Mkdev(1, 3)}}, sys: "/proc/devices"}}
	if backend != "nvenc" {
		g.sys = "/sys"
	}
	if err := confine("/usr/bin/ffmpeg", 2, 1024, &g); err != nil {
		t.Fatal(err)
	}
	device, err := os.OpenFile("/dev/null", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
	if other, err := os.Open("/dev/zero"); err == nil {
		other.Close()
		t.Fatal("unselected device accessible")
	}
	nv := backend == "nvenc"
	for request, allowed := range map[uintptr]bool{0xc0406400: !nv, 0xc00446d2: nv, 0x30000001: nv, 37: nv, 62: false, unix.TIOCINQ: false} {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, device.Fd(), request, 0)
		if (allowed && errno != unix.ENOTTY) || (!allowed && errno != unix.EPERM) {
			t.Errorf("%x %v", request, errno)
		}
	}
}

func TestRejectRegularGPUOutput(t *testing.T) {
	if os.Getenv("SQUEEZARR_TEST_AMD") != "1" {
		t.Skip("requires AMD render node")
	}
	for _, device := range discover() {
		if device.device.Vendor != "AMD" || !device.accessible {
			continue
		}
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), self, launcher, "/usr/bin/ffmpeg", "1", "0", gpuLauncher, device.device.ID, "vaapi", "-version")
		cmd.ExtraFiles = []*os.File{openSource(t, newScratch(t).Name())}
		cmd.Stdout = newScratch(t)
		if err := cmd.Run(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != isolationFailure {
			t.Fatal("unexpected GPU launcher result", err)
		}
		return
	}
	t.Fatal("missing GPU")
}
