package media

import (
	"errors"
	"strings"
)

func IsVAAPI(encoder string) bool { return Backend(encoder) == "vaapi" }

// A hardware filter may only target the stream(s) selected for that
// encoder. Never upload copied video tracks such as cover art.
func validateHardware(options []option) error {
	var video option
	invalid := errors.New("incompatible_flags")
	for _, opt := range options {
		if opt.name == "-c" && Backend(opt.value) != "cpu" {
			if video.value != "" {
				return invalid
			}
			video = opt
		}
	}
	backend := Backend(video.value)
	var format, profile, quality string
	for _, opt := range options {
		switch opt.name {
		case "-cq", "-global_quality", "-qp", "-crf":
			if opt.name == "-cq" && backend != "nvenc" || opt.name == "-global_quality" && !oneOf(backend, "vaapi", "qsv") {
				return invalid
			}
			if backend == "cpu" {
				continue
			}
			if quality != "" || opt.name == "-crf" || (opt.name == "-qp" && !integer(opt.value, 0, 51)) || (opt.name == "-global_quality" && backend == "qsv" && !integer(opt.value, 1, 51)) {
				return invalid
			}
			quality = opt.name
		}
		if backend == "cpu" {
			continue
		}
		switch opt.name {
		case "-c":
			if strings.HasPrefix(opt.selector, ":v") && opt != video && opt.value != "copy" || strings.HasPrefix(opt.selector, video.selector+":") {
				return invalid
			}
		case "-pix_fmt", "-profile":
			if opt.selector != video.selector && !(video.selector == ":v" && opt.selector == "") {
				return invalid
			}
			if opt.name == "-pix_fmt" {
				if format != "" {
					return invalid
				}
				format = decodedFormat(opt.value)
			} else {
				if profile != "" {
					return invalid
				}
				profile = opt.value
			}
		case "-preset", "-tune":
			if backend == "vaapi" {
				return invalid
			}
		}
	}
	if backend == "cpu" {
		return nil
	}
	if !oneOf(format, "", "yuv420p", "yuv420p10le") {
		return invalid
	}
	ten := format == "yuv420p10le"
	switch Codec(video.value) {
	case "h264":
		if ten || !oneOf(profile, "", "main", "high", "baseline") {
			return invalid
		}
	case "hevc":
		if profile != "" && (ten && profile != "main10" || !ten && profile != "main") {
			return invalid
		}
	case "av1":
		if !oneOf(profile, "", "main", "0") {
			return invalid
		}
	case "vp9":
		if profile != "" && (ten && profile != "2" || !ten && profile != "0") {
			return invalid
		}
	}
	return nil
}

// No filter expression or device path is accepted from a profile or peer.
func EncoderArgs(args []string) ([]string, bool, error) {
	options, err := parseArgs(args)
	if err != nil {
		return nil, false, err
	}
	encoder := HardwareEncoder(args)
	if encoder == "" {
		return args, false, nil
	}
	var selector string
	surface := "nv12"
	out := make([]string, 0, len(args)+2)
	for _, opt := range options {
		if opt.name == "-c" && opt.value == encoder {
			selector = opt.selector
		}
		if opt.name == "-pix_fmt" {
			if decodedFormat(opt.value) == "yuv420p10le" {
				surface = "p010le"
			}
			continue
		}
		out = append(out, opt.name+opt.selector)
		if opt.value != "" {
			out = append(out, opt.value)
		}
	}
	filter := "format=" + surface + ",hwupload"
	if Backend(encoder) == "qsv" {
		filter += "=extra_hw_frames=64"
	}
	return append(out, "-filter"+selector, filter), true, nil
}
