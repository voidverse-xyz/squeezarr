package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// The sort key has three components. Overwrites come after all adjacent
// encodes for the same file. The final tie-breaker retains profile order.
const (
	priorityBand  = 1_000
	overwriteBand = 1_000_000
)

func priorityKey(priority, order int, overwrite bool) int {
	key := priority*priorityBand + order
	if overwrite {
		key += overwriteBand
	}
	return key
}

func (s *Store) Job(ctx context.Context, id string) (Job, error) {
	return readJob(ctx, s.reader, id)
}

func readJob(ctx context.Context, q queryer, id string) (Job, error) {
	var job Job
	var key, last string
	row := q.QueryRowContext(ctx, "SELECT j.created_at,j.id,"+jobColumns+`
 FROM jobs j LEFT JOIN files f ON f.id=j.file_id WHERE j.id=?`, id)
	err := scanRow(row, &job, &key, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrMissing
	}
	return job, err
}

func (s *Store) Prioritize(ctx context.Context, id string, revision int64, priority int) (Job, error) {
	var updated Job
	if priority < 0 || priority >= priorityBand || revision < 1 {
		return updated, ErrFilter
	}
	if s.review {
		return updated, ErrConflict
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		job, err := readJob(ctx, tx, id)
		if err != nil {
			return err
		}
		if job.Revision != revision || !job.CanPrioritize {
			return ErrConflict
		}
		// Change only the operator priority. Preserve the overwrite barrier,
		// relative profile order, all retry deadlines and admission fences.
		if err := changed(tx.Exec(`UPDATE jobs SET priority=priority-(priority%?)+(priority%?)+?,
    revision=revision+1 WHERE id=? AND revision=? AND status IN ('pending','waiting')`,
			overwriteBand, priorityBand, priority*priorityBand, id, revision)); err != nil {
			return err
		}
		if err := s.event(tx, "info", "priority_updated", job.RootID, id); err != nil {
			return err
		}
		updated, err = readJob(ctx, tx, id)
		return err
	})
	return updated, err
}

func (s *Store) JobAttempts(ctx context.Context, id string, f Filter) (Page[Attempt], error) {
	if _, err := s.Job(ctx, id); err != nil {
		return Page[Attempt]{}, err
	}
	return list[Attempt](ctx, s, f, listing{
		name: "attempts/" + id, from: "attempts a", scope: id,
		columns: attemptColumns, status: "a.outcome", search: "a.worker_id||' '||a.reason",
		order: "a.started_at", id: "a.rowid",
	})
}

const attemptColumns = `a.rowid,a.job_id,a.worker_id,a.started_at,a.finished_at,a.outcome,a.reason,a.fallback,a.gpu_id,a.backend,a.encoder,a.selected_plan,a.verification`

// Stage updates are durable and lease-fenced. The actual publisher still
// owns admission and cancellation through its journal.
const (
	Transferring = "transferring"
	Quality      = "quality"
	Encoding     = "encoding"
	Verifying    = "verifying"
	Publishing   = "publishing"
)

func (s *Store) Stage(ctx context.Context, t Task, stage string) error {
	detail := ""
	if stage == Quality || stage == Transferring {
		detail, stage = stage, Verifying
	}
	if t.Kind != Transcode || (stage != Encoding && stage != Verifying && stage != Publishing) {
		return ErrConflict
	}
	result, err := s.db.ExecContext(ctx, `UPDATE jobs SET stage=?,detail_stage=? WHERE id=? AND kind='transcode'
  AND status='running' AND lease=? AND worker_id=?`, stage, detail, t.ID, t.Lease, t.WorkerID)
	err = changed(result, err)
	if errors.Is(err, ErrConflict) {
		return ErrStale
	}
	return s.notify(err)
}

// Reconciliation may belong to a finished or superseded attempt. Record
// its activity, but only change the display reason of the running owner.
func (s *Store) RecordLease(ctx context.Context, t Task, level, code string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		reason := ""
		if code == "smb_lease_wait" {
			reason = code
		}
		if _, err := tx.Exec(`UPDATE jobs SET reason=? WHERE id=? AND lease=? AND status='running'
            AND reason IN ('','smb_lease_wait')`, reason, t.ID, t.Lease); err != nil {
			return err
		}
		return s.event(tx, strings.ToLower(level), code, t.RootID, t.FileID)
	})
}
