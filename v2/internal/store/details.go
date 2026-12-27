package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"strconv"
	"strings"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/media"
)

type Result struct {
	JobID         string `json:"jobId,omitempty"`
	RemovedAt     int64  `json:"removedAt"`
	CanReplace    bool   `json:"canReplace"`
	CanDelete     bool   `json:"canDelete"`
	ID            string `json:"id"`
	ProfileID     string `json:"profileId"`
	Status        string `json:"status"`
	Reason        string `json:"reason"`
	Path          string `json:"path"`
	OriginalBytes int64  `json:"originalBytes,string"`
	OutputBytes   int64  `json:"outputBytes,string"`
	RecordedAt    int64  `json:"recordedAt"`
	ReversedAt    int64  `json:"reversedAt"`
	ExpiresAt     int64  `json:"expiresAt"`
	CanRollback   bool   `json:"canRollback"`
}

type Details struct {
	CanDelete bool             `json:"canDelete"`
	File      File             `json:"file"`
	Results   []Result         `json:"results"`
	Next      string           `json:"nextCursor,omitempty"`
	Jobs      []Job            `json:"jobs"`
	Unsettled bool             `json:"unsettled"`
	Facts     *DetailsFacts    `json:"facts,omitempty"`
	Decisions []media.Decision `json:"decisions"`
	Attempts  []Attempt        `json:"attempts"`
}

type DetailsFacts struct {
	Container string   `json:"container"`
	BitDepth  int      `json:"bitDepth"`
	Bitrate   int64    `json:"bitrate"`
	Streams   []Stream `json:"streams"`
}

type Stream struct {
	Type     string `json:"type"`
	Codec    string `json:"codec"`
	Language string `json:"language"`
	BitDepth int    `json:"bitDepth"`
	Transfer string `json:"transfer"`
	Color    string `json:"color"`
}

type Attempt struct {
	QualityControl string               `json:"qualityControl,omitempty"`
	QualityValue   float64              `json:"qualityValue"`
	Verification   *media.QualityReport `json:"verification,omitempty"`
	ID             string               `json:"id"`
	JobID          string               `json:"jobId"`
	WorkerID       string               `json:"workerId"`
	StartedAt      int64                `json:"startedAt"`
	FinishedAt     int64                `json:"finishedAt"`
	Outcome        string               `json:"outcome"`
	Reason         string               `json:"reason"`
	Fallback       bool                 `json:"fallback"`
	GPUID          string               `json:"gpuId,omitempty"`
	Backend        string               `json:"backend,omitempty"`
	Encoder        string               `json:"encoder,omitempty"`
}

func (s *Store) Details(ctx context.Context, id string, roots ...config.Root) (Details, error) {
	return s.DetailsPage(ctx, id, "", roots...)
}

