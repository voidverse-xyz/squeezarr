package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/media"
)

const maxDevices = 16

var (
	pciSlot = regexp.MustCompile("^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\\.[0-7]$")
	pciID   = regexp.MustCompile("^0x[0-9a-f]{4}$")
	gpuUUID = regexp.MustCompile("^GPU-[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$")
)

type deviceNode struct {
	path   string
	number uint64
}

func (node deviceNode) open() (int, error) {
	fd, err := unix.Open(node.path, unix.O_CLOEXEC|unix.O_PATH|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR || uint64(st.Rdev) != node.number {
		unix.Close(fd)
		return -1, ErrUnavailable
	}
	return fd, nil
}

// Only this process discovers paths. An assignment can reference a public
// ID, never supply paths, GPU ordinals, UUIDs or driver configuration.
type gpu struct {
	device     media.Device
	nodes      []deviceNode
	sys        string
	uuid       string
	accessible bool
}

func discover() []gpu {
	var found []gpu
	seen := map[string]bool{}
	for _, pattern := range []string{"/dev/nvidia[0-9]*", "/dev/dri/renderD[0-9]*"} {
		paths, _ := filepath.Glob(pattern)
		for _, path := range paths {
			g, ok := inspectGPU(path)
			if !ok {
				continue
			}
			// A proprietary NVIDIA GPU may expose a DRM node too.
			// Do not count the same physical device twice for scheduling.
			slot := strings.TrimPrefix(strings.TrimPrefix(g.device.ID, "drm-"), "nvidia-")
			if seen[slot] {
				continue
			}
			seen[slot] = true
			g.accessible = g.checkAccess()
			found = append(found, g)
			if len(found) == maxDevices {
				return found
			}
		}
	}
	return found
}

func inspectGPU(path string) (gpu, bool) {
	prefix, major := "/dev/dri/renderD", uint32(226)
	if strings.HasPrefix(path, "/dev/nvidia") {
		prefix, major = "/dev/nvidia", 195
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(path, prefix), 10, 8)
	if err != nil || path != prefix+strconv.FormatUint(n, 10) || major == 226 && n < 128 || major == 195 && n >= 255 {
		return gpu{}, false
	}
	node := deviceNode{path, unix.Mkdev(major, uint32(n))}
	fd, err := node.open()
	if err != nil {
		return gpu{}, false
	}
	defer unix.Close(fd)
	if major == 195 {
		return inspectNVIDIA(node, n)
	}
	sys := fmt.Sprintf("/sys/dev/char/226:%d/device", n)
	base, err := filepath.EvalSymlinks(sys)
	if err != nil {
		return gpu{}, false
	}
	slot := filepath.Base(base)
	id := filepath.Base(path)
	if pciSlot.MatchString(slot) {
		id = "drm-" + slot
	}
	driver, _ := os.Readlink(sys + "/driver")
	if driver != "" {
		driver = filepath.Base(driver)
	}
	vendor := readAttribute(sys + "/vendor")
	switch vendor {
	case "0x1002":
		vendor = "AMD"
	case "0x8086":
		vendor = "Intel"
	case "0x10de":
		vendor = "NVIDIA"
	default:
		if !pciID.MatchString(vendor) {
			vendor = "Other"
		}
	}
	model := readAttribute(sys + "/product_name")
	if !label(model) {
		model = readAttribute(sys + "/device")
	}
	if !label(model) {
		model = filepath.Base(path)
	}
	if !label(driver) {
		driver = ""
	}
	return gpu{device: media.Device{ID: id, Vendor: vendor, Driver: driver, Model: model}, sys: sys, nodes: []deviceNode{node}}, true
}

func readAttribute(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// NVML/CUDA ordinals can differ from the character device minor. Bind the
// UUID to the minor via the driver's own information before selecting it.
func inspectNVIDIA(node deviceNode, minor uint64) (gpu, bool) {
	files, _ := filepath.Glob("/proc/driver/nvidia/gpus/*/information")
	for _, file := range files {
		slot := filepath.Base(filepath.Dir(file))
		if !pciSlot.MatchString(slot) {
			continue
		}
		values := map[string]string{}
		for line := range strings.SplitSeq(readAttribute(file), "\n") {
			key, value, ok := strings.Cut(line, ":")
			if ok {
				values[key] = strings.TrimSpace(value)
			}
		}
		if values["Device Minor"] != strconv.FormatUint(minor, 10) || !gpuUUID.MatchString(values["GPU UUID"]) {
			continue
		}
		model := values["Model"]
		if !label(model) {
			model = filepath.Base(node.path)
		}
		driver := "nvidia"
		if version := readAttribute("/sys/module/nvidia/version"); label(version) && len(version) < 60 {
			driver += " " + version
		}
		g := gpu{device: media.Device{ID: "nvidia-" + slot, Vendor: "NVIDIA", Driver: driver, Model: model},
			nodes: []deviceNode{node, {"/dev/nvidiactl", unix.Mkdev(195, 255)}}, sys: file, uuid: values["GPU UUID"]}
		for line := range strings.SplitSeq(readAttribute("/proc/devices"), "\n") {
			parts := strings.Fields(line)
			if len(parts) == 2 && parts[1] == "nvidia-uvm" {
				if major, err := strconv.ParseUint(parts[0], 10, 32); err == nil {
					g.nodes = append(g.nodes, deviceNode{"/dev/nvidia-uvm", unix.Mkdev(uint32(major), 0)})
				}
			}
		}
		return g, true
	}
	return gpu{}, false
}

func (g gpu) supports(backend string) bool {
	switch backend {
	case "vaapi":
		return g.uuid == ""
	case "qsv":
		return g.uuid == "" && g.device.Vendor == "Intel" && (g.device.Driver == "i915" || g.device.Driver == "xe")
	case "nvenc":
		return g.uuid != "" && g.device.Vendor == "NVIDIA"
	}
	return false
}

func (g gpu) checkAccess() bool {
	if g.uuid != "" && len(g.nodes) != 3 {
		return false
	}
	for _, node := range g.nodes {
		fd, err := node.open()
		if err != nil {
			return false
		}
		unix.Close(fd)
		if unix.Access(node.path, unix.R_OK|unix.W_OK) != nil {
			return false
		}
	}
	return true
}
