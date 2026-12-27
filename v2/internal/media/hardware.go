package media

import (
	"regexp"
	"slices"
	"strings"
)

// Format is an observed encode/decode pair, never a product of independent
// lists of encoders and depths.
type Format struct {
	Encoder     string `json:"encoder"`
	Backend     string `json:"backend"`
	BitDepth    int    `json:"bitDepth"`
	PixelFormat string `json:"pixelFormat"`
	Profile     string `json:"profile"`
}

type Device struct {
	ID      string   `json:"id"`
	Vendor  string   `json:"vendor"`
	Model   string   `json:"model"`
	Driver  string   `json:"driver"`
	Limit   int      `json:"limit"`
	Formats []Format `json:"formats"`
	Errors  []string `json:"errors,omitempty"`
}

type Telemetry struct {
	ID               string   `json:"id"`
	GPUPercent       *float64 `json:"gpuPercent,omitempty"`
	VideoPercent     *float64 `json:"videoPercent,omitempty"`
	MemoryBytes      *int64   `json:"memoryBytes,string,omitempty"`
	MemoryLimitBytes *int64   `json:"memoryLimitBytes,string,omitempty"`
}

var deviceID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,95}$`)

func ValidDeviceID(id string) bool { return deviceID.MatchString(id) }

func Codec(encoder string) string { return videoEncoders[encoder] }

func Backend(encoder string) string {
	if Codec(encoder) != "" {
		if _, backend, found := strings.Cut(encoder, "_"); found {
			return backend
		}
	}
	return "cpu"
}

func HardwareEncoders() []string {
	var names []string
	for name := range videoEncoders {
		if Backend(name) != "cpu" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func pixelFormat(depth int) string {
	if depth == 10 {
		return "yuv420p10le"
	}
	return "yuv420p"
}

func ValidFormat(f Format) bool {
	if f.Backend != Backend(f.Encoder) || (f.BitDepth != 8 && f.BitDepth != 10) || f.PixelFormat != pixelFormat(f.BitDepth) {
		return false
	}
	profile := strings.ToLower(f.Profile)
	switch Codec(f.Encoder) {
	case "h264":
		return f.BitDepth == 8 && oneOf(profile, "constrained baseline", "baseline", "main", "high")
	case "hevc":
		return f.BitDepth == 8 && profile == "main" || f.BitDepth == 10 && profile == "main 10"
	case "av1":
		return profile == "main"
	case "vp9":
		return f.BitDepth == 8 && profile == "profile 0" || f.BitDepth == 10 && profile == "profile 2"
	}
	return false
}

// VideoFlags is shared by startup trials and universal jobs. Each backend
// has its own quality control and scale.
func VideoFlags(encoder string, depth int) []string {
	return qualityFlags(encoder, depth, nil)
}
func qualityFlags(encoder string, depth int, quality *EncoderQuality) []string {
	if quality == nil {
		quality = &EncoderQuality{}
	}
	args := []string{"-c:v", encoder, "-pix_fmt:v", pixelFormat(depth)}
	switch Backend(encoder) {
	case "vaapi":
		if oneOf(Codec(encoder), "vp9", "av1") {
			return append(args, "-global_quality:v", "80")
		}
		return append(args, "-qp", qualityValue(quality.VAAPIQP, 24))
	case "qsv":
		return append(args, "-global_quality:v", qualityValue(quality.QSVQuality, 23))
	case "nvenc":
		return append(args, "-preset:v", "p5", "-cq:v", qualityValue(quality.NVENCCQ, 25), "-b:v", "0")
	}
	switch encoder {
	case "libx264":
		return append(args, "-crf", qualityValue(quality.X264CRF, 20), "-preset", "medium")
	case "libx265":
		return append(args, "-crf", qualityValue(quality.X265CRF, 22), "-preset", "medium", "-x265-params", "pools=none:frame-threads=1")
	case "libsvtav1":
		return append(args, "-crf", "30", "-preset", "8", "-svtav1-params", "lp=1")
	case "libaom-av1":
		return append(args, "-crf", "30", "-b:v", "0")
	case "libvpx-vp9":
		return append(args, "-crf", "32", "-b:v", "0")
	}
	return args
}

func HardwareEncoder(args []string) string {
	for _, encoder := range RequiredEncoders(args) {
		if Backend(encoder) != "cpu" {
			return encoder
		}
	}
	return ""
}
