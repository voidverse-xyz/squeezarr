package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

// Observe is intentionally bounded by the scan batch size. Files from a
// partial walk remain catalogued, including entries we did not get to visit.
func (s *Store) Observe(ctx context.Context, scan Task, batch []storage.Observation) error {
	if scan.Kind != Scan || len(batch) > 256 {
		return ErrConflict
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := checkOwner(ctx, tx, scan, false); err != nil {
			return err
		}
		for _, item := range batch {
			if storage.Reserved(item.Path) {
				continue
			}
			if err := s.observe(tx, scan, item); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) observe(tx *sql.Tx, scan Task, item storage.Observation) error {
	var id, prior, status, reason string
	var generation int64
	var reserved bool
	var changedDuringScan bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM artifacts WHERE root_id=? AND path=? AND released_at=0),
   EXISTS(SELECT 1 FROM scan_changes WHERE scan_id=? AND path=?)`,
		scan.RootID, item.Path, scan.ID, item.Path).Scan(&reserved, &changedDuringScan); err != nil {
		return err
	}
	if changedDuringScan {
		// This batch may predate a completed mutation. Let a fresh traversal
		// observe the final name, including any external file created since.
		_, err := tx.Exec("UPDATE roots SET follow_up=1 WHERE id=? AND follow_up=0", scan.RootID)
		return err
	}
	if reserved {
		return nil
	}
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM files f JOIN publications p ON f.id=p.file_id
   WHERE f.root_id=? AND f.path=? AND (p.settled_at=0 OR p.expires_at>0))
   OR EXISTS(SELECT 1 FROM removals WHERE root_id=? AND source=? AND settled_at=0)`, scan.RootID, item.Path, scan.RootID, item.Path).Scan(&reserved); err != nil {
		return err
	}
	if reserved {
		return nil
	}
	err := tx.QueryRow("SELECT id,identity,status,generation,reason FROM files WHERE root_id=? AND path=?", scan.RootID, item.Path).Scan(&id, &prior, &status, &generation, &reason)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		id, generation = ID(), 1
		_, err = tx.Exec(`INSERT INTO files(id,root_id,path,identity,bytes,status,added_at,last_scan)
    VALUES (?,?,?,?,?,'pending',?,?)`, id, scan.RootID, item.Path, item.Identity, item.Bytes, s.now(), scan.ID)
	case err != nil:
		return err
	case prior == item.Identity || status == "processing":
		_, err = tx.Exec("UPDATE files SET last_scan=? WHERE id=?", scan.ID, id)
		return err
	case status == "stopped" || status == "failed" || reason == "legacy_unverified":
		// Refresh the version for a later explicit requeue. An imported
		// placeholder identity is not evidence of a new source.
		_, err = tx.Exec(`UPDATE files SET last_scan=?,identity=?,bytes=?,generation=generation+1,revision=revision+1,
   facts=NULL,codec='',width=0,height=0,duration_ms=0,color='' WHERE id=?`, scan.ID, item.Identity, item.Bytes, id)
		return err
	default:
		// Changed bytes invalidate stale probes and plans. Never invalidate a live
		// publisher from a scanner. It owns its final identity check.
		if err = s.cancelJobs(tx, id, "source_changed"); err != nil {
			return err
		}
		generation++
		_, err = tx.Exec(`UPDATE files SET identity=?,bytes=?,status='pending',reason='source_changed',
    revision=revision+1,generation=?,last_scan=?,facts=NULL,codec='',width=0,height=0,duration_ms=0,color=''
    WHERE id=?`, item.Identity, item.Bytes, generation, scan.ID, id)
	}
	if err != nil {
		return err
	}
	return s.enqueueProbe(tx, scan.RootID, id, generation, item.Bytes)
}

func (s *Store) enqueueProbe(tx *sql.Tx, root, id string, generation, size int64) error {
	// Within a priority band use file size as the probe ordering key.
	_, err := tx.Exec(`INSERT INTO jobs(id,kind,root_id,file_id,generation,priority,created_at)
  VALUES (?,'probe',?,?,?,?,?)`, ID(), root, id, generation, size, s.now())
	return err
}

type Candidate struct {
	Name     string
	Plan     media.Plan
	Fallback *media.Plan
	Priority int
}

