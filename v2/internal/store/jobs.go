package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"slices"
	"time"
)

type Kind string

const (
	Scan      Kind = "scan"
	Probe     Kind = "probe"
	Transcode Kind = "transcode"
)

type Task struct {
	ID            string
	Kind          Kind
	RootID        string
	FileID        string
	Path          string
	Identity      string
	Bytes         int64
	Generation    int64
	ProfileID     string
	Revision      int64
	Plan          string
	Lease         string
	Epoch         int64
	Admission     int64
	Attempts      int
	WorkerID      string
	WorkerSession string
	ManualResult  string
	DurationMS    int64
	Fallback      bool
}

func (s *Store) RequestScan(ctx context.Context, rootID string) (string, error) {
	return s.scheduleScan(ctx, rootID, true)
}

// Startup and timers coalesce requests but never reset a held scan's retry
// budget. Only an explicit scan request authorizes a fresh attempt.
func (s *Store) ScheduleScan(ctx context.Context, rootID string) (string, error) {
	return s.scheduleScan(ctx, rootID, false)
}

func (s *Store) scheduleScan(ctx context.Context, rootID string, manual bool) (string, error) {
	var id string
	err := s.write(ctx, func(tx *sql.Tx) error {
		if manual {
			retired, err := tx.Exec(`UPDATE jobs SET status='superseded',finished_at=?
  WHERE kind='scan' AND root_id=? AND status='held' AND finished_at=0`, s.now(), rootID)
			if err != nil {
				return err
			}
			if n, err := retired.RowsAffected(); err != nil {
				return err
			} else if n > 0 {
				if _, err := tx.Exec("UPDATE roots SET follow_up=0 WHERE id=?", rootID); err != nil {
					return err
				}
			}
		}
		var err error
		id, err = s.requestScan(tx, rootID)
		return err
	})
	return id, err
}

