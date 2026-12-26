package legacy

import (
	"cmp"
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/media"
)

type Manifest struct {
	Version          int                   `json:"version"`
	SourceVersion    string                `json:"sourceVersion"`
	ConverterVersion string                `json:"converterVersion"`
	Collections      map[string]Collection `json:"collections"`
	MappingHash      string                `json:"mappingSha256"`
	ProjectionHash   string                `json:"projectionSha256"`
}

type Totals struct {
	FileStatus       map[string]int64 `json:"fileStatus"`
	JobStatus        map[string]int64 `json:"jobStatus"`
	JobKinds         map[string]int64 `json:"jobKinds"`
	ResultStatus     map[string]int64 `json:"resultStatus"`
	Bytes            int64            `json:"bytes,string"`
	InputBytes       int64            `json:"inputBytes,string"`
	OutputBytes      int64            `json:"outputBytes,string"`
	Results          int64            `json:"results"`
	Exclusions       int64            `json:"exclusions"`
	HeldJobs         int64            `json:"heldJobs"`
	ArchiveOnlyJobs  int64            `json:"archiveOnlyJobs"`
	ArchiveOnlyFiles int64            `json:"archiveOnlyFiles,omitempty"`
	ArchiveOnlyBytes int64            `json:"archiveOnlyBytes,string,omitempty"`
	UnverifiedFiles  int64            `json:"unverifiedFiles"`
	MissingProbe     int64            `json:"missingProbe"`
	UnresolvedFiles  int64            `json:"unresolvedFiles"`
}

// Report is safe to print by default. All keys and labels are selected by
// the converter. IDs, filenames, profile text and enrollment markers are not
// included. Detailed field and path review is a separate operator choice.
type Report struct {
	Manifest      Manifest         `json:"manifest"`
	Digest        string           `json:"manifestSha256"`
	Totals        Totals           `json:"totals"`
	Profiles      []ProfileSummary `json:"effectiveProfiles"`
	OriginalPause bool             `json:"originalPause"`
	ForcedPause   bool             `json:"forcedPause"`
	Blockers      map[string]int64 `json:"blockers"`
	Warnings      map[string]int64 `json:"warnings"`
}

type ProfileSummary struct {
	Position       int   `json:"position"`
	Builtin        bool  `json:"builtin"`
	Enabled        bool  `json:"enabled"`
	Priority       int   `json:"priority"`
	Strict         bool  `json:"requireSdrH264"`
	Overwrite      bool  `json:"overwrite"`
	EligibleBefore int64 `json:"eligibleBefore"`
	EligibleAfter  int64 `json:"eligibleAfter"`
	Changed        int64 `json:"changed"`
}

type Example struct {
	Code       string `json:"code"`
	Collection string `json:"collection"`
	Row        int64  `json:"row"`
	Detail     string `json:"detail,omitempty"`
}

type Settings struct {
	Extensions []string        `json:"videoExtensions"`
	Interval   int             `json:"autoScanIntervalMinutes"`
	Profiles   []media.Profile `json:"transcodeSettings"`
}

type File struct {
	ID, RootID, Path, Status string
	Bytes, AddedAt           int64
	Results                  []Result
	Artifacts                []Artifact
}

type Result struct {
	ID, RetainedID, ProfileID, Status, Reason, Path string
	OriginalBytes, OutputBytes, RecordedAt          int64
}

type Artifact struct {
	ID, RootID, Path, Role string
}

type Job struct {
	ID, Kind, RootID, FileID, ProfileID, Status string
	CreatedAt, StartedAt, FinishedAt            int64
}

type Snapshot struct {
	Report   Report
	Settings Settings
	Roots    []config.Root
	Files    []File
	Jobs     []Job
	Examples []Example

	source  string
	records map[string]map[string]string
}

type assessment struct {
	*Snapshot
	collection string
	row        int64
	paths      map[string]string
	fileIndex  map[string]int
	exclusions map[string]string
	profiles   map[string]int
	matcher    *media.Matcher
	patterns   []*regexp.Regexp
	intents    map[string]bool
	scratch    map[string]*scratchRecord
	scratchIDs map[string]bool
}

func (a *assessment) issue(code, detail string, blocking bool) {
	totals := a.Report.Warnings
	if blocking {
		totals = a.Report.Blockers
	}
	totals[code]++
	if len(a.Examples) < 128 {
		a.Examples = append(a.Examples, Example{Code: code, Collection: a.collection, Row: a.row, Detail: detail})
	}
}

func (a *assessment) block(code, detail string) { a.issue(code, detail, true) }
func (a *assessment) warn(code, detail string)  { a.issue(code, detail, false) }

