package legacy

import (
	"errors"
	"strings"
	"testing"
)

const scratchSource = `{"fileId":"source","path":"/archive/episode.mkv","status":"failed","size":100}`
const scratchDuplicate = `{"fileId":"stray","path":"/archive/.episode.transcodetmp.run.gen.mkv","status":"ignored","size":30}`
const scratchOwner = `{"jobId":"run","type":"TRANSCODE_FILE","status":"failed","lifecyclePhase":"failed","finishedAt":100,
"payload":{"fileId":"source","settingId":"strict"},"outputMode":"overwrite","taskGenerationId":"gen",
"preparedOutputPath":"/archive/.episode.transcodetmp.run.gen.mkv","finalOutputPath":"/archive/episode.mkv"}`
const scratchProbe = `{"jobId":"inspect","type":"PROBE_FILE","payload":{"fileId":"stray"},"status":"done","finishedAt":110}`

func TestHistoricalScratchIsNeverAnInput(t *testing.T) {
	for _, order := range []string{scratchProbe + "," + scratchOwner, scratchOwner + "," + scratchProbe} {
		dir := export(t, sampleSettings, scratchDuplicate+"\n"+scratchSource, "["+order+"]")
		s, err := Assess(t.Context(), dir, mappings())
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Validate(s.Report.Digest); err != nil {
			t.Fatal(err, s.Report.Blockers)
		}
		totals := s.Report.Totals
		if len(s.Files) != 1 || len(s.Jobs) != 1 || s.Files[0].ID != "source" || totals.Bytes != 100 || totals.ArchiveOnlyFiles != 1 || totals.ArchiveOnlyBytes != 30 || totals.ArchiveOnlyJobs != 1 || totals.Exclusions != 1 {
			t.Fatal(totals)
		}
		if len(s.Files[0].Artifacts) != 1 || s.Files[0].Artifacts[0].Path != ".episode.transcodetmp.run.gen.mkv" || s.Files[0].Artifacts[0].Role != "legacy_scratch" {
			t.Fatal("missing reservation")
		}
	}
}

func TestAmbiguousScratchRemainsBlocked(t *testing.T) {
	for name, tc := range map[string]struct{ file, jobs string }{
		"missing owner":    {scratchDuplicate, scratchProbe},
		"wrong generation": {scratchDuplicate, strings.Replace(scratchOwner, `"gen"`, `"other"`, 1)},
		"wrong source":     {scratchDuplicate, strings.Replace(scratchOwner, `"source"`, `"missing"`, 1)},
		"not failed":       {scratchDuplicate, strings.ReplaceAll(scratchOwner, "failed", "done")},
		"active job":       {scratchDuplicate, strings.Replace(scratchOwner, "failed", "running", 1)},
		"active file":      {strings.Replace(scratchDuplicate, `"size"`, `"activeJobId":"active","size"`, 1), scratchOwner},
		"pending probe":    {scratchDuplicate, scratchOwner + "," + strings.Replace(scratchProbe, "done", "pending", 1)},
		"other output":     {scratchDuplicate, strings.Replace(scratchOwner, "/archive/episode.mkv", "/archive/other.mkv", 1)},
		"conflicting job":  {scratchDuplicate, scratchOwner + "," + strings.Replace(scratchOwner, `"run"`, `"second"`, 1)},
		"case alias":       {strings.Replace(scratchDuplicate, "episode", "EPISODE", 1), scratchOwner},
		"duplicate":        {scratchDuplicate + "\n" + strings.Replace(scratchDuplicate, "stray", "stray2", 1), scratchOwner},
		"history":          {strings.Replace(scratchDuplicate, `"size"`, `"retiredOutputPaths":["/archive/old.mkv"],"size"`, 1), scratchOwner},
		"backup":           {strings.Replace(scratchDuplicate, "transcodetmp", "transcodebak", 1), scratchOwner},
	} {
		t.Run(name, func(t *testing.T) {
			dir := export(t, sampleSettings, scratchSource+"\n"+tc.file, "["+tc.jobs+"]")
			s, err := Assess(t.Context(), dir, mappings())
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(s.Validate(s.Report.Digest), ErrBlocked) {
				t.Fatal("unsafe scratch accepted")
			}
		})
	}
}
