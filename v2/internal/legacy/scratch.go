package legacy

import (
	"path"
	"regexp"
	"strings"

	"squeezarr/v2/internal/storage"
)

// V1 could catalog a failed encoder's temporary output as a second input.
// Keep the original document in the immutable archive. Only a matching job
// and a verified output exclusion can remove it from the source projection.
type scratchRecord struct {
	file    File
	claimed bool
}

func scratchKey(root, relative string) string {
	return strings.ToLower(root + "/" + relative)
}

func (a *assessment) deferScratch(f File, v legacyFile, values fields) bool {
	if f.Status != "ignored" || v.Cancelled || v.Replaced || hasOwner(values) ||
		len(v.Results) != 0 || len(v.Retired) != 0 || storage.Reserved(path.Dir(f.Path)) ||
		!strings.Contains(path.Base(f.Path), ".transcodetmp.") {
		return false
	}
	key := scratchKey(f.RootID, f.Path)
	if a.scratch[key] != nil {
		a.block("source_path_collision", f.ID)
		return true
	}
	a.scratch[key] = &scratchRecord{file: f}
	a.scratchIDs[f.ID] = true
	return true
}

var scratchID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")

func (a *assessment) claimScratch(source File, job Job, v legacyJob, prepared, final string, start int) {
	candidate := a.scratch[scratchKey(source.RootID, prepared)]
	if candidate == nil {
		return
	}
	// Require the failed overwrite itself to have reserved this exact name.
	// A second claimant, stale generation or case-only alias is ambiguous.
	if candidate.claimed || source.Status != "failed" || v.Status != "failed" ||
		v.Phase != "failed" || job.FinishedAt <= 0 || v.Mode != "overwrite" ||
		final != source.Path || candidate.file.Path != prepared ||
		!scratchID.MatchString(job.ID) || !scratchID.MatchString(v.Generation) ||
		start >= len(source.Artifacts) || source.Artifacts[start].Path != prepared ||
		source.Artifacts[start].Role != "legacy_scratch" {
		a.block("unresolved_scratch_owner", job.ID)
		return
	}
	// Reproduce buildOutputPath in the V1 FFmpeg preparation service.
	ext := path.Ext(source.Path)
	base := strings.TrimSuffix(path.Base(source.Path), ext)
	expected := path.Join(path.Dir(source.Path), "."+base+".transcodetmp."+job.ID+"."+v.Generation+ext)
	if ext == "" || prepared != expected {
		a.block("unresolved_scratch_owner", job.ID)
		return
	}
	candidate.claimed = true
}

func (a *assessment) reconcileScratch() {
	for _, candidate := range a.scratch {
		if !candidate.claimed {
			a.block("reserved_source_path", candidate.file.ID)
			continue
		}
		t := &a.Report.Totals
		t.ArchiveOnlyFiles++
		a.sum(&t.ArchiveOnlyBytes, candidate.file.Bytes)
		a.warn("scratch_record_archived", candidate.file.ID)
	}
}
