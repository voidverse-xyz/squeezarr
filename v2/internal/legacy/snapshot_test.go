package legacy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"squeezarr/v2/internal/config"
)

const sampleSettings = `[{"_id":{"$oid":"000000000000000000000000"},"settingsId":"main",
"autoScanIntervalMinutes":30.0,"processingPaused":false,
"videoExtensions":["mkv","mp4"],"builtinOverrides":[{"id":"default-hevc","enabled":false}],
"transcodeSettings":[
{"id":"default-av1","enabled":true},
{"id":"strict","name":"Private strict profile","priority":3,"enabled":true,
"flags":"-map 0 -c copy -c:v libx265 -crf 20 -pix_fmt yuv420p10le",
"outputMode":"overwrite","deleteOnReject":true,"filters":["accept-minimal-size"],
"requireSdrH264":true,"matchPattern":"^/archive/movies/","fileExtensions":["mkv"],"createdAt":1}
]}]`

const sampleFiles = `{"fileId":"movie","path":"/archive/movies/Private.mkv","size":9007199254740993.0,"status":"transcoded","addedAt":1000,"ffprobeData":{"format":{"format_name":"matroska,webm","size":"9007199254740993"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","pix_fmt":"yuv420p","bits_per_raw_sample":"8","color_transfer":"bt709","height":720,"width":1280}]},"retiredOutputPaths":["/archive/movies/.retired.mkv"],"transcodeResults":[{"settingId":"old","settingName":"Pruned","inputSize":100,"outputSize":70,"retainedId":"retained-1","status":"done","outputMode":"adjacent","outputPath":"/archive/movies/Private.next.mkv","completedAt":20}]}
{"fileId":"failed","path":"/archive/tv/episode.mkv","size":8,"status":"failed","errorMessage":"private failure"}`

const sampleJobs = `[
 {"jobId":"old","type":"TRANSCODE_FILE","payload":{"fileId":"movie","settingId":"old"},"status":"done","createdAt":1,"startedAt":2,"finishedAt":3,"lifecyclePhase":"done","finalOutputPath":"/archive/movies/Private.next.mkv","outputMode":"adjacent"},
 {"jobId":"pending","type":"PROBE_FILE","payload":{"fileId":"movie"},"status":"pending","createdAt":4},
 {"jobId":"pruned","type":"PROBE_FILE","payload":{"fileId":"missing"},"status":"failed","createdAt":5,"finishedAt":6}
]`

func mappings() []config.Root {
	return []config.Root{{ID: "main", Path: "/archive", VirtualPath: "/archive", Marker: "private-marker"}}
}

func export(t *testing.T, settings, files, jobs string) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range map[string]string{"settings": settings, "files": files, "jobs": jobs} {
		if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestOfflineAssessmentAndPrivacy(t *testing.T) {
	dir := export(t, sampleSettings, sampleFiles, sampleJobs)
	roots := append(mappings(), config.Root{ID: "shows", Path: "/archive/tv", VirtualPath: "/shows", Marker: "marker-b"})
	s, err := Assess(t.Context(), dir, roots)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(s.Report.Digest); err != nil {
		t.Fatalf("%v %v", err, s.Report.Blockers)
	}
	if s.Report.OriginalPause || !s.Report.ForcedPause || s.Settings.Interval != 30 ||
		!slices.Equal(s.Settings.Extensions, []string{"mkv", "mp4"}) {
		t.Fatal("settings lost")
	}
	if len(s.Settings.Profiles) != 4 || s.Settings.Profiles[0].Enabled || s.Settings.Profiles[1].Enabled {
		t.Fatal("stored builtin shadowed source definitions")
	}
	p := s.Settings.Profiles[3]
	if !p.RequireSDRH264 || p.OutputMode != "overwrite" || p.Priority != 3 || p.CreatedAt != 1 ||
		!p.DeleteOnReject || !slices.Equal(p.Filters, []string{"accept-minimal-size"}) {
		t.Fatal("rule changed")
	}
	summary := s.Report.Profiles[3]
	if summary.EligibleBefore != 1 || summary.EligibleAfter != 1 || summary.Changed != 0 {
		t.Fatal(summary)
	}
	if s.Files[0].RootID != "shows" || s.Files[0].Path != "episode.mkv" {
		t.Fatal("longest prefix ignored")
	}
	counts := s.Report.Totals
	if counts.Results != 1 || counts.Exclusions != 2 || counts.Bytes != 9007199254741001 ||
		counts.HeldJobs != 1 || counts.ArchiveOnlyJobs != 1 || counts.InputBytes != 100 || counts.OutputBytes != 70 {
		t.Fatalf("incorrect totals %+v", counts)
	}
	if len(s.Jobs) != 2 || s.Jobs[0].Status != "succeeded" || s.Jobs[1].Status != "held" {
		t.Fatal(s.Jobs)
	}
	report, err := json.Marshal(s.Report)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"Private", "private-marker", "/archive/", "private failure", "episode.mkv", "libx265"} {
		if strings.Contains(string(report), private) {
			t.Fatalf("disclosed %q", private)
		}
	}
	again, err := Assess(t.Context(), dir, roots)
	if err != nil || again.Report.Digest != s.Report.Digest {
		t.Fatal("unstable manifest")
	}
	documents := 0
	if err := s.Replay(t.Context(), func(doc Document) error {
		documents++
		if !s.Matches(doc) {
			t.Error("record mismatch")
		}
		return nil
	}); err != nil || documents != 6 {
		t.Fatalf("replay count %d %v", documents, err)
	}
}

