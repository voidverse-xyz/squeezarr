package media

import (
	"errors"
	"path"
	"slices"
	"strconv"
	"strings"
)

// Plan is the immutable policy snapshot for one attempt. Args contains only
// typed and validated output options. The executor owns paths and global flags.
type Plan struct {
	RequireBT709      bool          `json:"requireBT709,omitempty"`
	Verification      *Verification `json:"verification,omitempty"`
	Acceleration      *Acceleration `json:"acceleration,omitempty"`
	DeviceID          string        `json:"deviceId,omitempty"`
	ProfileID         string        `json:"profileId"`
	OutputMode        string        `json:"outputMode"`
	Prefix            string        `json:"prefix"`
	Suffix            string        `json:"suffix"`
	Extension         string        `json:"extension"`
	Format            string        `json:"format"`
	Args              []string      `json:"args"`
	Encoder           string        `json:"encoder"`
	RequiredEncoders  []string      `json:"requiredEncoders"`
	Filters           []string      `json:"filters"`
	DeleteOnReject    bool          `json:"deleteOnReject"`
	MinSavingsBytes   int64         `json:"minSavingsBytes,string"`
	MinSavingsPercent float64       `json:"minSavingsPercent"`
	RequireSDRH264    bool          `json:"requireSdrH264"`
	Fallback          bool          `json:"fallback"`
}

var errIncompatibleFallback = errors.New("incompatible_fallback")

func BuildPlan(p Profile, filename string, facts Facts) (Plan, error) {
	primary, _, err := buildPlans(p, filename, facts)
	return primary, err
}

// BuildFallbackPlan remains separate so the scheduler must explicitly choose
// and record the plan it dispatches. Both plans must work for this source.
func BuildFallbackPlan(p Profile, filename string, facts Facts) (Plan, error) {
	if !HasFallback(p) {
		return Plan{}, errors.New("fallback_disabled")
	}
	_, fallback, err := buildPlans(p, filename, facts)
	return fallback, err
}

func buildPlans(p Profile, filename string, facts Facts) (Plan, Plan, error) {
	profile, err := compileProfile(p)
	if err != nil {
		return Plan{}, Plan{}, err
	}
	if d := profile.matchRules(filename, facts); !d.Matched {
		return Plan{}, Plan{}, errors.New(d.Reasons[0])
	}
	return profile.plans(filename, facts)
}

func (p compiledProfile) plans(filename string, facts Facts) (Plan, Plan, error) {
	ext := normalizeExtension(path.Ext(filename))
	plan := Plan{
		RequireBT709: p.RequireBT709, Verification: p.Verification, Acceleration: p.Acceleration, ProfileID: p.ID, OutputMode: p.OutputMode, Extension: ext, Filters: slices.Clone(p.Filters),
		DeleteOnReject: p.DeleteOnReject, MinSavingsBytes: p.Rules.MinSavingsBytes,
		MinSavingsPercent: p.Rules.MinSavingsPercent, RequireSDRH264: p.RequireSDRH264,
	}
	if p.OutputMode == Adjacent {
		plan.Prefix, plan.Suffix = p.Prefix, p.Suffix
		if p.OutputExtension != "" {
			plan.Extension = normalizeExtension(p.OutputExtension)
		}
		if p.Prefix == "" && p.Suffix == "" && plan.Extension == ext {
			return Plan{}, Plan{}, errors.New("output_is_source")
		}
	}
	format, err := Muxer(plan.Extension)
	if err != nil {
		return Plan{}, Plan{}, err
	}
	plan.Format = format
	primary, before, err := p.primary.apply(plan, facts.Streams)
	if err != nil {
		return Plan{}, Plan{}, err
	}
	if p.Acceleration != nil {
		// A queued universal policy carries no executable flags. Only
		// Resolve can bind it to a verified device or software format.
		if !HasFallback(p.Profile) {
			return plan, Plan{}, nil
		}
		fallback := plan
		fallback.Fallback = true
		return plan, fallback, nil
	}
	if !HasFallback(p.Profile) {
		return primary, Plan{}, nil
	}
	fallback, after, err := p.fallback.apply(plan, facts.Streams)
	if err != nil || primary.Encoder == fallback.Encoder || !compatibleTracks(before, after) {
		return Plan{}, Plan{}, errIncompatibleFallback
	}
	fallback.Fallback = true
	return primary, fallback, nil
}

func (flags compiledFlags) apply(plan Plan, streams []Stream) (Plan, []trackPlan, error) {
	if plan.Format != "mp4" && plan.Format != "mov" && slices.Contains(flags.args, "-movflags") {
		return Plan{}, nil, errors.New("incompatible_muxer_flags")
	}
	tracks, err := resolveTracks(flags.options, streams)
	if err != nil {
		return Plan{}, nil, err
	}
	for _, t := range tracks {
		if t.input.Type == "video" && t.input.Disposition["attached_pic"] == 0 {
			plan.Args = slices.Clone(flags.args)
			plan.RequiredEncoders = RequiredEncoders(plan.Args)
			plan.Encoder = t.encoder
			return plan, tracks, nil
		}
	}
	return Plan{}, nil, errors.New("missing_video")
}

// RequiredEncoders returns all explicit encoder selections in a validated
// argument list. The primary video encoder alone cannot describe secondary
// audio/video tracks or audio-only conversions of a copied video.
func RequiredEncoders(args []string) []string {
	encoders := []string{}
	for i, arg := range args {
		if i+1 >= len(args) || (arg != "-c" && !strings.HasPrefix(arg, "-c:")) {
			continue
		}
		encoder := args[i+1]
		if encoder != "copy" && !slices.Contains(encoders, encoder) {
			encoders = append(encoders, encoder)
		}
	}
	return encoders
}

