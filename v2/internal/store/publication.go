package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/storage"
)

// Publication binds a filesystem journal to an exact attempt. Reconciliation
// can retire an abandoned stage or finish cleanup, never start a new commit.
type Publication struct {
	Task    Task
	Journal publication.Journal
	Settled bool
	Expiry  int64
}

type rowScanner interface{ Scan(...any) error }

const publicationQuery = `SELECT p.journal,p.settled_at!=0,p.expires_at,
 j.id,j.file_id,j.kind,j.generation,j.profile_id,j.root_id,p.lease,
 p.id,p.phase,p.committed_at>0,p.claimed,p.journal_hash,f.path,
 p.file_id=j.file_id AND f.root_id=j.root_id AND a.job_id=j.id,
 (SELECT epoch FROM roots WHERE id=j.root_id)
 FROM publications p JOIN jobs j ON j.id=p.job_id
 JOIN files f ON f.id=p.file_id JOIN attempts a ON a.lease=p.lease`

func readPublication(row rowScanner) (Publication, error) {
	var p Publication
	var raw []byte
	t := &p.Task
	var id, phase, digest string
	var committed, claimed, linked bool
	err := row.Scan(&raw, &p.Settled, &p.Expiry, &t.ID, &t.FileID, &t.Kind, &t.Generation, &t.ProfileID, &t.RootID, &t.Lease,
		&id, &phase, &committed, &claimed, &digest, &t.Path, &linked, &t.Epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrMissing
	}
	if err != nil {
		return p, err
	}
	if err = json.Unmarshal(raw, &p.Journal); err != nil {
		return p, err
	}
	j := p.Journal
	terminal := phase == publication.Clean || phase == publication.RolledBack
	mustCommit := phase == publication.Committed || phase == publication.RemovingBackup || phase == publication.Clean
	if !linked || digest != fingerprint(string(raw)) || id != j.ID || phase != j.Phase || t.RootID != j.RootID ||
		t.Path != j.Source || terminal != p.Settled || committed != mustCommit || committed && !claimed {
		return Publication{}, ErrConflict
	}
	t.Identity = p.Journal.Original.Identity
	t.Bytes = p.Journal.Original.Bytes
	return p, nil
}

func (s *Store) Publication(ctx context.Context, id string) (Publication, error) {
	return readPublication(s.reader.QueryRowContext(ctx, publicationQuery+" WHERE p.id=?", id))
}