func (a *assessment) sum(total *int64, value int64) {
	if value < 0 || math.MaxInt64-*total < value {
		a.block("byte_total_overflow", "")
		return
	}
	*total += value
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// Assess builds a compact deterministic projection. Unbounded probe metadata
// and error text stay in the frozen export until the bounded archive pass.
func Assess(ctx context.Context, source string, roots []config.Root) (*Snapshot, error) {
	mappings, err := validateRoots(roots)
	if err != nil {
		return nil, err
	}
	snap := &Snapshot{source: source, Roots: mappings, records: map[string]map[string]string{}}
	snap.Report = Report{
		Manifest: Manifest{Version: 1, SourceVersion: SourceVersion, ConverterVersion: ConverterVersion,
			Collections: map[string]Collection{}, MappingHash: hashJSON(mappings)},
		Totals: Totals{FileStatus: map[string]int64{}, JobStatus: map[string]int64{},
			JobKinds: map[string]int64{}, ResultStatus: map[string]int64{}},
		Blockers: map[string]int64{}, Warnings: map[string]int64{}, ForcedPause: true,
	}
	a := assessment{Snapshot: snap, paths: map[string]string{}, fileIndex: map[string]int{}, exclusions: map[string]string{}, profiles: map[string]int{}, intents: map[string]bool{}}
	a.scratch = make(map[string]*scratchRecord)
	a.scratchIDs = make(map[string]bool)
	for _, name := range collections {
		a.collection = name
		snap.records[name] = map[string]string{}
		info, err := readCollection(ctx, source, name, a.visit)
		if err != nil {
			return nil, err
		}
		snap.Report.Manifest.Collections[name] = info
		if name == "settings" && info.Rows != 1 {
			a.block("expected_single_main_settings", "")
		}
	}
	a.reconcileScratch()
	slices.SortFunc(snap.Files, func(a, b File) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(snap.Jobs, func(a, b Job) int { return cmp.Compare(a.ID, b.ID) })
	snap.Report.Manifest.ProjectionHash = snap.projectionHash()
	snap.Report.Digest = hashJSON(snap.Report.Manifest)
	return snap, nil
}

func (a *assessment) visit(doc Document, values fields, row int64) error {
	a.row = row
	if !identifier.MatchString(doc.ID) {
		a.block("missing_or_invalid_id", "")
		return nil
	}
	records := a.records[a.collection]
	if records[doc.ID] != "" {
		a.block("duplicate_id", doc.ID)
		return nil
	}
	records[doc.ID] = doc.Digest
	switch a.collection {
	case "settings":
		a.settings(doc, values)
	case "files":
		a.file(doc, values)
	case "jobs":
		a.job(doc, values)
	}
	return nil
}

func (a *assessment) known(values fields, allowed string) {
	names := strings.Fields(allowed)
	for key := range values {
		if key != "_id" && key != "__v" && !slices.Contains(names, key) {
			a.block("unknown_field", key)
		}
	}
}

func (s *Snapshot) projectionHash() string {
	return hashJSON([]any{s.Settings, s.Report.OriginalPause, s.Report.Profiles, s.Report.Totals, s.Report.Blockers,
		s.Report.Warnings, s.Files, s.Jobs})
}

// Validate binds an apply or resume to the complete source and the reviewed
// projection. An edited profile, root binding or held job changes the digest.
func (s *Snapshot) Validate(expected string) error {
	if s == nil || expected == "" || expected != s.Report.Digest || expected != hashJSON(s.Report.Manifest) ||
		s.Report.Manifest.MappingHash != hashJSON(s.Roots) || s.Report.Manifest.ProjectionHash != s.projectionHash() {
		return ErrChanged
	}
	if len(s.Report.Blockers) != 0 {
		return ErrBlocked
	}
	return nil
}

// Matches verifies the private archive against the frozen per-record digest.
func (s *Snapshot) Matches(doc Document) bool {
	return s.records[doc.Collection][doc.ID] == doc.Digest && digest(doc.Raw) == doc.Digest
}

// SeparateTarget rejects even lexical overlap with the exports or a configured
// legacy media tree. Nothing under a mapping is resolved on disk.
func (s *Snapshot) SeparateTarget(target string) bool {
	source, err := filepath.Abs(s.source)
	if err != nil {
		return false
	}
	overlaps := func(name string) bool {
		return target == name || strings.HasPrefix(target, name+"/") || strings.HasPrefix(name, target+"/")
	}
	if overlaps(source) {
		return false
	}
	for _, r := range s.Roots {
		if overlaps(r.Path) || overlaps(r.VirtualPath) {
			return false
		}
	}
	return true
}

func populated(v json.RawMessage) bool {
	return len(v) > 0 && string(v) != "null" && string(v) != `""`
}
