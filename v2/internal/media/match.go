package media

import (
	"cmp"
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"
)

type Decision struct {
	ProfileID string   `json:"profileId"`
	Matched   bool     `json:"matched"`
	Reasons   []string `json:"reasons"`
}

// Matcher validates once per settings revision. Treat the supplied profiles
// and nested slices as immutable for the lifetime of this matcher.
type Matcher struct {
	profiles []compiledProfile
}

type compiledProfile struct {
	Profile
	include  *regexp.Regexp
	exclude  *regexp.Regexp
	primary  compiledFlags
	fallback compiledFlags
}

type compiledFlags struct {
	args    []string
	options []option
}

func Compile(profiles []Profile) (*Matcher, error) {
	matcher := &Matcher{profiles: make([]compiledProfile, 0, len(profiles))}
	seen := make(map[string]bool)
	for _, p := range profiles {
		if seen[p.ID] {
			return nil, errors.New("duplicate_profile_id")
		}
		seen[p.ID] = true
		compiled, err := compileProfile(p)
		if err != nil {
			return nil, err
		}
		matcher.profiles = append(matcher.profiles, compiled)
	}
	slices.SortStableFunc(matcher.profiles, func(a, b compiledProfile) int {
		if result := cmp.Compare(a.Priority, b.Priority); result != 0 {
			return result
		}
		return cmp.Compare(a.CreatedAt, b.CreatedAt)
	})
	return matcher, nil
}

func compileProfile(p Profile) (compiledProfile, error) {
	if err := validateProfileFields(p); err != nil {
		return compiledProfile{}, err
	}
	include, err := compilePattern(p.MatchPattern)
	if err != nil {
		return compiledProfile{}, err
	}
	exclude, err := compilePattern(p.Rules.ExcludePattern)
	if err != nil {
		return compiledProfile{}, err
	}
	flags, fallback := p.Flags, p.FallbackFlags
	if a := p.Acceleration; a != nil {
		// Universal profiles share the same track mapping. Validate the
		// requested codec and depth without choosing a worker backend.
		flags = strings.Join(a.args(softwareEncoder[a.Codec]), " ")
	}
	primary, err := compileFlags(flags)
	if err != nil {
		return compiledProfile{}, err
	}
	profile := compiledProfile{Profile: p, include: include, exclude: exclude, primary: primary}
	if fallback != "" {
		profile.fallback, err = compileFlags(fallback)
		if err != nil {
			return compiledProfile{}, errors.New("invalid_fallback_flags")
		}
	}
	return profile, nil
}

func compileFlags(flags string) (compiledFlags, error) {
	args := preserveTracks(strings.Fields(flags))
	options, err := parseArgs(args)
	return compiledFlags{args: args, options: options}, err
}

func compilePattern(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, nil
	}
	if len(pattern) > 500 {
		return nil, errors.New("invalid_path_pattern")
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, errors.New("invalid_path_pattern")
	}
	return re, nil
}

func Match(profile Profile, filename string, facts Facts) Decision {
	return Preview([]Profile{profile}, filename, facts)[0]
}

func Preview(profiles []Profile, filename string, facts Facts) []Decision {
	matcher, err := Compile(profiles)
	if err == nil {
		return matcher.Preview(filename, facts)
	}
	// Never silently drop an invalid rule, including a competing overwrite.
	decisions := make([]Decision, len(profiles))
	for i, p := range profiles {
		decisions[i] = Decision{ProfileID: p.ID, Reasons: []string{"invalid_profile"}}
	}
	return decisions
}

// Preview evaluates the same rules used at dispatch. Two applicable overwrite
// profiles require explicit resolution before either may claim the original.
func (m *Matcher) Preview(filename string, facts Facts) []Decision {
	decisions := make([]Decision, len(m.profiles))
	var overwrites []int
	for i, p := range m.profiles {
		decisions[i] = p.matchRules(filename, facts)
		if !decisions[i].Matched {
			continue
		}
		// A broken fallback must not grant a competing profile permission
		// to replace this source. Count matches before validating plans.
		if p.OutputMode == Overwrite {
			overwrites = append(overwrites, i)
		}
		if _, _, err := p.plans(filename, facts); err != nil {
			reason := "invalid_profile"
			if errors.Is(err, errIncompatibleFallback) {
				reason = errIncompatibleFallback.Error()
			}
			decisions[i].Matched = false
			decisions[i].Reasons = []string{reason}
		}
	}
	if len(overwrites) > 1 {
		for _, i := range overwrites {
			if decisions[i].Matched {
				decisions[i].Matched = false
				decisions[i].Reasons = []string{"overwrite_conflict"}
			}
		}
	}
	return decisions
}

