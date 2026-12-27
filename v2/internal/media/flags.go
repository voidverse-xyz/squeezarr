package media

import (
	"errors"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// The output extension chooses a fixed local muxer. Never pass a user-supplied
// format or filename to the process as an option.
func Muxer(extension string) (string, error) {
	switch normalizeExtension(extension) {
	case "mkv":
		return "matroska", nil
	case "mp4", "mov", "avi", "flv", "webm":
		return normalizeExtension(extension), nil
	case "wmv":
		return "asf", nil
	case "ts", "m2ts":
		return "mpegts", nil
	}
	return "", errors.New("unsupported_output_extension")
}

func normalizeExtension(ext string) string {
	return strings.ToLower(strings.TrimPrefix(ext, "."))
}

var videoEncoders = map[string]string{
	"libx265": "hevc", "libx264": "h264", "libsvtav1": "av1",
	"libaom-av1": "av1", "libvpx-vp9": "vp9", "libvpx": "vp8",
	"av1_vaapi": "av1", "vp9_vaapi": "vp9", "vp9_qsv": "vp9",
	"hevc_vaapi": "hevc", "h264_vaapi": "h264",
	"hevc_nvenc": "hevc", "h264_nvenc": "h264", "av1_nvenc": "av1",
	"hevc_qsv": "hevc", "h264_qsv": "h264", "av1_qsv": "av1",
	"mpeg4": "mpeg4", "mpeg2video": "mpeg2video",
}

var audioEncoders = map[string]string{
	"aac": "aac", "libopus": "opus", "flac": "flac", "libmp3lame": "mp3",
	"ac3": "ac3", "eac3": "eac3", "libvorbis": "vorbis", "alac": "alac",
}

var (
	selectorPattern = regexp.MustCompile(`^(-[a-z0-9_-]+)(?::([vasdt])(?::(0|[1-9][0-9]{0,2}))?)?$`)
	mappingPattern  = regexp.MustCompile(`^0(?::[vasdt](?::(?:0|[1-9][0-9]{0,2}))?)?\??$`)
	decimalPattern  = regexp.MustCompile(`^[0-9]+(?:\.[0-9]{1,6})?$`)
	bitratePattern  = regexp.MustCompile(`^[1-9][0-9]{0,8}[kKmM]?$`)
	levelPattern    = regexp.MustCompile(`^[1-7](?:\.[0-3]|[0-3])?$`)
)

type option struct {
	name     string
	selector string
	value    string
}

func validateFlags(flags string) error {
	if len(flags) > 1000 || strings.IndexFunc(flags, unicode.IsControl) >= 0 {
		return errors.New("invalid_flags")
	}
	return ValidateArgs(strings.Fields(flags))
}

// ValidateArgs accepts only options between the monitor-selected input and
// output. The worker repeats this check, even for plans from a trusted monitor.
func ValidateArgs(args []string) error {
	_, err := parseArgs(args)
	return err
}

func parseArgs(args []string) ([]option, error) {
	if len(args) > 60 {
		return nil, errors.New("too_many_flags")
	}
	bytes := 0
	for _, arg := range args {
		bytes += len(arg) + 1
		if arg == "" || bytes > 1001 || strings.IndexFunc(arg, unicode.IsSpace) >= 0 || strings.IndexFunc(arg, unicode.IsControl) >= 0 {
			return nil, errors.New("invalid_flags")
		}
	}
	var options []option
	seen := make(map[string]bool)
	for i := 0; i < len(args); i++ {
		token := args[i]
		parts := selectorPattern.FindStringSubmatch(token)
		if parts == nil {
			return nil, errors.New("invalid_flag")
		}
		opt := option{name: parts[1], selector: strings.TrimPrefix(token, parts[1])}
		if seen[token] && token != "-map" {
			return nil, errors.New("duplicate_flag")
		}
		seen[token] = true
		if opt.name != "-shortest" {
			i++
			if i == len(args) {
				return nil, errors.New("missing_flag_value")
			}
			opt.value = args[i]
		}
		if !validOption(opt, parts[2]) {
			return nil, errors.New("invalid_flag_value")
		}
		for _, existing := range options {
			if conflict(existing, opt) {
				return nil, errors.New("incompatible_flags")
			}
		}
		options = append(options, opt)
	}
	for _, opt := range options {
		if encoder := parameterOwner[opt.name]; encoder != "" && !slices.ContainsFunc(options, func(o option) bool {
			return o.name == "-c" && o.value == encoder
		}) {
			return nil, errors.New("incompatible_encoder_params")
		}
	}
	return options, validateHardware(options)
}

var parameterOwner = map[string]string{
	"-x265-params": "libx265", "-x264-params": "libx264", "-aom-params": "libaom-av1",
	"-svtav1-params": "libsvtav1", "-vp9-params": "libvpx-vp9",
}

// A later option applies to every stream matched by its selector. Reject
// accidentally shadowed settings such as "-c:v libx265 -c copy".
func conflict(previous, next option) bool {
	covers := func(a, b string) bool { return a == b || strings.HasPrefix(b, a+":") }
	if previous.name == "-map" && next.name == "-map" {
		a, b := strings.TrimSuffix(previous.value, "?"), strings.TrimSuffix(next.value, "?")
		return covers(a, b) || covers(b, a)
	}
	if previous.name == next.name {
		return covers(next.selector, previous.selector)
	}
	if !covers(previous.selector, next.selector) && !covers(next.selector, previous.selector) {
		return false
	}
	return (oneOf(previous.name, "-vsync", "-fps_mode") && oneOf(next.name, "-vsync", "-fps_mode")) ||
		(oneOf(previous.name, "-crf", "-qp") && oneOf(next.name, "-crf", "-qp"))
}

func validOption(opt option, kind string) bool {
	value := opt.value
	switch opt.name {
	case "-map":
		return kind == "" && mappingPattern.MatchString(value)
	case "-c":
		return value == "copy" || (kind == "v" && videoEncoders[value] != "") || (kind == "a" && audioEncoders[value] != "")
	case "-threads":
		return (kind == "" || kind == "v" || kind == "a") && integer(value, 0, 256)
	case "-b":
		return (kind == "" || kind == "a" || kind == "v") && (bitratePattern.MatchString(value) || kind == "v" && value == "0")
	case "-q":
		return (kind == "" || kind == "a" || kind == "v") && decimal(value, 0, 63)
	case "-ac":
		return (kind == "" || kind == "a") && integer(value, 1, 32)
	case "-ar":
		return (kind == "" || kind == "a") && integer(value, 8000, 384000)
	case "-channel_layout":
		return (kind == "" || kind == "a") && oneOf(value, "mono", "stereo", "2.1", "3.0", "4.0", "5.0", "5.1", "5.1(side)", "7.1")
	case "-shortest":
		return kind == ""
	case "-movflags":
		return kind == "" && oneOf(value, "faststart", "+faststart", "+use_metadata_tags", "+faststart+use_metadata_tags")
	case "-vsync":
		return kind == "" && oneOf(value, "passthrough", "cfr", "vfr", "auto", "0", "1", "2")
	}

	if kind != "" && kind != "v" {
		return false
	}
	switch opt.name {
	case "-crf":
		return decimal(value, 0, 63)
	case "-global_quality":
		return integer(value, 1, 255)
	case "-cq":
		return integer(value, 1, 51)
	case "-qp":
		return integer(value, 0, 63)
	case "-g":
		return integer(value, 1, 100000)
	case "-enc_time_base":
		return kind == "v" && value == "demux"
	case "-fps_mode":
		return oneOf(value, "passthrough", "cfr", "vfr", "auto")
	case "-r":
		rate := frameRate(value)
		return decimal(value, 0.01, 240) || (rate >= 0.01 && rate <= 240)
	case "-preset":
		return oneOf(value, "ultrafast", "superfast", "veryfast", "faster", "fast", "medium", "slow", "slower", "veryslow", "placebo", "p1", "p2", "p3", "p4", "p5", "p6", "p7") || integer(value, 0, 13)
	case "-pix_fmt":
		return oneOf(value, "yuv420p", "yuv422p", "yuv444p", "yuv420p10le", "yuv422p10le", "yuv444p10le", "yuv420p12le", "yuv422p12le", "yuv444p12le", "nv12", "p010le")
	case "-profile":
		return oneOf(value, "baseline", "main", "main10", "mainstillpicture", "high", "high10", "high422", "high444", "rext", "0", "1", "2", "3")
	case "-level":
		return levelPattern.MatchString(value)
	case "-tune":
		return oneOf(value, "film", "animation", "grain", "stillimage", "fastdecode", "zerolatency", "psnr", "ssim", "hq", "ll", "ull", "lossless")
	case "-x265-params", "-x264-params", "-svtav1-params", "-aom-params", "-vp9-params":
		return opt.selector == "" && safeEncoderParams(opt.name, value)
	}
	return false
}

func oneOf(value string, options ...string) bool {
	return slices.Contains(options, value)
}

func integer(value string, min, max int) bool {
	n, err := strconv.ParseUint(value, 10, 32)
	return err == nil && n >= uint64(min) && n <= uint64(max)
}

func decimal(value string, min, max float64) bool {
	if !decimalPattern.MatchString(value) {
		return false
	}
	n, err := strconv.ParseFloat(value, 64)
	return err == nil && !math.IsNaN(n) && n >= min && n <= max
}

// Encoder-specific dictionaries can contain file and report options. Accept
// only individually reviewed scalar parameters with bounded value domains.
func safeEncoderParams(name, value string) bool {
	seen := make(map[string]bool)
	for _, entry := range strings.Split(value, ":") {
		key, raw, ok := strings.Cut(entry, "=")
		if !ok || seen[key] || !encoderParamAllowed(name, key) {
			return false
		}
		seen[key] = true
		switch key {
		case "lossless", "sao", "cutree", "repeat-headers", "open-gop", "aq-motion", "enable-overlays", "enable-tf", "row-mt":
			if !oneOf(raw, "0", "1") {
				return false
			}
		case "keyint", "min-keyint":
			if !integer(raw, 1, 100000) {
				return false
			}
		case "aq-mode", "tune":
			if !integer(raw, 0, 4) {
				return false
			}
		case "pools":
			if raw != "none" && !integer(raw, 0, 64) {
				return false
			}
		case "bframes", "ref", "frame-threads", "lp":
			if !integer(raw, 0, 64) {
				return false
			}
		case "aq-strength", "psy-rd", "psy-rdoq":
			if !decimal(raw, 0, 10) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func encoderParamAllowed(name, key string) bool {
	switch name {
	case "-x264-params":
		return oneOf(key, "keyint", "min-keyint", "repeat-headers", "open-gop", "aq-mode", "aq-strength", "psy-rd", "bframes", "ref")
	case "-x265-params":
		return oneOf(key, "lossless", "sao", "cutree", "aq-motion", "psy-rdoq", "frame-threads", "pools") || encoderParamAllowed("-x264-params", key)
	case "-svtav1-params":
		return oneOf(key, "lp", "tune", "aq-mode", "enable-overlays", "enable-tf", "keyint")
	case "-aom-params", "-vp9-params":
		return oneOf(key, "row-mt", "aq-mode", "lossless")
	}
	return false
}
