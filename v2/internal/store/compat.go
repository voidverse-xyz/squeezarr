package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// The v1 API uses numbered pages and JavaScript numbers. Keep its projections
// independent of v2 cursor queries and refuse lossy or oversized responses.
var ErrCompatLimit = errors.New("upgrade_required")

const compatMaxBytes int64 = 1<<53 - 1

type CompatWindow struct {
	Page  int `json:"page"`
	Limit int `json:"limit"`
}

func (w CompatWindow) offset() (int, error) {
	if w.Page < 1 || w.Limit < 1 || w.Limit > 200 {
		return 0, ErrFilter
	}
	if w.Page-1 > 100000/w.Limit {
		return 0, ErrCompatLimit
	}
	return (w.Page - 1) * w.Limit, nil
}

type CompatFile struct {
	ID        string         `json:"fileId"`
	RootID    string         `json:"rootId"`
	Path      string         `json:"path"`
	Status    string         `json:"status"`
	Error     string         `json:"errorMessage,omitempty"`
	Bytes     int64          `json:"size"`
	Revision  int64          `json:"revision"`
	AddedAt   int64          `json:"addedAt"`
	StartedAt int64          `json:"processingStartedAt,omitempty"`
	Results   []CompatResult `json:"transcodeResults"`
}

type CompatResult struct {
	ID          string `json:"resultId"`
	ProfileID   string `json:"settingId"`
	ProfileName string `json:"settingName"`
	RetainedID  string `json:"retainedId,omitempty"`
	Status      string `json:"status"`
	Path        string `json:"outputPath,omitempty"`
	Input       int64  `json:"inputSize"`
	Output      int64  `json:"outputSize"`
	CompletedAt int64  `json:"completedAt"`
	Mode        string `json:"outputMode,omitempty"`
	Error       string `json:"error,omitempty"`
}

type CompatCatalog struct {
	CompatWindow
	Items []CompatFile     `json:"items"`
	Total int64            `json:"total"`
	Stats map[string]int64 `json:"stats"`
}

func (s *Store) CompatFiles(ctx context.Context, w CompatWindow, status string) (CompatCatalog, error) {
	page := CompatCatalog{CompatWindow: w, Items: []CompatFile{}, Stats: map[string]int64{
		"total": 0, "queued": 0, "processing": 0, "done": 0, "failed": 0, "rejected": 0, "stopped": 0, "ignored": 0,
	}}
	offset, err := w.offset()
	if err != nil {
		return page, err
	}
	first, second := status, status
	switch status {
	case "done":
		first, second = "transcoded", "replaced"
	case "queued":
		second = "pending"
	case "", "pending", "processing", "transcoded", "replaced", "failed", "rejected", "stopped", "ignored":
	default:
		return page, ErrFilter
	}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	counts, err := tx.QueryContext(ctx, "SELECT status,count(*) FROM files WHERE removed_at=0 GROUP BY status")
	if err != nil {
		return page, err
	}
	defer counts.Close()
	for counts.Next() {
		var state string
		var n int64
		if err := counts.Scan(&state, &n); err != nil {
			return page, err
		}
		if status == "" || state == first || state == second {
			page.Total += n
		}
		switch state {
		case "pending":
			state = "queued"
		case "transcoded", "replaced":
			state = "done"
		}
		page.Stats[state] += n
		page.Stats["total"] += n
	}
	if err := counts.Err(); err != nil {
		return page, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,root_id,path,status,reason,bytes,revision,added_at,
       coalesce((SELECT started_at FROM jobs WHERE file_id=f.id AND status='running' AND kind='transcode'),0)
       FROM files f WHERE removed_at=0 AND (?='' OR status IN (?,?))
       ORDER BY added_at DESC,id DESC LIMIT ? OFFSET ?`, status, first, second, w.Limit, offset)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	ids := []string{}
	index := map[string]int{}
	for rows.Next() {
		f := CompatFile{Results: []CompatResult{}}
		if err := rows.Scan(&f.ID, &f.RootID, &f.Path, &f.Status, &f.Error, &f.Bytes, &f.Revision, &f.AddedAt, &f.StartedAt); err != nil {
			return page, err
		}
		if f.Bytes > compatMaxBytes {
			return page, ErrCompatLimit
		}
		index[f.ID] = len(page.Items)
		ids = append(ids, f.ID)
		page.Items = append(page.Items, f)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(ids) == 0 {
		return page, nil
	}
	// One bounded lookup for the whole page. Never return a partial set of
	// results that an older client could mistake for a complete history.
	encoded, _ := json.Marshal(ids)
	history, err := tx.QueryContext(ctx, `SELECT h.file_id,h.id,h.profile_id,coalesce(nullif(j.profile_name,''),h.profile_id),
        coalesce(l.retained_id,''),h.status,h.path,h.original_bytes,h.output_bytes,h.recorded_at,
        coalesce(json_extract(j.plan,'$.outputMode'),''),h.reason
      FROM result_history h LEFT JOIN jobs j ON h.job_id=j.id
      LEFT JOIN legacy_results l ON h.job_id IS NULL AND l.id=h.id
      WHERE h.file_id IN (SELECT value FROM json_each(?)) AND h.removed_at=0 AND h.reversed_at=0
      ORDER BY h.recorded_at DESC,h.id DESC LIMIT 201`, string(encoded))
	if err != nil {
		return page, err
	}
	defer history.Close()
	for count := 0; history.Next(); count++ {
		var owner string
		var h CompatResult
		if err := history.Scan(&owner, &h.ID, &h.ProfileID, &h.ProfileName, &h.RetainedID, &h.Status, &h.Path, &h.Input, &h.Output, &h.CompletedAt, &h.Mode, &h.Error); err != nil {
			return page, err
		}
		if count >= 200 || h.Input > compatMaxBytes || h.Output > compatMaxBytes {
			return page, ErrCompatLimit
		}
		if h.Status == "transcoded" {
			h.Status = "done"
		}
		f := &page.Items[index[owner]]
		f.Results = append(f.Results, h)
	}
	return page, history.Err()
}

type CompatJob struct {
	ID, FileID, ProfileID, Status, Reason string
	Kind                                  Kind
	CreatedAt, StartedAt, FinishedAt      int64
	Progress                              *float64
}

func (s *Store) CompatJobs(ctx context.Context, w CompatWindow) (Page[CompatJob], error) {
	out := Page[CompatJob]{Items: []CompatJob{}}
	offset, err := w.offset()
	if err != nil {
		return out, err
	}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,coalesce(file_id,''),profile_id,kind,status,reason,created_at,started_at,finished_at,progress
      FROM jobs ORDER BY CASE WHEN status='running' THEN 0 WHEN finished_at=0 THEN 1
      WHEN status='succeeded' THEN 3 ELSE 2 END,created_at DESC,id DESC LIMIT ? OFFSET ?`, w.Limit, offset)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var j CompatJob
		if err := rows.Scan(&j.ID, &j.FileID, &j.ProfileID, &j.Kind, &j.Status, &j.Reason, &j.CreatedAt, &j.StartedAt, &j.FinishedAt, &j.Progress); err != nil {
			return out, err
		}
		out.Items = append(out.Items, j)
	}
	return out, rows.Err()
}