// Walk open records at startup before admitting new work. Keyset paging
// allows reconciliation to write without holding a read transaction open.
func (s *Store) Recovery(ctx context.Context, group, after string) ([]Publication, error) {
	rows, err := s.reader.QueryContext(ctx, publicationQuery+` JOIN roots r ON r.id=j.root_id
   WHERE r.storage_group=? AND p.settled_at=0 AND p.id>? ORDER BY p.id LIMIT 64`, group, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	batch := []Publication{}
	for rows.Next() {
		p, err := readPublication(rows)
		if err != nil {
			return nil, err
		}
		batch = append(batch, p)
	}
	return batch, rows.Err()
}

// A session lives for one call sequence on the monitor. Save executes before
// each filesystem mutation. Updating the journal and settling a job together
// closes the crash window between publication and its database result.
type PublicationSession struct {
	Store         *Store
	Task          Task
	RetentionDays int
	Verified      *media.Facts
	Previous      string
	FileRevision  int64
	RejectedBy    string
}

// A policy rejection can be kept only as an adjacent result. Verification
// still enforces all stream, duration, frame and format requirements. The
// recorded reason preserves the failed savings test.
func RetainedPlan(plan media.Plan) media.Plan {
	if plan.OutputMode == media.Overwrite {
		plan.OutputMode = media.Adjacent
		plan.Prefix = ""
		plan.Suffix = ".rejected"
	}
	plan.Filters = nil
	plan.MinSavingsBytes = 0
	plan.MinSavingsPercent = 0
	return plan
}

func (p *PublicationSession) Save(ctx context.Context, j publication.Journal) error {
	s, t := p.Store, p.Task
	if j.RootID != t.RootID || j.Source != t.Path || j.ID == "" || t.Kind != Transcode {
		return ErrConflict
	}
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		if p.Previous == "" {
			if err := p.begin(ctx, tx, j, string(data)); err != nil {
				return err
			}
		} else {
			// Compare against the durable phase, including when a manual operation
			// has raced another request for this retained output.
			if err := changed(tx.Exec(`UPDATE publications SET phase=?,journal=?,journal_hash=?
     WHERE id=? AND lease=? AND file_id=? AND phase=? AND reversed_by=''`,
				j.Phase, string(data), fingerprint(string(data)), j.ID, t.Lease, t.FileID, p.Previous)); err != nil {
				return err
			}
		}
		// The commit gate fences cancellation. A storage hold remains authoritative
		// even after that gate, through each forward intent and the final decision.
		switch j.Phase {
		case publication.MovingOriginal, publication.Promoting, publication.Committed, publication.RemovingBackup:
			var ready bool
			err := tx.QueryRow(`SELECT (`+healthyGroup+`) AND r.epoch=? FROM roots r WHERE r.id=?`, t.Epoch, t.RootID).Scan(&ready)
			if err != nil {
				return err
			}
			if !ready {
				return ErrHeld
			}
		}
		switch j.Phase {
		case publication.Claimed:
			if err := p.claim(ctx, tx, j); err != nil {
				return err
			}
		case publication.Committed:
			if err := p.commit(tx, j); err != nil {
				return err
			}
		case publication.RolledBack:
			if err := p.restore(tx, j); err != nil {
				return err
			}
		case publication.Clean:
			if err := p.clean(tx, j); err != nil {
				return err
			}
		case publication.RemovingBackup:
			if p.Previous == publication.Clean {
				if err := changed(tx.Exec(`UPDATE publications SET settled_at=0 WHERE id=? AND expires_at>0
     AND expires_at<=? AND settled_at>0 AND reversed_by='' AND NOT EXISTS(
       SELECT 1 FROM removals WHERE file_id=publications.file_id AND settled_at=0) AND NOT EXISTS(
       SELECT 1 FROM jobs WHERE file_id=? AND finished_at=0)`, j.ID, s.now(), t.FileID)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil {
		p.Previous = j.Phase
	}
	return err
}

func (p *PublicationSession) begin(ctx context.Context, tx *sql.Tx, j publication.Journal, raw string) error {
	s, t := p.Store, p.Task
	var removing bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM removals WHERE file_id=? AND settled_at=0)", t.FileID).Scan(&removing); err != nil {
		return err
	}
	if removing {
		return ErrPending
	}
	if j.Reverses != "" {
		if j.Phase != publication.Staged {
			return ErrConflict
		}
		if err := p.allowReverse(tx, j.Reverses); err != nil {
			return err
		}
	} else {
		// An already copied worker stage enters the journal with the monitor's
		// measured proof. Only this remote attempt can claim its exact name.
		delivered := j.Phase == publication.Staged && t.WorkerID != "" && t.WorkerID != "local" &&
			t.Lease != "" && j.ID == storage.RenderID(t.Lease) && j.Stage == storage.RenderPath(t.Path, t.Lease) &&
			j.Output.Identity != "" && j.Output.Stable != "" && j.Output.Bytes > 0 && j.Output.Digest != ""
		if (!delivered && j.Phase != publication.Reserved) || j.Original.Identity != t.Identity || j.Original.Bytes != t.Bytes {
			return ErrConflict
		}
		if j.Mode == media.Overwrite {
			var retained bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM publications WHERE file_id=? AND expires_at>0)", t.FileID).Scan(&retained); err != nil {
				return err
			}
			if retained {
				return ErrPending
			}
			if j.Retention == publication.Retain && p.RetentionDays < 1 {
				return ErrConflict
			}
		}
		if err := checkOwner(ctx, tx, t, false); err != nil {
			return err
		}
		var plan media.Plan
		if err := json.Unmarshal([]byte(t.Plan), &plan); err != nil {
			return err
		}
		if p.RejectedBy != "" {
			reason, rejected := media.RejectedBy(media.CheckSavings(plan,
				media.Facts{Bytes: j.Original.Bytes, Digest: j.Original.Digest}, media.Facts{Bytes: j.Output.Bytes, Digest: j.Output.Digest}))
			if plan.DeleteOnReject || !rejected || reason != p.RejectedBy {
				return ErrConflict
			}
			plan = RetainedPlan(plan)
		}
		if j.Mode != plan.OutputMode || j.Extension != plan.Extension || j.Prefix != plan.Prefix ||
			j.Suffix != plan.Suffix || plan.ProfileID != t.ProfileID {
			return ErrConflict
		}
	}
	_, err := tx.Exec(`INSERT INTO publications(id,file_id,job_id,lease,phase,journal,created_at,journal_hash)
   VALUES(?,?,?,?,?,?,?,?)`, j.ID, t.FileID, t.ID, t.Lease, j.Phase, raw, s.now(), fingerprint(raw))
	if err != nil {
		return err
	}
	if j.Mode == media.Adjacent {
		return p.reserve(tx, j)
	}
	return nil
}