func (s *Store) CompleteProbe(ctx context.Context, t Task, facts media.Facts, revision int64, plans []Candidate, reason string) error {
	if t.Kind != Probe {
		return ErrConflict
	}
	raw, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := checkOwner(ctx, tx, t, false); err != nil {
			return err
		}
		var current int64
		if err := tx.QueryRow("SELECT revision FROM settings").Scan(&current); err != nil {
			return err
		}
		if current != revision {
			return ErrConflict
		}
		status := "ignored"
		if len(plans) > 0 {
			status = "queued"
			reason = ""
		}
		if err := changed(tx.Exec(`UPDATE files SET facts=?,codec=?,width=?,height=?,duration_ms=?,color=?,
    revision=revision+1,status=?,reason=? WHERE id=? AND generation=? AND identity=?`,
			string(raw), facts.Codec, facts.Width, facts.Height, facts.DurationMS, facts.Color, status, reason, t.FileID, t.Generation, t.Identity)); err != nil {
			return err
		}
		// Probe jobs predate the metadata they discover. Capture it while the
		// source generation and the completion decision are still fenced.
		if err := changed(tx.Exec(`UPDATE jobs SET input_codec=?,input_width=?,input_height=?,
		 input_duration_ms=?,input_bytes=? WHERE id=? AND lease=?`,
			facts.Codec, facts.Width, facts.Height, facts.DurationMS, t.Bytes, t.ID, t.Lease)); err != nil {
			return err
		}
		if err := s.settle(tx, t, "succeeded", "", 0); err != nil {
			return err
		}
		for i, p := range plans {
			data, err := json.Marshal(p.Plan)
			if err != nil {
				return err
			}
			// Adjacent jobs must finish before any overwrite of the same generation.
			priority := priorityKey(p.Priority, i, p.Plan.OutputMode == media.Overwrite)
			var fallback any
			if p.Fallback != nil {
				raw, err := json.Marshal(p.Fallback)
				if err != nil {
					return err
				}
				fallback = string(raw)
			}
			_, err = tx.Exec(`INSERT INTO jobs(id,kind,root_id,file_id,generation,profile_id,profile_revision,plan,priority,created_at,fallback,profile_name)
    VALUES (?,'transcode',?,?,?,?,?,?,?,?,?,?)`, ID(), t.RootID, t.FileID, t.Generation, p.Plan.ProfileID, revision, string(data), priority, s.now(), fallback, p.Name)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) FailProbe(ctx context.Context, t Task, reason string) error {
	if t.Kind != Probe {
		return ErrConflict
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := checkOwner(ctx, tx, t, false); err != nil {
			return err
		}
		if err := s.settle(tx, t, "failed", reason, 0); err != nil {
			return err
		}
		return changed(tx.Exec("UPDATE files SET status='failed',reason=?,revision=revision+1 WHERE id=? AND generation=?", reason, t.FileID, t.Generation))
	})
}

func (s *Store) cancelJobs(tx *sql.Tx, id, reason string) error {
	now := s.now()
	if _, err := tx.Exec(`UPDATE attempts SET outcome='cancelled',reason=?,finished_at=? WHERE finished_at=0 AND job_id IN
  (SELECT id FROM jobs WHERE file_id=? AND finished_at=0)`, reason, now, id); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE jobs SET status='cancelled',reason=?,finished_at=?,lease=NULL WHERE file_id=? AND finished_at=0", reason, now, id)
	return err
}

func actions(status string) []string {
	switch status {
	case "pending", "queued", "processing":
		return []string{"stop"}
	case "failed", "transcoded", "replaced", "rejected", "stopped", "ignored":
		return []string{"requeue"}
	default:
		return []string{}
	}
}

type Selection struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
}

// Validate selection shape once before touching storage. Duplicates must
// never allow a later item in a request to act on the first one's changes.
func ValidateSelection(items []Selection, action string) error {
	if len(items) < 1 || len(items) > 200 || (action != "stop" && action != "requeue") {
		return ErrFilter
	}
	seen := map[string]bool{}
	for _, item := range items {
		if item.ID == "" || len(item.ID) > 128 || seen[item.ID] || item.Revision < 1 {
			return ErrFilter
		}
		seen[item.ID] = true
	}
	return nil
}

