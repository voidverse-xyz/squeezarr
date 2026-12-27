package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"squeezarr/v2/internal/config"
)

// Each startup invalidates preflight evidence and outstanding assignments.
// A persistent hold survives restart and always needs new evidence.
func (s *Store) Start(ctx context.Context, roots []config.Root, defaults []byte) error {
	if err := s.checkImport(ctx, roots); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM removal_previews"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO settings(singleton,config) VALUES (1,?) ON CONFLICT DO NOTHING", string(defaults)); err != nil {
			return err
		}
		if s.review {
			if _, err := tx.Exec("UPDATE settings SET paused=1,admission=admission+1"); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE roots SET active=0, epoch=epoch+1, checked=0,
   successful_check=0, available=0, checked_at=0`); err != nil {
			return err
		}
		for _, root := range roots {
			// A new physical mount may serve the same verified library. Rebinding a logical
			// ID to a different enrollment must be an explicit catalog migration.
			binding := fingerprint(root.VirtualPath + "\x00" + root.Marker)
			err := changed(tx.ExecContext(ctx, `INSERT INTO roots(id,storage_group,binding) VALUES (?,?,?)
     ON CONFLICT(id) DO UPDATE SET active=1, storage_group=excluded.storage_group
     WHERE roots.binding=excluded.binding`, root.ID, root.Group, binding))
			if err != nil {
				return fmt.Errorf("root %s enrollment changed: %w", root.ID, err)
			}
		}
		if s.review {
			return s.event(tx, "info", "review_only", "", "")
		}
		if _, err := tx.ExecContext(ctx, "UPDATE roots SET reconciling=storage_group IN ("+openGroups+")"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attempts SET finished_at=?,outcome='interrupted',reason='monitor_restart'
   WHERE finished_at=0`, s.now()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status='cancelled',reason='monitor_restart',lease=NULL,finished_at=?
    WHERE test_state='active' AND status='running'`, s.now()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE files SET status=CASE WHEN EXISTS(
      SELECT 1 FROM jobs WHERE file_id=files.id AND finished_at=0) THEN 'queued' ELSE 'stopped' END,
      reason='monitor_restart',revision=revision+1 WHERE status='processing' AND id IN
      (SELECT file_id FROM jobs WHERE test_state='active')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE jobs SET test_state='finished' WHERE test_state='active'"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE files SET status='stopped',reason='monitor_restart',revision=revision+1
   WHERE id IN(SELECT file_id FROM jobs WHERE manual_result!='' AND status='running')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status='cancelled',reason='monitor_restart',lease=NULL,finished_at=?
   WHERE manual_result!='' AND status='running'`, s.now()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status='waiting',reason='monitor_restart',lease=NULL,progress=NULL
   WHERE status='running'`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE files SET status='queued',revision=revision+1 WHERE status='processing'"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE files SET status='stopped',reason='profile_changed',revision=revision+1
    WHERE id IN (SELECT file_id FROM jobs WHERE kind='transcode' AND finished_at=0
      AND profile_revision!=(SELECT revision FROM settings))`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status='superseded',reason='profile_changed',finished_at=?
    WHERE kind='transcode' AND finished_at=0 AND profile_revision!=(SELECT revision FROM settings)`, s.now()); err != nil {
			return err
		}
		return s.event(tx, "info", "monitor_started", "", "")
	})
}

type Root struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	Status    string `json:"status"`
	Reason    string `json:"reason"`
	CheckedAt int64  `json:"checkedAt"`
	Available int64  `json:"availableBytes,string"`
	Files     int64  `json:"files"`
}

func (s *Store) Roots(ctx context.Context, roots []config.Root) ([]Root, error) {
	out := make([]Root, 0, len(roots))
	for _, r := range roots {
		v := Root{ID: r.ID, Name: r.Name, Path: r.VirtualPath}
		var checked, trial, reconciling bool
		var pass int64
		var peerHeld bool
		err := s.reader.QueryRowContext(ctx, `SELECT checked,checked_at,held_reason,successful_check,available,trial,reconciling,
   (SELECT count(*) FROM files WHERE root_id=r.id AND removed_at=0),
   EXISTS(SELECT 1 FROM roots p WHERE p.active AND p.storage_group=r.storage_group AND p.id!=r.id AND (NOT p.checked OR p.held_reason!=''))
   FROM roots r WHERE active=1 AND id=?`, r.ID).Scan(&checked, &v.CheckedAt, &v.Reason, &pass, &v.Available, &trial, &reconciling, &v.Files, &peerHeld)
		if err != nil {
			return nil, err
		}
		switch {
		case v.Reason != "" && pass != 0:
			v.Status = "recovering"
		case v.Reason != "":
			v.Status = "held"
		case !checked:
			v.Status = "unchecked"
			v.Reason = "storage_unchecked"
		case peerHeld:
			v.Status = "held"
			v.Reason = "storage_group_held"
		case reconciling:
			v.Status = "recovering"
			v.Reason = "publication_recovery"
		case trial:
			v.Status = "recovering"
			v.Reason = "storage_recovering"
		default:
			v.Status = "healthy"
		}
		out = append(out, v)
	}
	return out, nil
}

type Check struct {
	RootID   string
	Epoch    int64
	Sequence int64
	Write    *WriteCheck
}

// A marker proves that the share is present. After a failed publication it
// cannot prove that the affected destination is writable or has room.
type WriteCheck struct {
	Path      string
	Reason    string
	Bytes     int64
	Overwrite bool
	Paused    bool
}

func (s *Store) BeginCheck(ctx context.Context, id string) (Check, error) {
	c := Check{RootID: id}
	var held bool
	err := s.db.QueryRowContext(ctx, `UPDATE roots SET check_seq=check_seq+1 WHERE id=? AND active=1
  RETURNING epoch,check_seq,held_reason!=''`, id).Scan(&c.Epoch, &c.Sequence, &held)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrMissing
	}
	if err != nil || !held {
		return c, err
	}
	var blocked WriteCheck
	err = s.reader.QueryRowContext(ctx, `SELECT f.path,j.reason,f.bytes,json_extract(j.plan,'$.outputMode')='overwrite',s.paused
    FROM jobs j JOIN files f ON f.id=j.file_id CROSS JOIN settings s
    WHERE j.root_id=? AND j.kind='transcode' AND j.status='waiting' AND j.finished_at=0
    AND j.reason IN ('publication_unsupported','read_only_storage','insufficient_space')
    AND f.removed_at=0 AND f.generation=j.generation
    ORDER BY f.bytes DESC,j.id LIMIT 1`, id).Scan(&blocked.Path, &blocked.Reason, &blocked.Bytes, &blocked.Overwrite, &blocked.Paused)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err == nil {
		c.Write = &blocked
	}
	return c, err
}

const recoverySpacing = 10 * time.Second

// FinishCheck is fenced by both the storage epoch and the request sequence.
// A delayed response from an earlier check cannot serve as the second pass.
func (s *Store) FinishCheck(ctx context.Context, c Check, available int64, reason string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var held string
		var first int64
		var checked bool
		err := tx.QueryRowContext(ctx, `SELECT held_reason,successful_check,checked FROM roots
    WHERE active AND id=? AND epoch=? AND check_seq=?`, c.RootID, c.Epoch, c.Sequence).Scan(&held, &first, &checked)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		}
		if err != nil {
			return err
		}
		var unresolved bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM publications p JOIN files f ON p.file_id=f.id
		  WHERE p.needs_review AND p.settled_at=0 AND f.root_id=?) OR EXISTS(SELECT 1 FROM removals WHERE needs_review AND settled_at=0 AND root_id=?)`, c.RootID, c.RootID).Scan(&unresolved); err != nil {
			return err
		}
		if unresolved {
			reason = "publication_recovery"
		}
		if reason != "" {
			return s.hold(tx, c.RootID, reason)
		}
		now := s.now()
		if held != "" && (first == 0 || now-first < recoverySpacing.Milliseconds()) {
			if first == 0 {
				first = now
			}
			_, err = tx.Exec(`UPDATE roots SET checked_at=?,successful_check=?,check_seq=check_seq+1 WHERE id=?`, now, first, c.RootID)
			return err
		}
		if _, err = tx.Exec(`UPDATE roots SET checked=1, checked_at=?,successful_check=0,available=?,
   trial=CASE WHEN held_reason!='' THEN 1 ELSE trial END,held_reason='',check_seq=check_seq+1 WHERE id=?`, now, available, c.RootID); err != nil {
			return err
		}
		if !checked {
			return s.event(tx, "info", "storage_checked", c.RootID, "")
		}
		return nil
	})
}

