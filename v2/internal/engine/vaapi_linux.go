package engine

import (
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

type hardware struct {
	id, backend string
}

type selectedGPU struct {
	gpu
	backend string
}

func (h hardware) selectGPU() (*selectedGPU, error) {
	for _, g := range discover() {
		if h.id == g.device.ID && g.supports(h.backend) && g.accessible {
			return &selectedGPU{g, h.backend}, nil
		}
	}
	return nil, ErrUnavailable
}

func (g *selectedGPU) configure(args, env []string) ([]string, []string) {
	var init []string
	switch g.backend {
	case "vaapi", "qsv":
		init = []string{"-init_hw_device", "vaapi=va:" + g.nodes[0].path}
		context := "va"
		if g.backend == "qsv" {
			init = append(init, "-init_hw_device", "qsv=qs@va")
			context = "qs"
		}
		init = append(init, "-filter_hw_device", context)
		env = append(env, "MESA_SHADER_CACHE_DISABLE=true")
		if g.device.Vendor == "AMD" && g.device.Driver == "amdgpu" {
			env = append(env, "LIBVA_DRIVER_NAME=radeonsi")
		}
	case "nvenc":
		init = []string{"-init_hw_device", "cuda=cu:0", "-filter_hw_device", "cu"}
		env = append(env, "CUDA_VISIBLE_DEVICES="+g.uuid, "CUDA_CACHE_DISABLE=1")
	}
	return append(init, args...), env
}

func (g *selectedGPU) allow(rules uintptr) error {
	const read = unix.LANDLOCK_ACCESS_FS_READ_FILE
	const access = read | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	for _, node := range g.nodes {
		fd, err := node.open()
		if err != nil {
			return fmt.Errorf("GPU device: %w", err)
		}
		err = allowFile(rules, fd, access)
		unix.Close(fd)
		if err != nil {
			return fmt.Errorf("GPU permissions: %w", err)
		}
	}
	var metadata []string
	sys := g.sys
	if g.backend == "nvenc" {
		metadata = []string{g.sys, "/proc/driver/nvidia/version", "/proc/devices", "/sys/module/nvidia/version"}
		sys = "/sys/bus/pci/devices/" + strings.TrimPrefix(g.device.ID, "nvidia-")
	}
	if g.backend == "qsv" {
		// oneVPL enumerates its runtime libraries before loading a driver.
		if err := allowPath(rules, "/usr/lib/x86_64-linux-gnu", unix.LANDLOCK_ACCESS_FS_READ_DIR); err != nil && err != unix.ENOENT {
			return err
		}
	}
	for _, name := range []string{"vendor", "device", "revision", "subsystem_vendor", "subsystem_device", "uevent"} {
		metadata = append(metadata, sys+"/"+name)
	}
	if g.device.Vendor == "AMD" {
		metadata = append(metadata, "/usr/share/libdrm/amdgpu.ids")
	}
	for _, path := range metadata {
		if err := allowPath(rules, path, read); err != nil && err != unix.ENOENT {
			return err
		}
	}
	return nil
}
