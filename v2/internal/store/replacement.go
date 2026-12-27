package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"strings"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
)

// Replacement is a one-shot manual operation. Recheck the exact previous
// publication, catalog identity and pause before granting a lease. It must
// never turn into a normal re-encode or replay unattended after a restart.
func (s *Store) Replacement(ctx context.Context, id, fileID string, revision int64) (Task, error) {
	t := Task{ID: ID(), Lease: ID(), FileID: fileID, Kind: Transcode, WorkerID: "local", Attempts: 1, ManualResult: id}
	err := s.write(ctx, func(tx *sql.Tx) error {
		prior, err := readPublication(tx.QueryRowContext(ctx, publicationQuery+" WHERE p.id=?", id))
		if err != nil {
			return err
		}
		j := prior.Journal
		if !prior.Settled || j.Phase != publication.Clean || j.Mode != media.Adjacent || prior.Task.FileID != fileID ||
			!strings.EqualFold(path.Ext(j.Source), path.Ext(j.Destination)) {
			return ErrConflict
		}
		var name, planJSON string
		err = tx.QueryRowContext(ctx, `SELECT f.root_id,f.generation,f.identity,f.path,f.bytes,f.duration_ms,r.epoch,
   s.admission,s.revision,j.profile_id,j.profile_name,coalesce(a.selected_plan,CASE WHEN a.fallback THEN j.fallback ELSE j.plan END)
   FROM files f JOIN roots r ON r.id=f.root_id CROSS JOIN settings s
   JOIN results h ON h.file_id=f.id JOIN jobs j ON j.id=h.job_id JOIN attempts a ON a.job_id=j.id
   JOIN artifacts output ON output.id=h.id AND output.file_id=f.id
   WHERE f.id=? AND f.removed_at=0 AND f.revision=? AND f.identity=? AND s.paused
    AND h.id=? AND h.status='transcoded' AND h.removed_at=0 AND h.reversed_at=0
    AND a.lease=? AND a.outcome='succeeded'
    AND output.released_at=0 AND output.role='adjacent' AND output.path=? AND output.identity=?
    AND `+readyRoot+`
    AND NOT `+legacyProtected+`
    AND NOT EXISTS(SELECT 1 FROM workers WHERE id='local' AND paused)
    AND NOT EXISTS(SELECT 1 FROM jobs busy WHERE busy.file_id=f.id AND busy.finished_at=0)
    AND NOT EXISTS(SELECT 1 FROM removals d WHERE d.file_id=f.id AND d.settled_at=0)
    AND NOT EXISTS(SELECT 1 FROM publications p WHERE p.file_id=f.id AND (p.settled_at=0 OR
       (p.reversed_by='' AND p.phase='clean' AND json_extract(p.journal,'$.retention')='retain'
       AND NOT coalesce(json_extract(p.journal,'$.expired'),0))))`,
			fileID, revision, j.Original.Identity, id, prior.Task.Lease, j.Destination, j.Output.Identity).
			Scan(&t.RootID, &t.Generation, &t.Identity, &t.Path, &t.Bytes, &t.DurationMS, &t.Epoch,
				&t.Admission, &t.Revision, &t.ProfileID, &name, &planJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		var plan media.Plan
		if err = json.Unmarshal([]byte(planJSON), &plan); err != nil {
			return err
		}
		if plan.OutputMode != media.Adjacent || plan.ProfileID != t.ProfileID || plan.Extension != j.Extension {
			return ErrConflict
		}
		plan.OutputMode, plan.Prefix, plan.Suffix = media.Overwrite, "", ""
		raw, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		t.Plan = string(raw)
		now := s.now()
		_, err = tx.Exec(`INSERT INTO jobs(id,root_id,file_id,kind,generation,profile_id,profile_name,profile_revision,plan,
    worker_id,lease,created_at,started_at,attempts,status,manual_result,stage)
    VALUES(?,?,?,'transcode',?,?,?,?,?,'local',?,?,?,1,'running',?,'inspecting')`,
			t.ID, t.RootID, fileID, t.Generation, t.ProfileID, name, t.Revision, t.Plan, t.Lease, now, now, id)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO attempts(lease,job_id,worker_id,epoch,admission,started_at)
    VALUES(?,?,'local',?,?,?)`, t.Lease, t.ID, t.Epoch, t.Admission, now)
		if err != nil {
			return err
		}
		if err := changed(tx.Exec(`UPDATE files SET status='processing',reason='replacement_requested',revision=revision+1
   WHERE id=? AND revision=?`, fileID, revision)); err != nil {
			return err
		}
		return s.event(tx, "info", "replacement_requested", t.RootID, t.ID)
	})
	return t, err
}

func (s *Store) CancelReplacement(ctx context.Context, t Task) error {
	if t.ManualResult == "" {
		return ErrConflict
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := s.settle(tx, t, "cancelled", "replacement_failed", 0); err != nil {
			return err
		}
		return changed(tx.Exec(`UPDATE files SET status='stopped',reason='replacement_failed',revision=revision+1
   WHERE id=? AND generation=?`, t.FileID, t.Generation))
	})
}