func (s *Store) RequeueSources(ctx context.Context, items []Selection) (map[string]Task, error) {
	raw, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	rows, err := s.reader.QueryContext(ctx, `SELECT f.id,f.root_id,f.path,f.identity,r.epoch
  FROM json_each(?) selection JOIN files f ON f.id=json_extract(selection.value,'$.id')
  JOIN roots r ON r.id=f.root_id WHERE f.revision=json_extract(selection.value,'$.revision')
  AND f.removed_at=0 AND f.status IN ('failed','transcoded','replaced','rejected','stopped','ignored')
  AND f.identity!='legacy-unverified:'||f.id
  AND NOT EXISTS(SELECT 1 FROM publications p WHERE p.file_id=f.id AND p.expires_at>0)
  AND `+readyRoot, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sources := map[string]Task{}
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.FileID, &t.RootID, &t.Path, &t.Identity, &t.Epoch); err != nil {
			return nil, err
		}
		sources[t.FileID] = t
	}
	return sources, rows.Err()
}

// Batch applies only explicit, versioned selections. Expected conflicts are
// local to that entry. A database error rolls back the entire request.
func (s *Store) Batch(ctx context.Context, items []Selection, action string, inspected map[string]int64) ([]error, error) {
	if err := ValidateSelection(items, action); err != nil {
		return nil, err
	}
	outcomes := make([]error, len(items))
	err := s.write(ctx, func(tx *sql.Tx) error {
		for i, item := range items {
			err := s.fileAction(tx, item.ID, item.Revision, action, inspected[item.ID])
			switch err {
			case nil, ErrMissing, ErrConflict, ErrHeld, ErrPending:
				outcomes[i] = err
			default:
				return err
			}
		}
		return nil
	})
	return outcomes, err
}

// Policy-only changes reuse observations for the exact same source version.
// An explicit requeue always requests an independent, fresh probe.
func (s *Store) CachedFacts(ctx context.Context, t Task) (*media.Facts, error) {
	var data []byte
	err := s.reader.QueryRowContext(ctx, `SELECT facts FROM files WHERE id=? AND identity=?
  AND generation=? AND reason='profile_changed' AND facts IS NOT NULL`, t.FileID, t.Identity, t.Generation).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var facts media.Facts
	if err := json.Unmarshal(data, &facts); err != nil {
		return nil, err
	}
	if len(facts.Streams) == 0 || facts.Bytes != t.Bytes {
		return nil, nil
	}
	return &facts, nil
}

func (s *Store) fileAction(tx *sql.Tx, id string, revision int64, action string, epoch int64) error {
	var status, root string
	var current, generation, size int64
	err := tx.QueryRow("SELECT status,revision,root_id,generation,bytes FROM files WHERE id=? AND removed_at=0", id).Scan(&status, &current, &root, &generation, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMissing
	}
	if err != nil {
		return err
	}
	legal := actions(status)
	if current != revision || len(legal) != 1 || legal[0] != action {
		return ErrConflict
	}
	var blocked bool
	// Even after the deadline, cleanup must prove and remove the retained
	// copy before another generation can replace the current destination.
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM publications
    WHERE file_id=? AND ((settled_at=0 AND claimed) OR (?='requeue' AND (settled_at=0 OR expires_at>0))))
    OR EXISTS(SELECT 1 FROM removals WHERE file_id=? AND settled_at=0)`, id, action, id).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return ErrPending
	}
	if action == "requeue" {
		var ready bool
		if err = tx.QueryRow("SELECT r.epoch=? AND "+readyRoot+` AND EXISTS(
  SELECT 1 FROM files f WHERE f.id=? AND f.identity!='legacy-unverified:'||f.id)
  FROM roots r WHERE id=?`, epoch, id, root).Scan(&ready); err != nil {
			return err
		}
		if !ready {
			return ErrHeld
		}
	}
	if err = s.cancelJobs(tx, id, "user_"+action); err != nil {
		return err
	}
	next := "stopped"
	if action == "requeue" {
		next = "pending"
		if err = s.enqueueProbe(tx, root, id, generation+1, size); err != nil {
			return err
		}
	}
	if err = changed(tx.Exec("UPDATE files SET status=?,reason=?,generation=generation+1,revision=revision+1 WHERE id=?", next, "user_"+action, id)); err != nil {
		return err
	}
	return s.event(tx, "info", "user_"+action, root, id)
}