var ErrReserved = errors.New("destination_reserved")

func (p *PublicationSession) Reserved(ctx context.Context, j publication.Journal) (bool, error) {
	return destinationTaken(ctx, p.Store.reader, j)
}

func destinationTaken(ctx context.Context, q queryer, j publication.Journal) (bool, error) {
	var conflict bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM files WHERE root_id=? AND path=?)
 OR EXISTS(SELECT 1 FROM artifacts WHERE root_id=? AND path=? AND released_at=0 AND id!=?)`,
		j.RootID, j.Destination, j.RootID, j.Destination, j.ID).Scan(&conflict)
	return conflict, err
}

func (p *PublicationSession) reserve(tx *sql.Tx, j publication.Journal) error {
	// No generated output may ever become a catalog source, including if a
	// competing file appeared and a new destination was selected at claim.
	conflict, err := destinationTaken(context.Background(), tx, j)
	if err != nil {
		return err
	}
	if conflict {
		return ErrReserved
	}
	return changed(tx.Exec(`INSERT INTO artifacts(id,root_id,file_id,path,role) VALUES(?,?,?,?,'adjacent')
 ON CONFLICT(id) DO UPDATE SET path=excluded.path WHERE artifacts.file_id=excluded.file_id AND artifacts.released_at=0`,
		j.ID, j.RootID, p.Task.FileID, j.Destination))
}

func (p *PublicationSession) claim(ctx context.Context, tx *sql.Tx, j publication.Journal) error {
	if p.Previous != publication.Staged {
		return ErrConflict
	}
	if j.Reverses == "" {
		if err := checkOwner(ctx, tx, p.Task, false); err != nil {
			return err
		}
		if p.Verified == nil || p.Verified.Digest != j.Output.Digest || p.Verified.Bytes != j.Output.Bytes {
			return ErrConflict
		}
		var plan media.Plan
		if json.Unmarshal([]byte(p.Task.Plan), &plan) != nil {
			return ErrConflict
		}
		if plan.Verification != nil {
			var raw []byte
			if err := tx.QueryRowContext(ctx, "SELECT verification FROM attempts WHERE lease=? AND job_id=? AND finished_at=0", p.Task.Lease, p.Task.ID).Scan(&raw); err != nil {
				return err
			}
			var report media.QualityReport
			if json.Unmarshal(raw, &report) != nil || report.Check(plan.Verification) != nil {
				return ErrConflict
			}
		}
		if j.Mode == media.Adjacent {
			if err := p.reserve(tx, j); err != nil {
				return err
			}
		}
	} else if err := p.allowReverse(tx, j.Reverses); err != nil {
		return err
	}
	return changed(tx.Exec("UPDATE publications SET claimed=1 WHERE id=? AND NOT claimed", j.ID))
}

func (p *PublicationSession) commit(tx *sql.Tx, j publication.Journal) error {
	s, t := p.Store, p.Task
	if p.Previous != publication.Published {
		return ErrConflict
	}
	now := s.now()
	var expiry int64
	if j.Retention == publication.Retain && p.RetentionDays > 0 && j.Reverses == "" {
		expiry = now + int64(p.RetentionDays)*(24*time.Hour).Milliseconds()
	}
	if j.Reverses != "" {
		// The displaced encode receives the unused portion of the original
		// retention period. Never leave an unaccounted permanent backup.
		if err := tx.QueryRow("SELECT expires_at FROM publications WHERE id=?", j.Reverses).Scan(&expiry); err != nil {
			return err
		}
	}
	if err := changed(tx.Exec(`UPDATE publications SET committed_at=?,expires_at=?
   WHERE id=? AND claimed AND committed_at=0`, now, expiry, j.ID)); err != nil {
		return err
	}
	if j.Reverses != "" {
		return p.finishReverse(tx, j)
	}
	outcome, status := "succeeded", "transcoded"
	if p.RejectedBy != "" {
		if j.Mode != media.Adjacent {
			return ErrConflict
		}
		outcome, status = "rejected", "rejected"
	} else if j.Mode == media.Overwrite {
		status = "replaced"
	}
	if err := s.settle(tx, t, outcome, p.RejectedBy, 0); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE jobs SET progress=100,eta_seconds=0 WHERE id=?", t.ID); err != nil {
		return err
	}
	if err := s.recordResult(tx, t, j.ID, status, p.RejectedBy, j.Destination, j.Output.Bytes); err != nil {
		return err
	}
	if j.Mode == media.Overwrite {
		if err := replaceFacts(tx, t.FileID, j.Output.Identity, j.Output.Bytes, p.Verified); err != nil {
			return err
		}
	} else {
		if err := changed(tx.Exec("UPDATE artifacts SET identity=? WHERE id=? AND released_at=0", j.Output.Identity, j.ID)); err != nil {
			return err
		}
	}
	return s.event(tx, "info", status, j.RootID, t.FileID)
}

func (p *PublicationSession) restore(tx *sql.Tx, j publication.Journal) error {
	s, t := p.Store, p.Task
	if err := changed(tx.Exec("UPDATE publications SET settled_at=?,needs_review=0 WHERE id=? AND committed_at=0 AND settled_at=0", s.now(), j.ID)); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE artifacts SET released_at=? WHERE id=?", s.now(), j.ID); err != nil {
		return err
	}
	// A rename changes ctime. Even a successful rollback needs the newly
	// observed identity or the next probe will incorrectly flag a lost source.
	if j.Mode == media.Overwrite {
		if err := changed(tx.Exec("UPDATE files SET identity=? WHERE id=? AND root_id=? AND path=?", j.Original.Identity, t.FileID, t.RootID, t.Path)); err != nil {
			return err
		}
		if j.Reverses != "" {
			if err := p.refreshRetained(tx, j); err != nil {
				return err
			}
		}
	}
	return s.event(tx, "warn", "publication_rolled_back", j.RootID, t.FileID)
}

func (p *PublicationSession) clean(tx *sql.Tx, j publication.Journal) error {
	if p.Previous != publication.Committed && p.Previous != publication.RemovingBackup {
		return ErrConflict
	}
	return changed(tx.Exec(`UPDATE publications SET settled_at=?,needs_review=0,expires_at=CASE WHEN ? THEN 0 ELSE expires_at END
  WHERE id=? AND committed_at>0 AND settled_at=0`, p.Store.now(), p.Previous == publication.RemovingBackup, j.ID))
}
