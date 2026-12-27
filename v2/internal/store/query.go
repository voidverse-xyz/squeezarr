package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type Filter struct {
	Search, Status, Sort, Cursor       string
	RootID, WorkerID, Codec, ProfileID string
	Limit                              int
}
type Page[T any] struct {
	Items []T    `json:"items"`
	Total int64  `json:"total"`
	Next  string `json:"nextCursor,omitempty"`
}

type File struct {
	ID             string   `json:"id"`
	RootID         string   `json:"rootId"`
	Path           string   `json:"path"`
	Status         string   `json:"status"`
	Reason         string   `json:"reason"`
	Bytes          int64    `json:"bytes,string"`
	AddedAt        int64    `json:"addedAt"`
	Revision       int64    `json:"revision"`
	Codec          string   `json:"codec"`
	Color          string   `json:"color"`
	Width          int      `json:"width"`
	Height         int      `json:"height"`
	DurationMS     int64    `json:"durationMs"`
	RetentionUntil int64    `json:"retentionUntil"`
	Actions        []string `json:"actions"`
}
type Job struct {
	Test          bool     `json:"test"`
	Revision      int64    `json:"revision"`
	Priority      *int     `json:"priority"`
	DueAt         int64    `json:"dueAt"`
	CanPrioritize bool     `json:"canPrioritize"`
	Stage         string   `json:"stage"`
	Manual        bool     `json:"manual"`
	ID            string   `json:"id"`
	RootID        string   `json:"rootId"`
	Kind          Kind     `json:"kind"`
	Path          string   `json:"path"`
	Status        string   `json:"status"`
	Reason        string   `json:"reason"`
	CreatedAt     int64    `json:"createdAt"`
	StartedAt     int64    `json:"startedAt"`
	FinishedAt    int64    `json:"finishedAt"`
	Attempts      int      `json:"attempts"`
	Progress      *float64 `json:"progress"`
	WorkerID      string   `json:"workerId"`
	ProfileID     string   `json:"profileId"`
	ProfileName   string   `json:"profileName"`
	Codec         string   `json:"codec"`
	Width         int      `json:"width"`
	Height        int      `json:"height"`
	DurationMS    int64    `json:"durationMs"`
	Bytes         int64    `json:"bytes,string"`
	OutputMode    string   `json:"outputMode"`
	FPS           float64  `json:"fps"`
	Speed         float64  `json:"speed"`
	ETASeconds    int64    `json:"etaSeconds"`
}
type Event struct {
	ID        string `json:"id"`
	Level     string `json:"level"`
	Code      string `json:"code"`
	RootID    string `json:"rootId"`
	Message   string `json:"message"`
	CreatedAt int64  `json:"createdAt"`
}

type Totals struct {
	Counts       map[string]int64 `json:"counts"`
	Bytes        int64            `json:"bytes,string"`
	Saved        int64            `json:"savedBytes,string"`
	Change       int64            `json:"changeBytes,string"`
	Replacements int64            `json:"replacements"`
	Original     int64            `json:"originalBytes,string"`
	Retained     int64            `json:"retainedBytes,string"`
	Adjacent     int64            `json:"adjacentBytes,string"`
	Active       int64            `json:"activeJobs"`
}

