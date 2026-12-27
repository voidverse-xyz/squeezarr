package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"squeezarr/v2/internal/media"
)

// TestSource is a snapshot for a read-only probe. Repeat these checks in
// the admission transaction, including pause, storage and catalog epochs.
func (s *Store) TestSource(ctx context.Context, file string, revision int64) (Task, error) {
	if s.review {
		return Task{}, ErrConflict
	}
	return testSource(ctx, s.reader, file, revision)
}

func testSource(ctx context.Context, q queryer, file string, revision int64) (Task, error) {
	t := Task{Kind: Transcode, FileID: file}
	err := q.QueryRowContext(ctx, `SELECT f.root_id,f.path,f.identity,f.bytes,f.generation,f.duration_ms,r.epoch,s.admission,s.revision
    FROM files f JOIN roots r ON r.id=f.root_id CROSS JOIN settings s
    WHERE f.id=? AND f.revision=? AND f.removed_at=0 AND f.status NOT IN ('processing','replaced')
      AND s.paused AND `+readyRoot+` AND NOT `+legacyProtected+`
      AND NOT EXISTS(SELECT 1 FROM jobs WHERE status='running' OR test_state='active')
      AND NOT EXISTS(SELECT 1 FROM removals WHERE settled_at=0)
      AND NOT EXISTS(SELECT 1 FROM publications WHERE settled_at=0 OR (file_id=f.id AND expires_at>0))`, file, revision).
		Scan(&t.RootID, &t.Path, &t.Identity, &t.Bytes, &t.Generation, &t.DurationMS, &t.Epoch, &t.Admission, &t.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrConflict
	}
	return t, err
}

func (s *Store) BeginTest(ctx context.Context, source Task, revision int64, profile media.Profile, plan media.Plan, o Offer) (Task, error) {
	if s.review || plan.OutputMode != media.Adjacent || profile.OutputMode != media.Adjacent || plan.ProfileID != profile.ID || o.WorkerID == "" {
		return Task{}, ErrConflict
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		return Task{}, err
	}
	var t Task
	err = s.write(ctx, func(tx *sql.Tx) error {
		current, err := testSource(ctx, tx, source.FileID, revision)
		if err != nil {
			return err
		}
		if current != source {
			return ErrStale
		}
		t = current
		t.ID, t.Lease, t.Attempts = ID(), ID(), 1
		t.WorkerID, t.WorkerSession, t.DeviceID = o.WorkerID, o.Session, plan.DeviceID
		t.Fallback = plan.Fallback
		t.Plan, t.ProfileID, t.TestProfile = string(encoded), profile.ID, &profile
		now := s.now()
		if err := changed(tx.Exec(`INSERT INTO jobs(id,root_id,file_id,kind,generation,profile_id,profile_name,profile_revision,plan,
            worker_id,lease,created_at,started_at,attempts,status,test_state,stage)
            SELECT ?,?,?,'transcode',?,?,?,?,?,?,?,?,?,1,'running','active','inspecting'
            WHERE NOT EXISTS(SELECT 1 FROM workers WHERE id=? AND paused)`, t.ID, t.RootID, t.FileID, t.Generation, t.ProfileID, profile.Name, t.Revision, t.Plan, t.WorkerID, t.Lease, now, now, t.WorkerID)); err != nil {
			return err
		}
		encoder := plan.Encoder
		if t.DeviceID != "" {
			encoder = media.HardwareEncoder(plan.Args)
		}
		if _, err := tx.Exec(`INSERT INTO attempts(lease,job_id,worker_id,epoch,admission,started_at,worker_session,gpu_id,backend,encoder,selected_plan,fallback)
           VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, t.Lease, t.ID, t.WorkerID, t.Epoch, t.Admission, now, t.WorkerSession, t.DeviceID, media.Backend(encoder), encoder, t.Plan, t.Fallback); err != nil {
			return err
		}
		if err := changed(tx.Exec("UPDATE files SET status='processing',revision=revision+1 WHERE id=? AND revision=?", t.FileID, revision)); err != nil {
			return err
		}
		return s.event(tx, "info", "test_requested", t.RootID, t.ID)
	})
	return t, err
}

func (s *Store) FailTest(ctx context.Context, t Task, reason string) error {
	if t.TestProfile == nil {
		return ErrConflict
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := s.settle(tx, t, "failed", reason, 0); err != nil {
			return err
		}
		if reason != "test_failed" && reason != "publication_recovery" {
			if err := s.hold(tx, t.RootID, reason); err != nil {
				return err
			}
		}
		return changed(tx.Exec(`UPDATE files SET status=CASE WHEN EXISTS(SELECT 1 FROM jobs WHERE file_id=files.id AND finished_at=0)
        THEN 'queued' ELSE 'failed' END,reason=?,revision=revision+1 WHERE id=? AND generation=?`, reason, t.FileID, t.Generation))
	})
}

func (s *Store) FinishTest(ctx context.Context, t Task) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		return changed(tx.Exec("UPDATE jobs SET test_state='finished' WHERE id=? AND test_state='active' AND finished_at>0", t.ID))
	})
}