// RequireRecovery persists a group-wide hold even if the encode was already
// committed and the remaining work is only cleanup. Marker checks alone
// cannot resolve an ambiguous rename or authorize deleting a backup.
func (s *Store) RequireRecovery(ctx context.Context, p Publication) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := changed(tx.Exec("UPDATE publications SET needs_review=1 WHERE id=? AND file_id=? AND settled_at=0",
			p.Journal.ID, p.Task.FileID)); err != nil {
			return err
		}
		if err := s.hold(tx, p.Task.RootID, "publication_recovery"); err != nil {
			return err
		}
		return s.event(tx, "error", "recovery_required", p.Task.RootID, p.Task.FileID)
	})
}

// A failure invalidates every unsent lease in the storage group. Keep queued
// work intact. The dispatcher checks this gate in the same transaction as claim.
func (s *Store) hold(tx *sql.Tx, id, reason string) error {
	var prior string
	if err := tx.QueryRow("SELECT held_reason FROM roots WHERE id=?", id).Scan(&prior); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE roots SET checked=0,checked_at=?,available=0,held_reason=?,successful_check=0,
   epoch=epoch+1,trial=0 WHERE active AND storage_group=(SELECT storage_group FROM roots WHERE id=?)`, s.now(), reason, id)
	if err != nil {
		return err
	}
	if prior != reason {
		return s.event(tx, "error", reason, id, "")
	}
	return nil
}

func (s *Store) Paused(ctx context.Context) (bool, error) {
	var paused bool
	err := s.db.QueryRowContext(ctx, "SELECT paused FROM settings").Scan(&paused)
	return paused, err
}

func (s *Store) SetPaused(ctx context.Context, paused bool) error {
	if !paused && s.review {
		return ErrConflict
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if !paused {
			var unsettled, legacy bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM removals WHERE settled_at=0) OR
      EXISTS(SELECT 1 FROM jobs WHERE test_state='active') OR
      EXISTS(SELECT 1 FROM jobs WHERE manual_result!='' AND status='running'),EXISTS(SELECT 1 FROM legacy_review)`).Scan(&unsettled, &legacy); err != nil {
				return err
			}
			if unsettled {
				return ErrPending
			}
			if legacy {
				return ErrConflict
			}
		}
		result, err := tx.ExecContext(ctx, "UPDATE settings SET paused=?,admission=admission+1 WHERE paused!=?", paused, paused)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return nil
		}
		code := "processing_resumed"
		if paused {
			code = "processing_paused"
		}
		return s.event(tx, "info", code, "", "")
	})
}
