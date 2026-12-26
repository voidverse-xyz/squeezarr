package legacy

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
)

const fileFields = "fileId path size status addedAt processedAt ffprobeData errorMessage transcodeResults replaced cancelled activeJobId activeSettingId activeProbeJobId activePhase failureMessage currentOutputPath reservedOutputPath processingStartedAt overwriteJournal adjacentJournal retiredOutputPaths replacedAt"
const resultFields = "settingId settingName inputPath inputSize sourceIdentity outputIdentity retainedId outputPath outputSize outputMode status error rejectedBy completedAt"

var fileStatuses = []string{"pending", "queued", "processing", "transcoded", "replaced", "failed", "rejected", "stopped", "ignored"}

type legacyFile struct {
	Path      string            `json:"path"`
	Size      integer           `json:"size"`
	Status    string            `json:"status"`
	AddedAt   integer           `json:"addedAt"`
	Probe     json.RawMessage   `json:"ffprobeData"`
	Results   []json.RawMessage `json:"transcodeResults"`
	Replaced  bool              `json:"replaced"`
	Cancelled bool              `json:"cancelled"`
	Current   string            `json:"currentOutputPath"`
	Reserved  string            `json:"reservedOutputPath"`
	Retired   []string          `json:"retiredOutputPaths"`
	Adjacent  *struct {
		Scratch string `json:"scratchPath"`
		Final   string `json:"finalPath"`
	} `json:"adjacentJournal"`
	Overwrite *struct {
		Temp   string `json:"tempPath"`
		Backup string `json:"backupPath"`
	} `json:"overwriteJournal"`
}

type legacyResult struct {
	ProfileID   string  `json:"settingId"`
	Input       string  `json:"inputPath"`
	InputSize   integer `json:"inputSize"`
	RetainedID  string  `json:"retainedId"`
	Output      string  `json:"outputPath"`
	OutputSize  integer `json:"outputSize"`
	Mode        string  `json:"outputMode"`
	Status      string  `json:"status"`
	CompletedAt integer `json:"completedAt"`
}

func (a *assessment) file(doc Document, values fields) {
	a.known(values, fileFields)
	v := legacyFile{Status: "pending"}
	if json.Unmarshal(doc.Raw, &v) != nil || !slices.Contains(fileStatuses, v.Status) {
		a.block("invalid_file", doc.ID)
		return
	}
	totals := &a.Report.Totals
	totals.FileStatus[v.Status]++
	if v.Status == "failed" {
		a.warn("failed_file_needs_review", doc.ID)
	}
	if v.Status == "processing" || hasOwner(values) {
		a.block("unresolved_file_ownership", doc.ID)
		totals.UnresolvedFiles++
	}
	if v.Replaced && v.Status != "replaced" {
		a.block("inconsistent_replacement", doc.ID)
	}
	if v.Cancelled && v.Status != "stopped" {
		a.warn("cancelled_file_review", doc.ID)
	}
	root, rel, ok := a.resolve(v.Path)
	if !ok {
		return
	}
	entry := File{ID: doc.ID, RootID: root.ID, Path: rel, Status: v.Status, Bytes: int64(v.Size), AddedAt: int64(v.AddedAt)}
	if a.deferScratch(entry, v, values) {
		return
	}
	totals.UnverifiedFiles++
	a.sum(&totals.Bytes, entry.Bytes)
	if !a.reserveSource(entry) {
		return
	}
	retained := map[string]bool{}
	for position, raw := range v.Results {
		a.result(&entry, position, raw, retained)
	}
	for _, old := range v.Retired {
		a.exclude(&entry, old, "retired")
	}
	a.exclude(&entry, v.Current, "scratch")
	a.exclude(&entry, v.Reserved, "reservation")
	if v.Adjacent != nil {
		a.exclude(&entry, v.Adjacent.Scratch, "scratch")
		a.exclude(&entry, v.Adjacent.Final, "reservation")
	}
	if v.Overwrite != nil {
		a.exclude(&entry, v.Overwrite.Temp, "scratch")
		a.exclude(&entry, v.Overwrite.Backup, "backup")
	}
	virtual := path.Join(root.VirtualPath, rel)
	ext := strings.TrimPrefix(strings.ToLower(path.Ext(rel)), ".")
	a.compareProfiles(v.Path, virtual, ext, v.Probe)
	a.fileIndex[doc.ID] = len(a.Files)
	a.Files = append(a.Files, entry)
}

func hasOwner(values fields) bool {
	for _, name := range []string{"activeJobId", "activeSettingId", "activeProbeJobId", "activePhase", "failureMessage",
		"currentOutputPath", "reservedOutputPath", "processingStartedAt", "overwriteJournal", "adjacentJournal"} {
		if populated(values[name]) {
			return true
		}
	}
	return false
}

func (a *assessment) result(file *File, position int, raw json.RawMessage, retained map[string]bool) {
	var v legacyResult
	values, err := object(raw)
	if err != nil || json.Unmarshal(raw, &v) != nil || !identifier.MatchString(v.ProfileID) {
		a.block("invalid_result", file.ID)
		return
	}
	a.known(values, resultFields)
	if _, ok := a.profiles[v.ProfileID]; !ok {
		a.warn("historical_profile_missing", file.ID)
	}
	if v.Input != "" {
		root, rel, ok := a.resolve(v.Input)
		if ok && (root.ID != file.RootID || rel != file.Path) {
			a.warn("historical_input_changed", file.ID)
		}
	}
	if v.RetainedID != "" {
		if retained[v.RetainedID] || !identifier.MatchString(v.RetainedID) {
			a.block("duplicate_or_invalid_retained_id", file.ID)
		}
		retained[v.RetainedID] = true
	}
	if v.Mode != "" && v.Mode != "overwrite" && v.Mode != "adjacent" {
		a.block("invalid_result_mode", file.ID)
	}
	result := Result{
		ID:         "legacy-result-" + digest([]byte(fmt.Sprintf("%s/%d", file.ID, position))),
		RetainedID: v.RetainedID, ProfileID: v.ProfileID, Status: v.Status, OriginalBytes: int64(v.InputSize),
		OutputBytes: int64(v.OutputSize), RecordedAt: int64(v.CompletedAt),
	}
	role := "result"
	switch v.Status {
	case "done":
		result.Status = "transcoded"
		if v.Output == "" {
			a.warn("historical_output_missing", file.ID)
		}
	case "failed", "rejected":
		result.Reason = "legacy_" + v.Status
	case "replaced":
		role = "overwrite"
		if v.InputSize == 0 || v.OutputSize == 0 {
			a.warn("historical_size_gap", file.ID)
		}
	default:
		a.block("invalid_result_status", file.ID)
		return
	}
	result.Path = a.exclude(file, v.Output, role)
	if v.Status == "replaced" && result.Path == "" {
		result.Path = file.Path
	}
	t := &a.Report.Totals
	t.Results++
	t.ResultStatus[v.Status]++
	a.sum(&t.InputBytes, result.OriginalBytes)
	a.sum(&t.OutputBytes, result.OutputBytes)
	file.Results = append(file.Results, result)
}