func (s *Store) Totals(ctx context.Context) (Totals, error) {
	out := Totals{Counts: map[string]int64{"total": 0}}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT status,count(*),sum(bytes) FROM files WHERE removed_at=0 GROUP BY status")
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n, size int64
		if err := rows.Scan(&status, &n, &size); err != nil {
			return out, err
		}
		out.Counts[status] = n
		out.Counts["total"] += n
		out.Bytes += size
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM jobs WHERE finished_at=0),
  coalesce(sum(original_bytes-output_bytes) FILTER (WHERE status='replaced' AND p.settled_at>0 AND p.expires_at=0),0),
  coalesce(sum(original_bytes-output_bytes) FILTER (WHERE status='replaced'),0),
  count(*) FILTER (WHERE status='replaced'),
  (SELECT coalesce(sum(CAST(json_extract(b.journal,'$.original.bytes') AS INTEGER)),0)
    FROM publications b WHERE b.committed_at>0 AND b.reversed_by='' AND (b.expires_at>0 OR b.settled_at=0)
    AND json_extract(b.journal,'$.mode')='overwrite'),
  coalesce(sum(output_bytes) FILTER (WHERE status IN ('transcoded','rejected') AND results.path!=''),0)
  FROM result_history AS results LEFT JOIN publications p ON results.id=p.id AND results.job_id=p.job_id WHERE reversed_at=0 AND results.removed_at=0 AND EXISTS(SELECT 1 FROM files media WHERE media.id=results.file_id AND media.removed_at=0)`).
		Scan(&out.Active, &out.Saved, &out.Change, &out.Replacements, &out.Retained, &out.Adjacent)
	out.Original = out.Bytes + out.Change
	return out, err
}

var ErrFilter = errors.New("invalid_filter")

// The cursor binds the final sort tuple to a single filter. Values are
// parameters. SQL identifiers and directions come only from fixed choices.
type cursor struct {
	Query string
	Key   string
	ID    string
}

func (f Filter) pageSize() (int, error) {
	for _, value := range []string{f.WorkerID, f.RootID, f.Codec, f.ProfileID, f.Search, f.Status} {
		if len(value) > 256 || strings.IndexByte(value, 0) >= 0 {
			return 0, ErrFilter
		}
	}
	if f.Limit < 0 || f.Limit > 200 || len(f.Search) > 256 || len(f.Status) > 64 || len(f.Cursor) > 16384 {
		return 0, ErrFilter
	}
	if f.Limit == 0 {
		return 50, nil
	}
	return f.Limit, nil
}
func (f Filter) key(resource string) string {
	return fingerprint(strings.Join([]string{resource, f.Search, f.Status, f.Sort, f.WorkerID, f.RootID, f.Codec, f.ProfileID}, "\x00"))
}
func (f Filter) cursor(resource string) (cursor, error) {
	var c cursor
	if f.Cursor == "" {
		return c, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(f.Cursor)
	if err != nil || json.Unmarshal(b, &c) != nil || c.Query != f.key(resource) || c.ID == "" {
		return c, ErrFilter
	}
	return c, nil
}
func (f Filter) next(resource, key, id string) string {
	b, _ := json.Marshal(cursor{Query: f.key(resource), Key: key, ID: id})
	return base64.RawURLEncoding.EncodeToString(b)
}

// Page selection is shared by the bounded projections. None of them loads
// full stream reports or a job's executable plan into the browser.
type listing struct {
	name, columns, from, status, search, order, id string
	scope                                          string
}

func list[T File | Job | Event | Conversion | Attempt](ctx context.Context, s *Store, f Filter, l listing) (Page[T], error) {
	page := Page[T]{Items: []T{}}
	limit, err := f.pageSize()
	if err != nil {
		return page, err
	}
	c, err := f.cursor(l.name)
	if err != nil {
		return page, err
	}
	direction, op := "DESC", "<"
	switch f.Sort {
	case "", "newest":
	case "oldest":
		direction, op = "ASC", ">"
	case "name", "size":
		if l.name != "files" {
			return page, ErrFilter
		}
		if f.Sort == "name" {
			l.order = "f.path"
			direction, op = "ASC", ">"
		} else {
			l.order = "f.bytes"
		}
	default:
		return page, ErrFilter
	}
	where := " WHERE 1"
	var args []any
	if l.scope != "" {
		where += " AND a.job_id=?"
		args = append(args, l.scope)
	}
	if f.Status != "" && f.Status != "all" {
		switch {
		case l.name == "files" && f.Status == "done":
			where += " AND f.status IN ('transcoded','replaced')"
		case l.name == "files" && f.Status == "queue":
			where += " AND f.status IN ('pending','queued')"
		default:
			where += " AND " + l.status + "=?"
			args = append(args, f.Status)
		}
	}
	if f.Search != "" {
		where += " AND instr(lower(" + l.search + "),lower(?))>0"
		args = append(args, f.Search)
	}
	if l.name == "files" {
		where += " AND f.removed_at=0"
		if f.RootID != "" {
			where += " AND f.root_id=?"
			args = append(args, f.RootID)
		}
		if f.Codec != "" {
			where += " AND f.codec=?"
			args = append(args, strings.ToLower(f.Codec))
		}
		if f.ProfileID != "" {
			where += " AND EXISTS(SELECT 1 FROM jobs j WHERE j.file_id=f.id AND j.profile_id=?)"
			args = append(args, f.ProfileID)
		}
	}
	if l.name == "jobs" && f.WorkerID != "" {
		where += " AND j.worker_id=?"
		args = append(args, f.WorkerID)
	}
	// The page and its count must describe the same catalog snapshot.
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	countFrom := l.from
	if l.name == "jobs" && f.Search == "" {
		// Only text search needs the file path. Joining every historical job
		// to its file for the count slows down every page of a large queue.
		countFrom = "jobs j"
	}
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+countFrom+where, args...).Scan(&page.Total); err != nil {
		return page, err
	}
	if c.ID != "" {
		where += fmt.Sprintf(" AND (%s,%s) %s (?,?)", l.order, l.id, op)
		args = append(args, c.Key, c.ID)
	}
	query := fmt.Sprintf("SELECT %s,%s,%s FROM %s%s ORDER BY %s %s,%s %s LIMIT ?", l.order, l.id, l.columns, l.from, where, l.order, direction, l.id, direction)
	rows, err := tx.QueryContext(ctx, query, append(args, limit+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	var key, id string
	for rows.Next() {
		if len(page.Items) == limit {
			page.Next = f.next(l.name, key, id)
			break
		}
		var item T
		// The projection supplies the sort tuple through a shared row scanner.
		if err := scanRow(rows, &item, &key, &id); err != nil {
			return page, err
		}
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}

func scanRow(rows rowScanner, item any, key, id *string) error {
	switch x := item.(type) {
	case *File:
		var ready, settling bool
		err := rows.Scan(key, id, &x.ID, &x.RootID, &x.Path, &x.Status, &x.Reason, &x.Bytes, &x.AddedAt, &x.Revision, &x.Codec, &x.Color, &x.Width, &x.Height, &x.DurationMS, &x.RetentionUntil, &ready, &settling)
		x.Actions = actions(x.Status)
		if settling || (!ready || x.RetentionUntil > 0) && len(x.Actions) > 0 && x.Actions[0] == "requeue" {
			x.Actions = []string{}
		}
		return err
	case *Job:
		return rows.Scan(key, id, &x.ID, &x.RootID, &x.Kind, &x.Path, &x.Status, &x.Reason, &x.CreatedAt,
			&x.StartedAt, &x.FinishedAt, &x.Attempts, &x.Progress, &x.WorkerID, &x.ProfileID, &x.FPS, &x.Speed, &x.ETASeconds,
			&x.ProfileName, &x.Codec, &x.Width, &x.Height, &x.DurationMS, &x.Bytes, &x.OutputMode, &x.Manual,
			&x.Revision, &x.Priority, &x.DueAt, &x.CanPrioritize, &x.Stage, &x.Test)
	case *Attempt:
		return x.scan(rows, key, id)
	case *Conversion:
		return rows.Scan(key, id, &x.ID, &x.JobID, &x.ProfileID, &x.Status, &x.Reason, &x.Path, &x.OriginalBytes,
			&x.OutputBytes, &x.RecordedAt, &x.ReversedAt, &x.ExpiresAt, &x.FileID, &x.RootID, &x.SourcePath, &x.RemovedAt)
	case *Event:
		return rows.Scan(key, id, &x.ID, &x.Level, &x.Code, &x.RootID, &x.Message, &x.CreatedAt)
	default:
		return ErrFilter
	}
}

const fileColumns = `f.id,f.root_id,f.path,f.status,f.reason,f.bytes,f.added_at,f.revision,f.codec,f.color,f.width,f.height,f.duration_ms,
 coalesce((SELECT max(p.expires_at) FROM publications p WHERE p.file_id=f.id AND p.expires_at>0),0),
 f.identity!='legacy-unverified:'||f.id AND EXISTS(SELECT 1 FROM roots r WHERE r.id=f.root_id AND ` + readyRoot + `),
 EXISTS(SELECT 1 FROM publications p WHERE p.file_id=f.id AND p.settled_at=0 AND (p.claimed OR f.status!='processing')) OR EXISTS(SELECT 1 FROM removals a WHERE a.file_id=f.id AND a.settled_at=0)`
const jobColumns = `j.id,j.root_id,j.kind,coalesce(nullif(f.removed_path,''),f.path,''),j.status,j.reason,j.created_at,j.started_at,j.finished_at,j.attempts,CASE WHEN j.detail_stage='' AND j.stage NOT IN ('verifying','publishing') THEN j.progress END,
    j.worker_id,j.profile_id,j.fps,j.speed,j.eta_seconds,j.profile_name,
    j.input_codec,j.input_width,j.input_height,j.input_duration_ms,
    j.input_bytes,coalesce(json_extract(j.plan,'$.outputMode'),''),j.manual_result!='',
    j.revision,CASE WHEN j.kind='transcode' AND j.plan IS NOT NULL AND j.manual_result='' THEN (j.priority%1000000)/1000 END,
    j.due_at,j.kind='transcode' AND j.status IN ('pending','waiting') AND j.plan IS NOT NULL AND j.manual_result=''
     AND j.profile_revision=(SELECT revision FROM settings),coalesce(nullif(j.detail_stage,''),j.stage),j.test_state!=''`

type Conversion struct {
	Result
	FileID     string `json:"fileId"`
	RootID     string `json:"rootId"`
	SourcePath string `json:"sourcePath"`
}

func (s *Store) Results(ctx context.Context, f Filter) (Page[Conversion], error) {
	return list[Conversion](ctx, s, f, listing{
		name: "results",
		columns: `h.id,coalesce(h.job_id,''),h.profile_id,h.status,h.reason,h.path,h.original_bytes,h.output_bytes,
   h.recorded_at,h.reversed_at,coalesce(p.expires_at,0),h.file_id,f.root_id,coalesce(nullif(f.removed_path,''),f.path),h.removed_at`,
		from:   `result_history h JOIN files f ON f.id=h.file_id LEFT JOIN publications p ON p.id=h.id AND p.job_id=h.job_id`,
		status: "h.status", search: "coalesce(nullif(f.removed_path,''),f.path)||' '||h.path||' '||h.profile_id", order: "h.recorded_at", id: "h.id",
	})
}

func (s *Store) Files(ctx context.Context, f Filter) (Page[File], error) {
	return list[File](ctx, s, f, listing{
		name: "files", columns: fileColumns,
		from: "files f", status: "f.status", search: "f.path", order: "f.added_at", id: "f.id",
	})
}
func (s *Store) Jobs(ctx context.Context, f Filter) (Page[Job], error) {
	return list[Job](ctx, s, f, listing{
		name: "jobs", columns: jobColumns,
		from: "jobs j LEFT JOIN files f ON j.file_id=f.id", status: "j.status", search: "coalesce(nullif(f.removed_path,''),f.path,'')||' '||j.id||' '||j.reason||' '||j.kind", order: "j.created_at", id: "j.id",
	})
}
func (s *Store) Events(ctx context.Context, f Filter) (Page[Event], error) {
	return list[Event](ctx, s, f, listing{
		name: "logs", columns: "seq,level,code,root_id,subject,created_at", from: "events", status: "level", search: "code||' '||subject||' '||root_id", order: "seq", id: "seq",
	})
}

type PreviewItem struct {
	ID      string   `json:"id"`
	Path    string   `json:"path"`
	Matched bool     `json:"matched"`
	Reasons []string `json:"reasons"`
}
type PreviewPage struct {
	Page[PreviewItem]
	Matched int64 `json:"matched"`
}