func (s *Store) requestScan(tx *sql.Tx, rootID string) (string, error) {
	var id, status string
	err := tx.QueryRow(`SELECT id,status FROM jobs WHERE root_id=? AND kind='scan' AND finished_at=0`, rootID).Scan(&id, &status)
	if err == nil {
		// One durable bit coalesces requests received after traversal started.
		if status == "running" {
			_, err = tx.Exec("UPDATE roots SET follow_up=1 WHERE id=?", rootID)
		}
		return id, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	id = ID()
	err = changed(tx.Exec(`INSERT INTO jobs(id,kind,root_id,created_at)
  SELECT ?,'scan',id,? FROM roots WHERE id=? AND active`, id, s.now(), rootID))
	if err != nil {
		return "", err
	}
	return id, s.event(tx, "info", "scan_requested", rootID, id)
}

// An interrupted journal requires fresh health evidence before recovery.
// Admission of new work additionally requires all journals to be settled.
const readyRoot = "NOT r.reconciling AND " + healthyGroup
const healthyGroup = `r.active AND r.checked AND r.held_reason=''
 AND NOT EXISTS (SELECT 1 FROM roots p WHERE p.active AND p.storage_group=r.storage_group
   AND (NOT p.checked OR p.held_reason!=''))`

// Claim atomically picks an eligible job and records the attempt. The entire
// backlog stays pending during outages, so opening a hold costs one scope update.
func (s *Store) Claim(ctx context.Context, kind Kind, worker string) (*Task, error) {
	return s.claim(ctx, kind, worker, nil)
}

// Offer describes one idle, preflighted slot. Selection and ownership are
// decided together so an incompatible worker cannot consume a job attempt.
type Offer struct {
	WorkerID       string
	Session        string
	Roots          []string
	Encoders       []string
	Overwrite      bool
	MaxSourceBytes int64
}

func (s *Store) ClaimEncode(ctx context.Context, offer Offer) (*Task, error) {
	if offer.WorkerID == "" || len(offer.Roots) == 0 || offer.MaxSourceBytes <= 0 {
		return nil, nil
	}
	return s.claim(ctx, Transcode, offer.WorkerID, &offer)
}

func (s *Store) claim(ctx context.Context, kind Kind, worker string, offer *Offer) (*Task, error) {
	t := &Task{Kind: kind, Lease: ID(), WorkerID: worker}
	err := s.write(ctx, func(tx *sql.Tx) error {
		now := s.now()
		extra := ""
		args := []any{kind, now, worker}
		if offer != nil {
			t.WorkerSession = offer.Session
			roots, _ := json.Marshal(offer.Roots)
			encoders, _ := json.Marshal(offer.Encoders)
			extra = ` AND j.root_id IN (SELECT value FROM json_each(?))
    AND f.bytes BETWEEN 1 AND ?
    AND (json_extract(j.plan,'$.outputMode')='adjacent' OR ?)
    AND (NOT EXISTS(SELECT 1 FROM json_each(j.plan,'$.requiredEncoders') codec
           WHERE codec.value NOT IN (SELECT value FROM json_each(?)))
      OR (j.fallback IS NOT NULL AND NOT EXISTS(SELECT 1 FROM json_each(j.fallback,'$.requiredEncoders') codec
           WHERE codec.value NOT IN (SELECT value FROM json_each(?)))))`
			args = append(args, string(roots), offer.MaxSourceBytes, offer.Overwrite, string(encoders), string(encoders))
		}
		var fallback string
		err := tx.QueryRowContext(ctx, `SELECT j.id,j.root_id,coalesce(j.file_id,''),coalesce(f.path,''),
   coalesce(f.identity,''),coalesce(f.bytes,0),j.generation,j.profile_id,j.profile_revision,
   coalesce(j.plan,''),j.attempts,r.epoch,s.admission,coalesce(f.duration_ms,0),coalesce(j.fallback,'')
   FROM jobs j JOIN roots r ON r.id=j.root_id CROSS JOIN settings s
   LEFT JOIN files f ON f.id=j.file_id
   WHERE j.kind=? AND j.finished_at=0 AND j.status IN ('pending','waiting') AND j.due_at<=?
   AND (j.kind='scan' OR NOT EXISTS (SELECT 1 FROM workers w WHERE w.id=? AND w.paused))
   AND j.manual_result='' AND s.paused=0 AND `+readyRoot+`
   AND (j.file_id IS NULL OR (f.removed_at=0 AND f.generation=j.generation AND f.status IN ('pending','queued')
      AND NOT EXISTS(SELECT 1 FROM publications p WHERE p.file_id=j.file_id AND p.settled_at=0)
      AND NOT EXISTS(SELECT 1 FROM removals d WHERE d.file_id=j.file_id AND d.settled_at=0)
      AND (j.kind!='transcode' OR j.profile_revision=s.revision)
      AND (j.priority<1000000 OR j.kind!='transcode' OR NOT EXISTS(
       SELECT 1 FROM jobs sibling WHERE sibling.file_id=j.file_id AND sibling.finished_at=0 AND sibling.priority<1000000))
      AND NOT EXISTS(SELECT 1 FROM jobs owner WHERE owner.file_id=j.file_id AND owner.status='running')))
   AND (r.trial=0 OR NOT EXISTS(SELECT 1 FROM jobs busy JOIN roots peer ON peer.id=busy.root_id
     WHERE peer.storage_group=r.storage_group AND busy.status='running'))`+extra+`
   ORDER BY j.priority,j.created_at,j.id LIMIT 1`, args...).Scan(&t.ID, &t.RootID, &t.FileID, &t.Path,
			&t.Identity, &t.Bytes, &t.Generation, &t.ProfileID, &t.Revision, &t.Plan, &t.Attempts, &t.Epoch, &t.Admission, &t.DurationMS, &fallback)
		if err != nil {
			return err
		}
		if offer != nil && fallback != "" {
			var plan struct {
				Required []string `json:"requiredEncoders"`
			}
			if err := json.Unmarshal([]byte(t.Plan), &plan); err != nil {
				return err
			}
			for _, codec := range plan.Required {
				if !slices.Contains(offer.Encoders, codec) {
					t.Fallback = true
					break
				}
			}
			if t.Fallback {
				t.Plan = fallback
			}
		}
		t.Attempts++
		if err := changed(tx.ExecContext(ctx, `UPDATE jobs SET status='running',lease=?,attempts=?,started_at=?,
     worker_id=?,reason='',progress=NULL,speed=0,fps=0,eta_seconds=0 WHERE id=? AND status IN ('pending','waiting')`, t.Lease, t.Attempts, now, worker, t.ID)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO attempts(lease,job_id,worker_id,epoch,admission,started_at,fallback,worker_session)
     VALUES(?,?,?,?,?,?,?,?)`, t.Lease, t.ID, worker, t.Epoch, t.Admission, now, t.Fallback, t.WorkerSession); err != nil {
			return err
		}
		if kind == Transcode {
			return changed(tx.ExecContext(ctx, "UPDATE files SET status='processing',revision=revision+1 WHERE id=? AND generation=?", t.FileID, t.Generation))
		}
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// A pause stops new handoffs without invalidating those already executing.
// Generation and storage fences remain mandatory through finalization.
func checkOwner(ctx context.Context, q queryer, t Task, beforeSend bool) error {
	var epoch, admission int64
	var ready, paused, current bool
	err := q.QueryRowContext(ctx, `SELECT r.epoch,s.admission,j.profile_revision=s.revision,
   (s.paused OR (j.kind!='scan' AND EXISTS(SELECT 1 FROM workers w WHERE w.id=j.worker_id AND w.paused))),(`+readyRoot+`)
   FROM jobs j JOIN roots r ON r.id=j.root_id CROSS JOIN settings s
   WHERE j.id=? AND j.lease=? AND j.status='running' AND j.root_id=?
    AND coalesce(j.file_id,'')=? AND j.generation=? AND j.worker_id=? AND j.kind=?
    AND (j.file_id IS NULL OR EXISTS(SELECT 1 FROM files f WHERE f.id=j.file_id
      AND f.generation=j.generation AND f.identity=? AND f.path=?))`,
		t.ID, t.Lease, t.RootID, t.FileID, t.Generation, t.WorkerID, t.Kind, t.Identity, t.Path).Scan(&epoch, &admission, &current, &paused, &ready)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStale
	}
	if err != nil {
		return err
	}
	if !ready || epoch != t.Epoch {
		return ErrHeld
	}
	if beforeSend && (paused || admission != t.Admission) {
		return ErrPaused
	}
	if t.Kind == Transcode && !current {
		return ErrConflict
	}
	return nil
}

func (s *Store) Authorize(ctx context.Context, t Task) error { return checkOwner(ctx, s.db, t, true) }
func (s *Store) Current(ctx context.Context, t Task) error   { return checkOwner(ctx, s.db, t, false) }

func (s *Store) settle(tx *sql.Tx, t Task, status, reason string, due int64) error {
	now := s.now()
	finished := now
	if status == "waiting" || status == "held" {
		finished = 0
	}
	if err := changed(tx.Exec(`UPDATE jobs SET status=?,reason=?,finished_at=?,due_at=?,lease=NULL
  WHERE id=? AND lease=? AND status='running'`, status, reason, finished, due, t.ID, t.Lease)); err != nil {
		if errors.Is(err, ErrConflict) {
			return ErrStale
		}
		return err
	}
	if err := changed(tx.Exec(`UPDATE attempts SET finished_at=?,outcome=?,reason=? WHERE lease=? AND finished_at=0`, now, status, reason, t.Lease)); err != nil {
		return err
	}
	if status == "succeeded" {
		if _, err := tx.Exec("UPDATE roots SET trial=0 WHERE id=? AND epoch=? AND trial=1", t.RootID, t.Epoch); err != nil {
			return err
		}
	}
	if reason != "" {
		return s.event(tx, "warn", reason, t.RootID, t.ID)
	}
	return nil
}

// Infrastructure errors never become terminal media failures. A scope hold
// does not consume the bounded job retry budget.
func (s *Store) Suspend(ctx context.Context, t Task, reason string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		// After the group has passed recovery checks, a second missing
		// path must not monopolize its one trial slot forever.
		if t.FileID != "" && (reason == "source_changed" || reason == "source_unavailable" || reason == "permission_denied") {
			var repeated bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM attempts WHERE job_id=? AND outcome='waiting' AND reason=?)",
				t.ID, reason).Scan(&repeated); err != nil {
				return err
			}
			if repeated {
				if err := s.holdJob(tx, t, reason); err != nil {
					return err
				}
				return s.hold(tx, t.RootID, reason)
			}
		}
		if err := s.retry(tx, t, reason, 0); err != nil {
			return err
		}
		var epoch int64
		if err := tx.QueryRow("SELECT epoch FROM roots WHERE id=?", t.RootID).Scan(&epoch); err != nil {
			return err
		}
		if epoch != t.Epoch {
			return nil
		}
		return s.hold(tx, t.RootID, reason)
	})
}

func (s *Store) Release(ctx context.Context, t Task, reason string) error {
	return s.write(ctx, func(tx *sql.Tx) error { return s.retry(tx, t, reason, 0) })
}

func (s *Store) retry(tx *sql.Tx, t Task, reason string, due int64) error {
	if t.Kind == Transcode {
		var stale bool
		if err := tx.QueryRow("SELECT profile_revision!=(SELECT revision FROM settings) FROM jobs WHERE id=?", t.ID).Scan(&stale); err != nil {
			return err
		}
		if stale {
			return s.stopObsolete(tx, t)
		}
	}
	if err := s.settle(tx, t, "waiting", reason, due); err != nil {
		return err
	}
	if t.Kind == Transcode {
		return changed(tx.Exec("UPDATE files SET status='queued',revision=revision+1,reason=? WHERE id=? AND generation=?", reason, t.FileID, t.Generation))
	}
	return nil
}

// Retry backs off execution faults. Expired attempts cannot resubmit a job.
// The fourth fault retains the job for an explicit operator decision.
func (s *Store) Retry(ctx context.Context, t Task, reason string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM attempts WHERE job_id=? AND retryable", t.ID).Scan(&count); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE attempts SET retryable=1 WHERE lease=?", t.Lease); err != nil {
			return err
		}
		if count < 3 {
			delay := (5 * time.Second) << count
			delay += rand.N(delay / 4)
			return s.retry(tx, t, reason, s.now()+delay.Milliseconds())
		}
		return s.holdJob(tx, t, reason)
	})
}

func (s *Store) HoldJob(ctx context.Context, t Task, reason string) error {
	return s.write(ctx, func(tx *sql.Tx) error { return s.holdJob(tx, t, reason) })
}

func (s *Store) holdJob(tx *sql.Tx, t Task, reason string) error {
	if err := s.settle(tx, t, "held", reason, 0); err != nil {
		return err
	}
	if t.FileID != "" {
		_, err := tx.Exec(`UPDATE files SET status=CASE WHEN status='processing' THEN 'queued' ELSE status END,
    reason=?,revision=revision+1 WHERE id=? AND generation=?`, reason, t.FileID, t.Generation)
		return err
	}
	return nil
}

func (s *Store) stopObsolete(tx *sql.Tx, t Task) error {
	if err := s.settle(tx, t, "superseded", "profile_changed", 0); err != nil {
		return err
	}
	return changed(tx.Exec(`UPDATE files SET status='stopped',reason='profile_changed',revision=revision+1
  WHERE id=? AND generation=?`, t.FileID, t.Generation))
}

func (s *Store) CompleteScan(ctx context.Context, t Task) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if t.Kind != Scan {
			return ErrConflict
		}
		if err := checkOwner(ctx, tx, t, false); err != nil {
			return err
		}
		if err := s.settle(tx, t, "succeeded", "", 0); err != nil {
			return err
		}
		var followUp bool
		if err := tx.QueryRow("SELECT follow_up FROM roots WHERE id=?", t.RootID).Scan(&followUp); err != nil {
			return err
		}
		if followUp {
			if _, err := tx.Exec("UPDATE roots SET follow_up=0 WHERE id=?", t.RootID); err != nil {
				return err
			}
			if _, err := s.requestScan(tx, t.RootID); err != nil {
				return err
			}
		}
		return s.event(tx, "info", "scan_complete", t.RootID, t.ID)
	})
}
