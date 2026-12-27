package media

import (
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const (
	Adjacent          = "adjacent"
	Overwrite         = "overwrite"
	AcceptMinimalSize = "accept-minimal-size"
	SameFile          = "same-file"
)

type Profile struct {
	RequireBT709    bool          `json:"requireBT709,omitempty"`
	Verification    *Verification `json:"verification,omitempty"`
	Acceleration    *Acceleration `json:"acceleration,omitempty"`
	ID              string        `json:"id"`
	Name            string        `json:"name"`
	Enabled         bool          `json:"enabled"`
	IsDefault       bool          `json:"isDefault"`
	Priority        int           `json:"priority"`
	CreatedAt       int64         `json:"createdAt"`
	FileExtensions  []string      `json:"fileExtensions"`
	MatchPattern    string        `json:"matchPattern"`
	RequireSDRH264  bool          `json:"requireSdrH264"`
	Flags           string        `json:"flags"`
	OutputMode      string        `json:"outputMode"`
	Prefix          string        `json:"prefix"`
	Suffix          string        `json:"suffix"`
	OutputExtension string        `json:"outputExtension"`
	Filters         []string      `json:"filters"`
	DeleteOnReject  bool          `json:"deleteOnReject"`
	Rules           Rules         `json:"rules"`
	FallbackFlags   string        `json:"fallbackFlags,omitempty"`
}

// Rules are conjunctive. Alternatives within one list are disjunctive.
// A zero bound means unbounded. A nil presence predicate accepts either value.
type Rules struct {
	ExcludePattern     string   `json:"excludePattern,omitempty"`
	Containers         []string `json:"containers,omitempty"`
	VideoCodecs        []string `json:"videoCodecs,omitempty"`
	ExcludeVideoCodecs []string `json:"excludeVideoCodecs,omitempty"`
	AudioCodecs        []string `json:"audioCodecs,omitempty"`
	Colors             []string `json:"colors,omitempty"`
	BitDepths          []int    `json:"bitDepths,omitempty"`
	MinWidth           int      `json:"minWidth,omitempty"`
	MaxWidth           int      `json:"maxWidth,omitempty"`
	MinHeight          int      `json:"minHeight,omitempty"`
	MaxHeight          int      `json:"maxHeight,omitempty"`
	MinBitrate         int64    `json:"minBitrate,omitempty"`
	MaxBitrate         int64    `json:"maxBitrate,omitempty"`
	MinBytes           int64    `json:"minBytes,omitempty,string"`
	MaxBytes           int64    `json:"maxBytes,omitempty,string"`
	MinDurationMS      int64    `json:"minDurationMs,omitempty"`
	MaxDurationMS      int64    `json:"maxDurationMs,omitempty"`
	Languages          []string `json:"languages,omitempty"`
	HasSubtitles       *bool    `json:"hasSubtitles,omitempty"`
	SubtitleLanguages  []string `json:"subtitleLanguages,omitempty"`
	ForcedSubtitles    *bool    `json:"forcedSubtitles,omitempty"`
	AllowUnknown       bool     `json:"allowUnknown,omitempty"`
	MinSavingsBytes    int64    `json:"minSavingsBytes,omitempty,string"`
	MinSavingsPercent  float64  `json:"minSavingsPercent,omitempty"`
}

// Builtins returns independent presets so an installation can apply its own
// enable overrides without changing the shared defaults.
func Builtins() []Profile {
	return []Profile{
		{
			ID: "default-hevc", Name: "H.265 + AAC", IsDefault: true, Enabled: true, Priority: 10,
			FileExtensions: []string{}, OutputMode: Adjacent, Suffix: ".hevc", OutputExtension: "mkv",
			Flags:   "-map 0 -c:v libx265 -crf 26 -preset slow -c:a aac -b:a 192k -c:s copy",
			Filters: []string{AcceptMinimalSize},
		},
		{
			ID: "default-av1", Name: "AV1 + Opus", IsDefault: true, Priority: 20,
			FileExtensions: []string{}, OutputMode: Adjacent, Suffix: ".av1", OutputExtension: "mkv",
			Flags:   "-map 0 -c:v libsvtav1 -crf 30 -preset 6 -c:a libopus -c:s copy",
			Filters: []string{AcceptMinimalSize},
		},
		{
			ID: "default-hevc-lossless", Name: "H.265 (lossless)", IsDefault: true, Priority: 30,
			FileExtensions: []string{}, OutputMode: Adjacent, Suffix: ".lossless", OutputExtension: "mkv",
			Flags:   "-map 0 -c:v libx265 -x265-params lossless=1 -preset medium -c:a flac -c:s copy",
			Filters: []string{},
		},
	}
}

// Templates are offered in the profile editor without changing installed rules.
func Templates() []Profile {
	amd := Profile{
		ID: "amd-hevc-10", Name: "AMD VA-API · HEVC 10-bit", Priority: 5,
		RequireSDRH264: true, FileExtensions: []string{"mkv"},
		Rules:      Rules{Containers: []string{"matroska"}},
		OutputMode: Adjacent, Suffix: ".hevc", OutputExtension: "mkv",
		Flags:   "-map 0 -c copy -c:v hevc_vaapi -qp 24 -pix_fmt:v p010le",
		Filters: []string{AcceptMinimalSize},
	}
	qp := 26
	balanced := Profile{
		ID: "balanced-hevc", Name: "Balanced HEVC — Compatibility & Quality", Priority: 5,
		FileExtensions: []string{"mkv"}, RequireSDRH264: true, RequireBT709: true,
		OutputMode: Overwrite, DeleteOnReject: true, Filters: []string{AcceptMinimalSize},
		Rules:        Rules{Containers: []string{"matroska"}, MinSavingsPercent: 25},
		Acceleration: &Acceleration{Mode: "hardware", Codec: "hevc", BitDepth: 8, Quality: &EncoderQuality{VAAPIQP: &qp}},
		Verification: &Verification{MinSSIM: 0.94, MinSampleSSIM: 0.88},
	}
	return append(ProductionProfiles(), balanced, amd)
}

// ProductionProfiles is an explicit opt-in. Never append it to a fresh install
// automatically, since the rules permit replacement after verification.
func ProductionProfiles() []Profile {
	strict := func(id, name, directory, crf string) Profile {
		return Profile{
			ID: id, Name: name, Enabled: true, Priority: 10, RequireSDRH264: true,
			FileExtensions: []string{"mkv"}, MatchPattern: "^/data/" + directory + "/",
			Rules: Rules{Containers: []string{"matroska"}}, OutputMode: Overwrite,
			Flags:   "-map 0 -c copy -c:v libx265 -crf " + crf + " -preset slow -pix_fmt yuv420p10le -threads 2",
			Filters: []string{AcceptMinimalSize}, DeleteOnReject: true,
		}
	}
	return []Profile{
		strict("movies-sdr-h264", "Movies · HEVC 10-bit", "movies", "20"),
		strict("tv-sdr-h264", "TV · HEVC 10-bit", "tv", "22"),
	}
}

var (
	profileID        = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	extensionPattern = regexp.MustCompile(`^\.?[a-zA-Z0-9]{1,16}$`)
	factToken        = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,48}$`)
)

func ValidateProfile(profile Profile) error {
	_, err := compileProfile(profile)
	return err
}

func validNamePart(s string) bool {
	return len(s) <= 128 && !strings.ContainsAny(s, "/\\:") && !strings.Contains(s, "..") &&
		strings.IndexFunc(s, unicode.IsControl) < 0
}

func validateProfileFields(p Profile) error {
	if !profileID.MatchString(p.ID) || strings.TrimSpace(p.Name) == "" || len(p.Name) > 200 || strings.IndexFunc(p.Name, unicode.IsControl) >= 0 {
		return errors.New("invalid_profile_identity")
	}
	if p.Priority < 0 || p.Priority > 999 || p.CreatedAt < 0 {
		return errors.New("invalid_priority")
	}
	if p.OutputMode != Adjacent && p.OutputMode != Overwrite {
		return errors.New("invalid_output_mode")
	}
	if !validNamePart(p.Prefix) || !validNamePart(p.Suffix) {
		return errors.New("invalid_output_name")
	}
	if p.OutputExtension != "" {
		if _, err := Muxer(p.OutputExtension); err != nil {
			return err
		}
	}
	if len(p.FileExtensions) > 128 {
		return errors.New("invalid_extensions")
	}
	for _, ext := range p.FileExtensions {
		if !extensionPattern.MatchString(ext) {
			return errors.New("invalid_extensions")
		}
	}
	if len(p.Filters) > 2 || (len(p.Filters) == 2 && p.Filters[0] == p.Filters[1]) {
		return errors.New("invalid_filters")
	}
	for _, filter := range p.Filters {
		if filter != AcceptMinimalSize && filter != SameFile {
			return errors.New("invalid_filters")
		}
	}
	if err := validateRules(p.Rules); err != nil {
		return err
	}
	if p.Verification != nil && !p.Verification.valid() {
		return errors.New("invalid_verification")
	}
	if p.Acceleration != nil && !p.Acceleration.validQuality() {
		return errors.New("invalid_quality")
	}
	if p.Acceleration != nil && (!p.Acceleration.valid() || p.Flags != "" || p.FallbackFlags != "") {
		return errors.New("invalid_acceleration")
	}
	if err := validateFlags(p.Flags); err != nil {
		return err
	}
	if p.FallbackFlags != "" {
		if err := validateFlags(p.FallbackFlags); err != nil {
			return errors.New("invalid_fallback_flags")
		}
	}
	return nil
}

func validRange[T int | int64](min, max T) bool {
	return min >= 0 && max >= 0 && (max == 0 || max >= min)
}

func validateRules(r Rules) error {
	for _, options := range [][]string{r.Containers, r.VideoCodecs, r.ExcludeVideoCodecs, r.AudioCodecs, r.Languages, r.SubtitleLanguages} {
		if len(options) > 128 {
			return errors.New("invalid_rule_list")
		}
		for _, option := range options {
			if !factToken.MatchString(option) {
				return errors.New("invalid_rule_value")
			}
		}
	}
	if len(r.Colors) > 4 || len(r.BitDepths) > 32 {
		return errors.New("invalid_rule_list")
	}
	for _, color := range r.Colors {
		if !slices.Contains([]string{"sdr", "hdr", "unknown"}, color) {
			return errors.New("invalid_color")
		}
	}
	for _, depth := range r.BitDepths {
		if depth < 1 || depth > 64 {
			return errors.New("invalid_bit_depth")
		}
	}
	if !validRange(r.MinWidth, r.MaxWidth) || !validRange(r.MinHeight, r.MaxHeight) ||
		!validRange(r.MinBytes, r.MaxBytes) || !validRange(r.MinBitrate, r.MaxBitrate) ||
		!validRange(r.MinDurationMS, r.MaxDurationMS) {
		return errors.New("invalid_rule_range")
	}
	if r.MinSavingsBytes < 0 || r.MinSavingsPercent < 0 || r.MinSavingsPercent > 100 || math.IsNaN(r.MinSavingsPercent) {
		return errors.New("invalid_savings")
	}
	if r.HasSubtitles != nil && !*r.HasSubtitles && (len(r.SubtitleLanguages) != 0 || (r.ForcedSubtitles != nil && *r.ForcedSubtitles)) {
		return errors.New("invalid_subtitles")
	}
	return nil
}