func TestUnsafeConversionsAreBlocked(t *testing.T) {
	for _, tc := range []struct{ code, settings, files, jobs string }{
		{"unsupported_regex", strings.Replace(sampleSettings, "^/archive/movies/", "(?=movie)", 1), sampleFiles, sampleJobs},
		{"unsupported_flags", strings.Replace(sampleSettings, "-crf 20", "-i extra", 1), sampleFiles, sampleJobs},
		{"duplicate_id", sampleSettings, sampleFiles + "\n" + sampleFiles, ""},
		{"source_path_collision", sampleSettings, strings.Replace(sampleFiles, "tv/episode", "movies/private", 1), ""},
		{"source_path_collision", sampleSettings, strings.Replace(sampleFiles, "tv/episode", "movies/Private.next", 1), ""},
		{"unrepresentable_path", sampleSettings, strings.Replace(sampleFiles, "tv/episode", "../escape", 1), ""},
		{"outside_root", sampleSettings, strings.Replace(sampleFiles, "/archive/tv/", "/archive-other/tv/", 1), ""},
		{"profile_eligibility_changed", sampleSettings, strings.Replace(sampleFiles, `"bits_per_raw_sample":"8"`, `"bits_per_raw_sample":"10"`, 1), ""},
		{"unresolved_file_ownership", sampleSettings, strings.Replace(sampleFiles, `"status":"failed"`, `"status":"failed","overwriteJournal":{"backupPath":"/archive/backup"}`, 1), ""},
		{"unresolved_file_ownership", sampleSettings, strings.Replace(sampleFiles, `"status":"failed"`, `"status":"failed","activeJobId":"old"`, 1), ""},
		{"invalid_file", sampleSettings, strings.Replace(sampleFiles, "9007199254740993.0", "1.5", 1), ""},
		{"unknown_field", sampleSettings, strings.Replace(sampleFiles, `"errorMessage"`, `"unknownSecret"`, 1), ""},
		{"interrupted_job", sampleSettings, sampleFiles, strings.Replace(sampleJobs, `"pending","createdAt"`, `"running","createdAt"`, 1)},
		{"missing_file_reference", sampleSettings, sampleFiles, strings.Replace(sampleJobs, `"fileId":"movie"}`, `"fileId":"absent"}`, 1)},
	} {
		t.Run(tc.code, func(t *testing.T) {
			dir := export(t, tc.settings, tc.files, tc.jobs)
			s, err := Assess(t.Context(), dir, mappings())
			if err != nil {
				t.Fatal(err)
			}
			if s.Report.Blockers[tc.code] == 0 || !errors.Is(s.Validate(s.Report.Digest), ErrBlocked) {
				t.Fatalf("missing %s: %+v", tc.code, s.Report.Blockers)
			}
		})
	}
}

func TestInputAndConversionBoundToManifest(t *testing.T) {
	dir := export(t, sampleSettings, sampleFiles, sampleJobs)
	s, err := Assess(t.Context(), dir, mappings())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate("other"); !errors.Is(err, ErrChanged) {
		t.Fatal(err)
	}
	s.Jobs[0].Status = "pending"
	if err := s.Validate(s.Report.Digest); !errors.Is(err, ErrChanged) {
		t.Fatal("edited projection accepted")
	}
	for _, replacement := range []string{sampleJobs + "\n", strings.Replace(sampleJobs, "pruned", "changed", 1)} {
		if err := os.WriteFile(filepath.Join(dir, "jobs.json"), []byte(replacement), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.Replay(t.Context(), func(Document) error { return nil }); !errors.Is(err, ErrChanged) {
			t.Fatal(err)
		}
	}
}

func TestPrivateMappingsRejectDuplicateAndAliasedKeys(t *testing.T) {
	mapping := filepath.Join(t.TempDir(), "mapping.json")
	const prefix = `[{"id":"fixture","path":"/fixture","virtualPath":"/movies","marker":"first"`
	for _, extra := range []string{`,"marker":"other"`, `,"Marker":"other"`, `,"name":null`, `,"extra":"other"`} {
		if err := os.WriteFile(mapping, []byte(prefix+extra+"}]"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadRoots(mapping); !errors.Is(err, ErrMapping) {
			t.Fatalf("ambiguous enrollment accepted: %v", err)
		}
	}
}

func TestMalformedAndLinkedSources(t *testing.T) {
	for _, bad := range []string{
		`[{}`, `[{}]{}`, `[{} ,]`, `{"fileId":"a","fileId":"b"}`, `{"path":"unfinished`,
	} {
		if _, err := Assess(t.Context(), export(t, sampleSettings, bad, ""), mappings()); !errors.Is(err, ErrExport) {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	dir := export(t, sampleSettings, sampleFiles, sampleJobs)
	if err := os.Remove(filepath.Join(dir, "jobs.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("files.json", filepath.Join(dir, "jobs.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Assess(t.Context(), dir, mappings()); !errors.Is(err, ErrExport) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Assess(ctx, dir, mappings()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestAmbiguousMappingsRejected(t *testing.T) {
	for _, other := range []config.Root{
		{ID: "tv", Path: "/ARCHIVE", VirtualPath: "/other", Marker: "second"},
		{ID: "tv", Path: "/other", VirtualPath: "/archive/nested", Marker: "second"},
		{ID: "tv", Path: "/other", VirtualPath: "/other", Marker: "private-marker"},
	} {
		if _, err := validateRoots(append(mappings(), other)); !errors.Is(err, ErrMapping) {
			t.Fatal(err)
		}
	}
}