// Only conversion results are paged here. Each page recomputes permissions
// in the same snapshot as the current file revision and processing state.
func (s *Store) DetailsPage(ctx context.Context, id, token string, roots ...config.Root) (Details, error) {
	details := Details{Jobs: []Job{}, Results: []Result{}, Attempts: []Attempt{}, Decisions: []media.Decision{}}
	filter := Filter{Cursor: token}
	resource := "file-results/" + id
	if _, err := filter.pageSize(); err != nil {
		return details, err
	}
	c, err := filter.cursor(resource)
	if err != nil {
		return details, err
	}
	var before int64
	if c.ID != "" {
		before, err = strconv.ParseInt(c.Key, 10, 64)
		if err != nil {
			return details, ErrFilter
		}
	}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return details, err
	}
	defer tx.Rollback()
	var key, last string
	row := tx.QueryRowContext(ctx, "SELECT f.added_at,f.id,"+fileColumns+" FROM files f WHERE f.id=? AND f.removed_at=0", id)
	if err := scanRow(row, &details.File, &key, &last); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return details, ErrMissing
		}
		return details, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM publications WHERE file_id=f.id AND settled_at=0)
 OR EXISTS(SELECT 1 FROM removals WHERE file_id=f.id AND settled_at=0),
 s.paused AND (`+readyRoot+`) AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.file_id=f.id AND j.finished_at=0)
 AND NOT EXISTS(SELECT 1 FROM publications p WHERE p.file_id=f.id AND p.reversed_by='' AND p.phase='clean'
  AND json_extract(p.journal,'$.retention')='retain' AND NOT coalesce(json_extract(p.journal,'$.expired'),0))
 AND NOT `+legacyProtected+`
 FROM files f JOIN roots r ON f.root_id=r.id CROSS JOIN settings s WHERE f.id=?`, id).Scan(&details.Unsettled, &details.CanDelete); err != nil {
		return details, err
	}
	details.CanDelete = details.CanDelete && !details.Unsettled
	results, err := tx.QueryContext(ctx, `SELECT h.id,coalesce(h.job_id,''),h.profile_id,h.status,h.reason,h.path,h.original_bytes,h.output_bytes,
  h.recorded_at,h.reversed_at,coalesce(p.expires_at,0),h.removed_at,
 EXISTS(SELECT 1 FROM artifacts a WHERE a.id=h.id AND a.file_id=h.file_id AND a.released_at=0 AND a.role='adjacent'
   AND h.removed_at=0 AND h.reversed_at=0 AND p.phase='clean'),
 coalesce(h.status='transcoded' AND f.identity=json_extract(p.journal,'$.original.identity')
  AND NOT EXISTS(SELECT 1 FROM workers WHERE id='local' AND paused),0),
  coalesce(p.phase='clean' AND p.expires_at>? AND p.reversed_by='' AND h.status='replaced'
    AND f.status='replaced' AND f.identity=json_extract(p.journal,'$.output.identity') AND (`+readyRoot+`)
    AND NOT EXISTS(SELECT 1 FROM jobs active WHERE active.file_id=f.id AND active.finished_at=0),0)
  FROM result_history h JOIN files f ON h.file_id=f.id JOIN roots r ON r.id=f.root_id
  LEFT JOIN publications p ON h.id=p.id AND h.job_id=p.job_id
  WHERE h.file_id=? AND (?='' OR (h.recorded_at,h.id)<(?,?))
  ORDER BY h.recorded_at DESC,h.id DESC LIMIT 51`, s.now(), id, c.ID, before, c.ID)
	if err != nil {
		return details, err
	}
	defer results.Close()
	for results.Next() {
		if len(details.Results) == 50 {
			last := details.Results[len(details.Results)-1]
			details.Next = filter.next(resource, strconv.FormatInt(last.RecordedAt, 10), last.ID)
			break
		}
		var result Result
		if err := results.Scan(&result.ID, &result.JobID, &result.ProfileID, &result.Status, &result.Reason, &result.Path, &result.OriginalBytes, &result.OutputBytes,
			&result.RecordedAt, &result.ReversedAt, &result.ExpiresAt, &result.RemovedAt, &result.CanDelete, &result.CanReplace, &result.CanRollback); err != nil {
			return details, err
		}
		result.CanDelete = result.CanDelete && details.CanDelete
		result.CanReplace = result.CanDelete && result.CanReplace && strings.EqualFold(path.Ext(result.Path), path.Ext(details.File.Path))
		result.CanRollback = result.CanRollback && !details.Unsettled
		details.Results = append(details.Results, result)
	}
	if err := results.Close(); err != nil {
		return details, err
	}
	if err := results.Err(); err != nil {
		return details, err
	}
	jobs, err := tx.QueryContext(ctx, "SELECT j.created_at,j.id,"+jobColumns+` FROM jobs j JOIN files f ON f.id=j.file_id
   WHERE j.file_id=? ORDER BY j.created_at DESC,j.id DESC LIMIT 50`, id)
	if err != nil {
		return details, err
	}
	defer jobs.Close()
	for jobs.Next() {
		var job Job
		if err := scanRow(jobs, &job, &key, &last); err != nil {
			return details, err
		}
		details.Jobs = append(details.Jobs, job)
	}
	if err := jobs.Err(); err != nil {
		return details, err
	}
	if err := details.loadAttempts(ctx, tx); err != nil {
		return details, err
	}
	return details, details.describe(ctx, tx, roots)
}

func (d *Details) loadAttempts(ctx context.Context, tx *sql.Tx) error {
	// Return a display ID only. The execution lease never crosses the UI API.
	rows, err := tx.QueryContext(ctx, `SELECT `+attemptColumns+`
 FROM attempts a JOIN jobs j ON j.id=a.job_id WHERE j.file_id=? ORDER BY a.started_at DESC,a.rowid DESC LIMIT 50`, d.File.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var a Attempt
		if err = a.scan(rows); err != nil {
			return err
		}
		d.Attempts = append(d.Attempts, a)
	}
	return rows.Err()
}

func (d *Details) describe(ctx context.Context, tx *sql.Tx, roots []config.Root) error {
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT facts FROM files WHERE id=?", d.File.ID).Scan(&raw); err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	var f media.Facts
	if err := json.Unmarshal(raw, &f); err != nil {
		return err
	}
	facts := DetailsFacts{Container: f.Container, BitDepth: f.BitDepth, Bitrate: f.Bitrate, Streams: []Stream{}}
	for _, s := range f.Streams {
		facts.Streams = append(facts.Streams, Stream{s.Type, s.Codec, s.Language, s.BitDepth, s.Transfer, media.StreamColor(s)})
	}
	d.Facts = &facts
	for _, root := range roots {
		if root.ID != d.File.RootID {
			continue
		}
		v, err := readSettings(ctx, tx)
		if err != nil {
			return err
		}
		d.Decisions = media.Preview(v.Profiles, path.Join(root.VirtualPath, d.File.Path), f)
		break
	}
	return nil
}
