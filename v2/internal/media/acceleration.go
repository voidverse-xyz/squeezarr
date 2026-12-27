package media

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
)

type Acceleration struct {
	Quality  *EncoderQuality `json:"quality,omitempty"`
	Mode     string          `json:"mode"`
	Codec    string          `json:"codec"`
	BitDepth int             `json:"bitDepth"`
	Backend  string          `json:"backend,omitempty"`
	DeviceID string          `json:"deviceId,omitempty"`
	WorkerID string          `json:"workerId,omitempty"`
}

var workerID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

var softwareEncoder = map[string]string{"h264": "libx264", "hevc": "libx265", "vp9": "libvpx-vp9", "av1": "libsvtav1"}

func (a Acceleration) valid() bool {
	if softwareEncoder[a.Codec] == "" || (a.BitDepth != 8 && a.BitDepth != 10) || a.Codec == "h264" && a.BitDepth == 10 {
		return false
	}
	if a.Mode == "device" {
		return a.Backend == "" && ValidDeviceID(a.DeviceID) && workerID.MatchString(a.WorkerID)
	}
	if a.WorkerID != "" || a.DeviceID != "" {
		return false
	}
	if a.Mode == "backend" {
		return a.Backend != "cpu" && Backend(a.Codec+"_"+a.Backend) == a.Backend && a.Backend != ""
	}
	return a.Backend == "" && oneOf(a.Mode, "auto", "hardware", "preferred", "cpu")
}

func HasFallback(p Profile) bool {
	return p.FallbackFlags != "" || p.Acceleration != nil && p.Acceleration.Mode == "preferred"
}

func (a Acceleration) args(encoder string) []string {
	return append([]string{"-map", "0", "-c", "copy"}, qualityFlags(encoder, a.BitDepth, a.Quality)...)
}

func (a Acceleration) allows(encoder, worker, device string, fallback bool) bool {
	if !a.valid() || !a.validQuality() || Codec(encoder) != a.Codec {
		return false
	}
	backend := Backend(encoder)
	if backend == "cpu" {
		return device == "" && (fallback && a.Mode == "preferred" || !fallback && oneOf(a.Mode, "auto", "cpu"))
	}
	if fallback || !ValidDeviceID(device) {
		return false
	}
	switch a.Mode {
	case "backend":
		return a.Backend == backend
	case "device":
		return a.WorkerID == worker && a.DeviceID == device
	default:
		return oneOf(a.Mode, "auto", "preferred", "hardware")
	}
}

func selectEncoder(plan Plan, encoder, device string) Plan {
	plan.DeviceID = device
	if a := plan.Acceleration; a != nil {
		plan.Encoder = encoder
		plan.Args = a.args(encoder)
		if plan.RequireBT709 {
			plan.Args = append(plan.Args, "-fps_mode:v", "passthrough", "-enc_time_base:v", "demux")
		}
		plan.RequiredEncoders = RequiredEncoders(plan.Args)
	}
	return plan
}

// SameSelection binds a resolved attempt back to the freshly matched profile.
func SameSelection(base, selected Plan, worker string) bool {
	if a := base.Acceleration; a != nil {
		if !a.allows(selected.Encoder, worker, selected.DeviceID, base.Fallback) {
			return false
		}
	} else if gpu := HardwareEncoder(base.Args); (gpu != "" && !ValidDeviceID(selected.DeviceID)) || (gpu == "" && selected.DeviceID != "") {
		return false
	}
	return reflect.DeepEqual(selectEncoder(base, selected.Encoder, selected.DeviceID), selected)
}

func Resolve(plan Plan, worker string, encoders []string, software []Format, devices []Device) (Plan, bool) {
	if a := plan.Acceleration; a != nil {
		choose := func(formats []Format, id string) (Plan, bool) {
			for _, f := range formats {
				if f.BitDepth == a.BitDepth && ValidFormat(f) && slices.Contains(encoders, f.Encoder) && a.allows(f.Encoder, worker, id, plan.Fallback) {
					return selectEncoder(plan, f.Encoder, id), true
				}
			}
			return Plan{}, false
		}
		for _, d := range devices {
			if d.Limit > 0 && ValidDeviceID(d.ID) {
				if selected, ok := choose(d.Formats, d.ID); ok {
					return selected, true
				}
			}
		}
		return choose(software, "")
	}
	for _, name := range plan.RequiredEncoders {
		if !slices.Contains(encoders, name) {
			return Plan{}, false
		}
	}
	if HardwareEncoder(plan.Args) == "" {
		return plan, Supports(plan.Args, "", encoders, software, devices)
	}
	for _, d := range devices {
		if Supports(plan.Args, d.ID, encoders, software, devices) {
			return selectEncoder(plan, plan.Encoder, d.ID), true
		}
	}
	return Plan{}, false
}

// Supports is also checked at both ends of an assignment. A worker-wide
// encoder name alone cannot establish hardware or depth support.
func Supports(args []string, id string, encoders []string, software []Format, devices []Device) bool {
	for _, name := range RequiredEncoders(args) {
		if !slices.Contains(encoders, name) {
			return false
		}
	}
	gpu := HardwareEncoder(args)
	if gpu == "" && id != "" || gpu != "" && !ValidDeviceID(id) {
		return false
	}
	opts, err := parseArgs(args)
	if err != nil {
		return false
	}
	for _, opt := range opts {
		if opt.name != "-c" || Codec(opt.value) == "" {
			continue
		}
		formats := software
		if Backend(opt.value) != "cpu" {
			formats = nil
			for _, d := range devices {
				if d.ID == id && d.Limit > 0 {
					formats = d.Formats
					break
				}
			}
		} else if len(software) == 0 || !oneOf(Codec(opt.value), "hevc", "h264", "av1", "vp9") {
			continue
		}
		var pixel, profile string
		for _, setting := range opts {
			if setting.selector != "" && setting.selector != opt.selector {
				continue
			}
			switch setting.name {
			case "-pix_fmt":
				pixel = decodedFormat(setting.value)
			case "-profile":
				profile = setting.value
			}
		}
		if gpu != "" && pixel == "" {
			pixel = "yuv420p"
		}
		if !slices.ContainsFunc(formats, func(f Format) bool {
			return f.Encoder == opt.value && ValidFormat(f) && (pixel == "" || pixel == f.PixelFormat) && matchesProfile(profile, f.Profile)
		}) {
			return false
		}
	}
	return true
}

func matchesProfile(want, observed string) bool {
	if want == "" {
		return true
	}
	name := strings.ReplaceAll(strings.ToLower(observed), " ", "")
	return name == want || name == "profile"+want || name == "constrainedbaseline" && want == "baseline"
}
