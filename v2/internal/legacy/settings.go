package legacy

import (
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"squeezarr/v2/internal/media"
)

// Source-version presets are frozen here. A later change to v2 defaults
// must not silently reinterpret a historical enabled override.
func presets() []media.Profile {
	return []media.Profile{
		{ID: "default-hevc", Name: "H.265 + AAC", IsDefault: true, Enabled: true, Priority: 10,
			FileExtensions: []string{}, OutputMode: media.Adjacent, Suffix: ".hevc", OutputExtension: "mkv",
			Flags:   "-map 0 -c:v libx265 -crf 26 -preset slow -c:a aac -b:a 192k -c:s copy",
			Filters: []string{media.AcceptMinimalSize}},
		{ID: "default-av1", Name: "AV1 + Opus", IsDefault: true, Priority: 20,
			FileExtensions: []string{}, OutputMode: media.Adjacent, Suffix: ".av1", OutputExtension: "mkv",
			Flags:   "-map 0 -c:v libsvtav1 -crf 30 -preset 6 -c:a libopus -c:s copy",
			Filters: []string{media.AcceptMinimalSize}},
		{ID: "default-hevc-lossless", Name: "H.265 (lossless)", IsDefault: true, Priority: 30,
			FileExtensions: []string{}, OutputMode: media.Adjacent, Suffix: ".lossless", OutputExtension: "mkv",
			Flags: "-map 0 -c:v libx265 -x265-params lossless=1 -preset medium -c:a flac -c:s copy", Filters: []string{}},
	}
}

type override struct {
	ID      string `json:"id"`
	Enabled *bool  `json:"enabled"`
}

type legacySettings struct {
	Extensions []string          `json:"videoExtensions"`
	Interval   integer           `json:"autoScanIntervalMinutes"`
	Paused     bool              `json:"processingPaused"`
	Overrides  []json.RawMessage `json:"builtinOverrides"`
	Custom     []json.RawMessage `json:"transcodeSettings"`
}

type custom struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Default        bool     `json:"isDefault"`
	Enabled        bool     `json:"enabled"`
	Priority       integer  `json:"priority"`
	Extensions     []string `json:"fileExtensions"`
	Pattern        string   `json:"matchPattern"`
	Strict         bool     `json:"requireSdrH264"`
	Flags          string   `json:"flags"`
	Mode           string   `json:"outputMode"`
	Prefix         string   `json:"prefix"`
	Suffix         string   `json:"suffix"`
	Extension      string   `json:"outputExtension"`
	Filters        []string `json:"filters"`
	DeleteOnReject bool     `json:"deleteOnReject"`
	CreatedAt      integer  `json:"createdAt"`
}

func (v custom) profile() media.Profile {
	return media.Profile{
		ID: v.ID, Name: v.Name, Enabled: v.Enabled, Priority: int(v.Priority), CreatedAt: int64(v.CreatedAt),
		FileExtensions: v.Extensions, MatchPattern: v.Pattern, RequireSDRH264: v.Strict,
		Flags: v.Flags, OutputMode: v.Mode, Prefix: v.Prefix, Suffix: v.Suffix, OutputExtension: v.Extension,
		Filters: v.Filters, DeleteOnReject: v.DeleteOnReject,
	}
}

var extension = regexp.MustCompile(`^[a-z0-9]{1,16}$`)