type CompatStats struct {
	CompatWindow
	Current   int64               `json:"currentLibrarySize"`
	Original  int64               `json:"originalLibrarySize"`
	Input     int64               `json:"transcodedInputSize"`
	Output    int64               `json:"transcodedOutputSize"`
	Saved     int64               `json:"savedSize"`
	Files     int64               `json:"fileCount"`
	Count     int64               `json:"convertedCount"`
	Converted []CompatReplacement `json:"converted"`
	HasMore   bool                `json:"hasMore"`
}

type CompatReplacement struct {
	FileID      string `json:"fileId"`
	RootID      string `json:"rootId"`
	Path        string `json:"path"`
	FileName    string `json:"fileName"`
	Status      string `json:"fileStatus"`
	Input       int64  `json:"originalSize"`
	Output      int64  `json:"outputSize"`
	CompletedAt int64  `json:"completedAt"`
	Mode        string `json:"outputMode,omitempty"`
	ProfileName string `json:"settingName"`
}

func (s *Store) CompatStats(ctx context.Context, w CompatWindow) (CompatStats, error) {
	out := CompatStats{CompatWindow: w, Converted: []CompatReplacement{}}
	offset, err := w.offset()
	if err != nil {
		return out, err
	}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(bytes),0) FROM files WHERE removed_at=0").Scan(&out.Files, &out.Current); err != nil {
		return out, err
	}
	const replaced = ` FROM result_history h JOIN files f ON f.id=h.file_id LEFT JOIN jobs j ON j.id=h.job_id
        WHERE f.removed_at=0 AND h.status='replaced' AND h.reversed_at=0 AND h.removed_at=0`
	if err = tx.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(h.original_bytes),0),coalesce(sum(h.output_bytes),0)"+replaced).
		Scan(&out.Count, &out.Input, &out.Output); err != nil {
		return out, err
	}
	out.Saved = out.Input - out.Output
	out.Original = out.Current + out.Saved
	if max(out.Input, out.Output, out.Current, out.Original) > compatMaxBytes {
		return out, ErrCompatLimit
	}
	rows, err := tx.QueryContext(ctx, `SELECT f.id,f.root_id,f.path,f.status,h.original_bytes,h.output_bytes,h.recorded_at,
        coalesce(json_extract(j.plan,'$.outputMode'),''),coalesce(nullif(j.profile_name,''),h.profile_id)`+
		replaced+" ORDER BY h.recorded_at DESC,h.id DESC LIMIT ? OFFSET ?", w.Limit, offset)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var c CompatReplacement
		if err := rows.Scan(&c.FileID, &c.RootID, &c.Path, &c.Status, &c.Input, &c.Output, &c.CompletedAt, &c.Mode, &c.ProfileName); err != nil {
			return out, err
		}
		out.Converted = append(out.Converted, c)
	}
	out.HasMore = int64(offset+len(out.Converted)) < out.Count
	return out, rows.Err()
}