func (p compiledProfile) matchRules(filename string, f Facts) Decision {
	decision := Decision{ProfileID: p.ID, Reasons: []string{}}
	r := p.Rules
	switch {
	case !p.Enabled:
		decision.Reasons = append(decision.Reasons, "disabled")
	case p.exclude != nil && p.exclude.MatchString(filename):
		decision.Reasons = append(decision.Reasons, "excluded_path")
	case excludesVideo(r.ExcludeVideoCodecs, f):
		decision.Reasons = append(decision.Reasons, "excluded_codec")
	default:
		if !matchesExtension(filename, p.FileExtensions) {
			decision.Reasons = append(decision.Reasons, "extension")
		}
		if p.include != nil && !p.include.MatchString(filename) {
			decision.Reasons = append(decision.Reasons, "path")
		}
		if p.RequireBT709 && !confirmedBT709(f.Streams) {
			decision.Reasons = append(decision.Reasons, "not_bt709")
		}
		if p.RequireSDRH264 && !strictSDRH264(f.Streams) {
			decision.Reasons = append(decision.Reasons, "strict_sdr_h264")
		}
		decision.matchFacts(f, r)
	}
	decision.Matched = len(decision.Reasons) == 0
	return decision
}

func matchesExtension(filename string, extensions []string) bool {
	if len(extensions) == 0 {
		return true
	}
	ext := path.Ext(filename)
	for _, candidate := range extensions {
		if strings.EqualFold(ext, "."+strings.TrimPrefix(candidate, ".")) {
			return true
		}
	}
	return false
}

func containsToken(values []string, token string) bool {
	return slices.ContainsFunc(values, func(value string) bool { return strings.EqualFold(value, token) })
}

func excludesVideo(codecs []string, f Facts) bool {
	if len(codecs) == 0 {
		return false
	}
	return containsToken(codecs, f.Codec) || slices.ContainsFunc(f.Streams, func(s Stream) bool {
		return s.Type == "video" && s.Disposition["attached_pic"] == 0 && containsToken(codecs, s.Codec)
	})
}

// The production predicate is intentionally independent of AllowUnknown and
// derived summary fields. Extra video and attached artwork are disqualifying.
func strictSDRH264(streams []Stream) bool {
	found := false
	for _, s := range streams {
		if s.Type != "video" {
			continue
		}
		if found || s.Codec != "h264" || s.Disposition["attached_pic"] != 0 ||
			s.PixelFormat != "yuv420p" || s.BitDepth != 8 || s.Transfer != "bt709" ||
			(s.Primaries != "" && s.Primaries != "bt709") || (s.Space != "" && s.Space != "bt709") {
			return false
		}
		for _, kind := range s.SideData {
			if kind != "Display Matrix" {
				return false
			}
		}
		found = true
	}
	return found
}

func (d *Decision) matchFacts(f Facts, r Rules) {
	unknown := false
	check := func(reason string, ok, missing bool) {
		if !ok {
			d.Reasons = append(d.Reasons, reason)
			unknown = unknown || missing
		}
	}
	// Container, primary codec and HDR gates never inherit optional unknowns.
	if len(r.Containers) > 0 {
		check("container", containsToken(r.Containers, f.Container), f.Container == "")
	}
	if len(r.VideoCodecs) > 0 || len(r.ExcludeVideoCodecs) > 0 {
		check("video_codec", f.Codec != "" && (len(r.VideoCodecs) == 0 || containsToken(r.VideoCodecs, f.Codec)), f.Codec == "")
	}
	if len(r.Colors) > 0 {
		check("color", slices.Contains(r.Colors, f.Color), f.Color == "unknown" || f.Color == "")
	}
	if len(r.BitDepths) > 0 {
		check("bit_depth", slices.Contains(r.BitDepths, f.BitDepth), f.BitDepth == 0)
	}
	within := func(reason string, value, min, max int64) {
		if min == 0 && max == 0 {
			return
		}
		if value == 0 && r.AllowUnknown {
			return
		}
		check(reason, value > 0 && value >= min && (max == 0 || value <= max), value == 0)
	}
	within("width", int64(f.Width), int64(r.MinWidth), int64(r.MaxWidth))
	within("height", int64(f.Height), int64(r.MinHeight), int64(r.MaxHeight))
	within("size", f.Bytes, r.MinBytes, r.MaxBytes)
	within("duration", f.DurationMS, r.MinDurationMS, r.MaxDurationMS)
	within("bitrate", f.Bitrate, r.MinBitrate, r.MaxBitrate)

	track := func(reason, kind string, values []string, codec bool) {
		if len(values) == 0 {
			return
		}
		missing := false
		for _, s := range f.Streams {
			if s.Type != kind {
				continue
			}
			value := s.Language
			if codec {
				value = s.Codec
			}
			if containsToken(values, value) {
				return
			}
			if value == "" || value == "und" || value == "unknown" {
				missing = true
			}
		}
		check(reason, missing && r.AllowUnknown, missing)
	}
	track("audio_codec", "audio", r.AudioCodecs, true)
	track("language", "audio", r.Languages, false)
	track("subtitle_language", "subtitle", r.SubtitleLanguages, false)
	if r.HasSubtitles != nil || r.ForcedSubtitles != nil {
		present, forced := false, false
		for _, s := range f.Streams {
			if s.Type == "subtitle" {
				present = true
				forced = forced || s.Disposition["forced"] != 0
			}
		}
		if r.HasSubtitles != nil {
			check("subtitles", present == *r.HasSubtitles, false)
		}
		if r.ForcedSubtitles != nil {
			check("subtitle_forced", forced == *r.ForcedSubtitles, false)
		}
	}
	if unknown {
		d.Reasons = append(d.Reasons, "unknown_metadata")
	}
}
