package engine

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"squeezarr/v2/internal/media"
)

const (
	HardwareBlocked  = "device_access_blocked"
	HardwareVerified = "verified"
	HardwareFailed   = "unavailable"
	maxGPUSlots      = 64
)

type Capabilities struct {
	LandlockABI    int            `json:"landlockAbi"`
	FFmpegVersion  string         `json:"ffmpegVersion"`
	FFprobeVersion string         `json:"ffprobeVersion"`
	Encoders       []string       `json:"encoders"`
	HardwareStatus string         `json:"hardwareStatus"`
	Software       []media.Format `json:"software,omitempty"`
	Devices        []media.Device `json:"devices,omitempty"`
}

func (c Capabilities) HasGPU() bool {
	return c.HardwareStatus == HardwareVerified && slices.ContainsFunc(c.Devices, func(d media.Device) bool { return len(d.Formats) > 0 })
}

// Validate both directions: an aggregate GPU encoder must have evidence
// on a specific device, and every observed format must be advertised.
func (c Capabilities) ValidEncoders() bool {
	if len(c.Devices) > maxDevices || len(c.Encoders) > len(encoderTests)+len(media.HardwareEncoders()) {
		return false
	}
	seen := map[string]bool{}
	hardware := map[string]bool{}
	if !c.validFormats(c.Software, nil, seen) {
		return false
	}
	ids := map[string]bool{}
	status := HardwareBlocked
	for _, d := range c.Devices {
		slot := strings.TrimPrefix(strings.TrimPrefix(d.ID, "drm-"), "nvidia-")
		if ids[slot] || !media.ValidDeviceID(d.ID) || !label(d.Vendor) || (d.Model != "" && !label(d.Model)) ||
			(d.Driver != "" && !label(d.Driver)) || d.Limit < 1 || d.Limit > maxGPUSlots ||
			len(d.Errors) > 32 || d.Formats == nil || len(d.Formats) == 0 && len(d.Errors) == 0 {
			return false
		}
		ids[slot] = true
		blocked := slices.Contains(d.Errors, HardwareBlocked) || slices.Contains(d.Errors, "isolation_unavailable")
		if blocked {
			if len(d.Formats) > 0 || len(d.Errors) != 1 {
				return false
			}
			continue
		}
		if c.LandlockABI < 5 {
			return false
		}
		status = HardwareFailed
		if !validFailures(d) {
			return false
		}
		if !c.validFormats(d.Formats, &d, hardware) {
			return false
		}
	}
	if len(hardware) > 0 {
		status = HardwareVerified
	}
	if c.HardwareStatus != status {
		return false
	}
	video := false
	for i, name := range c.Encoders {
		test, ok := sampleFor(name)
		if !ok || slices.Contains(c.Encoders[:i], name) || (media.Backend(name) != "cpu") != hardware[name] {
			return false
		}
		if len(c.Software) > 0 && test.depth != 0 && !hardware[name] && !seen[name] {
			return false
		}
		video = video || !test.audio
	}
	return video
}

// Only stable reason codes cross the worker boundary. One failed trial is
// identified by encoder and depth, irrespective of its reported reason.
func validFailures(d media.Device) bool {
	seen := map[string]bool{}
	for _, msg := range d.Errors {
		if msg == "probe_timeout" && !seen[msg] {
			seen[msg] = true
			continue
		}
		encoder, rest, _ := strings.Cut(msg, ":")
		depth, reason, _ := strings.Cut(rest, ":")
		key := encoder + ":" + depth
		if seen[key] || !deviceEncoder(d, media.Backend(encoder)) ||
			(depth != "8" && (depth != "10" || media.Codec(encoder) == "h264")) || !trialReason(reason) {
			return false
		}
		if (reason == "hevc_sps_conflict" || reason == "hevc_sps_invalid" || reason == "wrong_hevc_profile") && media.Codec(encoder) != "hevc" {
			return false
		}
		seen[key] = true
	}
	for _, f := range d.Formats {
		if seen[f.Encoder+":"+strconv.Itoa(f.BitDepth)] {
			return false
		}
	}
	return true
}

func deviceEncoder(d media.Device, backend string) bool {
	switch backend {
	case "nvenc":
		return d.Vendor == "NVIDIA" && !strings.HasPrefix(d.ID, "drm-")
	case "qsv":
		return d.Vendor == "Intel" && !strings.HasPrefix(d.ID, "nvidia-")
	case "vaapi":
		return !strings.HasPrefix(d.ID, "nvidia-")
	}
	return false
}

func (c Capabilities) validFormats(formats []media.Format, d *media.Device, names map[string]bool) bool {
	if len(formats) > 32 {
		return false
	}
	type key struct {
		encoder string
		depth   int
	}
	seen := map[key]bool{}
	for _, f := range formats {
		k := key{f.Encoder, f.BitDepth}
		if seen[k] || !media.ValidFormat(f) || !slices.Contains(c.Encoders, f.Encoder) || (d == nil) != (f.Backend == "cpu") {
			return false
		}
		if d != nil && !deviceEncoder(*d, f.Backend) {
			return false
		}
		seen[k] = true
		names[f.Encoder] = true
	}
	return true
}

func label(value string) bool {
	return value != "" && len(value) <= 120 && strings.TrimSpace(value) == value && utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}