func compatibleTracks(before, after []trackPlan) bool {
	if len(before) != len(after) {
		return false
	}
	for i, a := range before {
		b := after[i]
		if a.input.Index != b.input.Index || a.frameRate != b.frameRate ||
			decodedFormat(a.pixelFormat) != decodedFormat(b.pixelFormat) ||
			a.channels != b.channels || a.layout != b.layout || a.sampleRate != b.sampleRate {
			return false
		}
		if a.encoder != b.encoder && (a.input.Type != "video" || videoEncoders[a.encoder] != videoEncoders[b.encoder]) {
			return false
		}
	}
	return true
}

// Explicitly preserve unspecified streams instead of relying on FFmpeg's
// automatic single-track selection and container-specific default encoders.
func preserveTracks(args []string) []string {
	var defaults []string
	if !slices.Contains(args, "-map") {
		defaults = append(defaults, "-map", "0")
	}
	if !slices.Contains(args, "-c") {
		defaults = append(defaults, "-c", "copy")
	}
	return append(defaults, args...)
}

type trackPlan struct {
	input       Stream
	encoder     string
	pixelFormat string
	frameRate   float64
	channels    int
	layout      string
	sampleRate  int64
}

var streamKinds = map[string]string{"video": "v", "audio": "a", "subtitle": "s", "data": "d", "attachment": "t"}

func expectedTracks(args []string, streams []Stream) ([]trackPlan, error) {
	options, err := parseArgs(args)
	if err != nil {
		return nil, err
	}
	return resolveTracks(options, streams)
}

func resolveTracks(options []option, streams []Stream) ([]trackPlan, error) {
	inputs, err := mappedStreams(options, streams)
	if err != nil {
		return nil, err
	}

	tracks := make([]trackPlan, len(inputs))
	ordinals := make(map[string]int)
	applied := make([]bool, len(options))
	for i, s := range inputs {
		kind := streamKinds[s.Type]
		if kind == "" || s.Codec == "" {
			return nil, errors.New("unsupported_stream")
		}
		selector := ":" + kind
		numbered := selector + ":" + strconv.Itoa(ordinals[kind])
		ordinals[kind]++

		t := trackPlan{input: s}
		for j, opt := range options {
			if opt.selector != "" && opt.selector != selector && opt.selector != numbered {
				continue
			}
			applied[j] = true
			switch opt.name {
			case "-c":
				t.encoder = opt.value
			case "-pix_fmt":
				t.pixelFormat = opt.value
			case "-r":
				t.frameRate = frameRate(opt.value)
				if t.frameRate == 0 {
					t.frameRate, _ = strconv.ParseFloat(opt.value, 64)
				}
			case "-ac":
				t.channels, _ = strconv.Atoi(opt.value)
			case "-ar":
				t.sampleRate, _ = strconv.ParseInt(opt.value, 10, 64)
			case "-channel_layout":
				t.layout = opt.value
			}
		}
		if err := validateTrack(t); err != nil {
			return nil, err
		}
		tracks[i] = t
	}
	for i, opt := range options {
		if !applied[i] && strings.Count(opt.selector, ":") == 2 {
			return nil, errors.New("unmatched_stream_selector")
		}
	}
	return tracks, nil
}

func validateTrack(t trackPlan) error {
	if t.encoder == "" {
		return errors.New("missing_encoder")
	}
	if t.input.Disposition["attached_pic"] != 0 && t.encoder != "copy" {
		return errors.New("unsafe_cover_art_conversion")
	}
	if Backend(t.encoder) != "cpu" && t.pixelFormat == "" && decodedFormat(t.input.PixelFormat) != "yuv420p" {
		return errors.New("explicit_pixel_format_required")
	}
	if t.encoder == "copy" {
		if t.input.Type == "audio" && (t.channels != 0 || t.sampleRate != 0 || t.layout != "") {
			return errors.New("incompatible_audio_copy")
		}
		if t.input.Type == "video" && (t.pixelFormat != "" || t.frameRate != 0) {
			return errors.New("incompatible_video_copy")
		}
	}
	return nil
}

func mappedStreams(options []option, streams []Stream) ([]Stream, error) {
	// Only one input is permitted. Resolve every selector to the actual input
	// order, then reject missing or duplicated tracks before any encoding work.
	var mapped []Stream
	seen := make(map[int]bool)
	for _, opt := range options {
		if opt.name != "-map" {
			continue
		}
		optional := strings.HasSuffix(opt.value, "?")
		spec := strings.TrimSuffix(opt.value, "?")
		before := len(mapped)
		ordinals := make(map[string]int)
		for _, s := range streams {
			kind := streamKinds[s.Type]
			selector := "0:" + kind
			numbered := selector + ":" + strconv.Itoa(ordinals[kind])
			ordinals[kind]++
			if spec != "0" && spec != selector && spec != numbered {
				continue
			}
			if seen[s.Index] {
				return nil, errors.New("duplicate_mapping")
			}
			seen[s.Index] = true
			mapped = append(mapped, s)
		}
		if !optional && before == len(mapped) {
			return nil, errors.New("empty_mapping")
		}
	}
	if len(mapped) != len(streams) {
		return nil, errors.New("unmapped_stream")
	}
	return mapped, nil
}