func (a *assessment) settings(doc Document, values fields) {
	if doc.ID != "main" {
		a.block("unexpected_settings_id", doc.ID)
		return
	}
	a.known(values, "settingsId videoExtensions autoScanIntervalMinutes processingPaused builtinOverrides transcodeSettings")
	stored := legacySettings{
		Extensions: []string{"mkv", "mp4", "avi", "mov", "ts", "m2ts", "wmv", "flv", "webm"},
		Interval:   60, Paused: true, Custom: []json.RawMessage{},
	}
	if json.Unmarshal(doc.Raw, &stored) != nil || stored.Interval > 1440 || stored.Extensions == nil ||
		len(stored.Extensions) > 128 || stored.Custom == nil || len(stored.Custom) > 128 {
		a.block("invalid_settings", "")
		return
	}
	a.Report.OriginalPause = stored.Paused
	builtins := presets()
	if !reflect.DeepEqual(builtins, media.Builtins()) {
		a.block("source_builtin_drift", "")
	}
	seen := map[string]bool{}
	for _, raw := range stored.Overrides {
		values, err := object(raw)
		var item override
		if err != nil || json.Unmarshal(raw, &item) != nil {
			a.block("invalid_builtin_override", "")
			continue
		}
		a.known(values, "id enabled")
		at := slices.IndexFunc(builtins, func(p media.Profile) bool { return p.ID == item.ID })
		if at < 0 || seen[item.ID] || item.Enabled == nil {
			a.block("invalid_builtin_override", item.ID)
			continue
		}
		seen[item.ID] = true
		builtins[at].Enabled = *item.Enabled
	}
	settings := Settings{Profiles: builtins, Interval: int(stored.Interval), Extensions: []string{}}
	for _, raw := range stored.Extensions {
		ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), ".")
		if !extension.MatchString(ext) {
			a.block("invalid_extension", raw)
			continue
		}
		if ext != raw {
			a.warn("extension_normalized", raw)
		}
		if slices.Contains(settings.Extensions, ext) {
			a.warn("duplicate_extension", raw)
			continue
		}
		settings.Extensions = append(settings.Extensions, ext)
	}
	for _, raw := range stored.Custom {
		values, err := object(raw)
		v := custom{Priority: 10, Enabled: true, Mode: media.Adjacent, Extensions: []string{}, Filters: []string{}}
		if err != nil || json.Unmarshal(raw, &v) != nil {
			a.block("invalid_custom_rule", "")
			continue
		}
		// v1 ignores stored builtins, including older copies in transcodeSettings.
		if v.Default || strings.HasPrefix(v.ID, "default-") {
			a.warn("stored_builtin_ignored", v.ID)
			continue
		}
		a.known(values, "id name isDefault enabled priority fileExtensions matchPattern requireSdrH264 flags outputMode prefix suffix outputExtension filters deleteOnReject createdAt")
		if v.Filters == nil || v.Extensions == nil || string(values["requireSdrH264"]) == "null" {
			a.block("invalid_custom_rule", v.ID)
		}
		settings.Profiles = append(settings.Profiles, v.profile())
	}
	if len(settings.Profiles) > 128 {
		a.block("profile_limit", "")
	}
	a.Settings = settings
	for i, p := range settings.Profiles {
		if _, found := a.profiles[p.ID]; found {
			a.block("duplicate_profile", p.ID)
		}
		a.profiles[p.ID] = i
		a.Report.Profiles = append(a.Report.Profiles, ProfileSummary{Position: i + 1, Builtin: p.IsDefault,
			Enabled: p.Enabled, Priority: p.Priority, Strict: p.RequireSDRH264, Overwrite: p.OutputMode == media.Overwrite})
		pattern, err := regexp.Compile(p.MatchPattern)
		a.patterns = append(a.patterns, pattern)
		switch {
		case err != nil:
			a.block("unsupported_regex", p.ID)
		case media.ValidateArgs(strings.Fields(p.Flags)) != nil:
			a.block("unsupported_flags", p.ID)
		case media.ValidateProfile(p) != nil:
			a.block("invalid_profile", p.ID)
		case p.MatchPattern != "":
			a.warn("regex_engine_review", p.ID)
		}
	}
	matcher, err := media.Compile(settings.Profiles)
	if err == nil {
		a.matcher = matcher
	}
}

// sourceStrict mirrors the v1 SDR patch. The v2 matcher also checks for
// contradictions in bits_per_raw_sample. Count the difference explicitly.
func sourceStrict(f media.Facts) bool {
	found := false
	for _, s := range f.Streams {
		if s.Type != "video" {
			continue
		}
		if found || s.Codec != "h264" || s.PixelFormat != "yuv420p" || s.Transfer != "bt709" ||
			s.Disposition["attached_pic"] != 0 || (s.Primaries != "" && s.Primaries != "bt709") || (s.Space != "" && s.Space != "bt709") {
			return false
		}
		for _, side := range s.SideData {
			if side != "Display Matrix" {
				return false
			}
		}
		found = true
	}
	return found
}

func (a *assessment) compareProfiles(oldPath, newPath, ext string, raw json.RawMessage) {
	if a.matcher == nil {
		return
	}
	if !populated(raw) {
		a.Report.Totals.MissingProbe++
		return
	}
	facts, err := media.ParseProbe(raw)
	if err != nil {
		a.Report.Totals.MissingProbe++
		a.warn("unreadable_legacy_probe", oldPath)
		return
	}
	strict := sourceStrict(facts)
	for _, decision := range a.matcher.Preview(newPath, facts) {
		i := a.profiles[decision.ProfileID]
		p := a.Settings.Profiles[i]
		summary := &a.Report.Profiles[i]
		before := p.Enabled && (!p.RequireSDRH264 || strict) &&
			(len(p.FileExtensions) == 0 || slices.Contains(p.FileExtensions, ext)) &&
			a.patterns[i].MatchString(oldPath)
		if before {
			summary.EligibleBefore++
		}
		if decision.Matched {
			summary.EligibleAfter++
		}
		if before != decision.Matched {
			summary.Changed++
			a.block("profile_eligibility_changed", oldPath)
		}
		if slices.Contains(decision.Reasons, "overwrite_conflict") {
			a.block("overwrite_conflict", oldPath)
		}
	}
}
