package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"squeezarr/v2/internal/legacy"
)

var (
	ErrActivated     = errors.New("legacy catalog already activated")
	ErrUnsafeHistory = errors.New("unresolved legacy media ownership")
)

// ActivateLegacy reopens a stopped review installation, never the live
// monitor. The export and its reviewed mappings remain the source of truth.
// No media path is opened. The first monitor still starts paused.
func ActivateLegacy(ctx context.Context, dir string, snapshot *legacy.Snapshot, expected string) error {
	if err := snapshot.Validate(expected); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := checkedDirectory(dir)
	if err != nil || dir == "/" || !snapshot.SeparateTarget(dir) || ReviewRequired(dir) {
		return ErrImportTarget
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0700 || !regularFile(filepath.Join(dir, dbName)) {
		return ErrImportTarget
	}
	if _, err := hasSidecars(filepath.Join(dir, dbName)); err != nil {
		return ErrImportTarget
	}
	// Refuse missing or unrelated targets before Open can initialize or
	// migrate anything. checkImport verifies the sidecar again under lock.
	digest, _, err := hashFile(ctx, filepath.Join(dir, importMarker))
	if err != nil || digest != expected {
		return ErrImportTarget
	}
	if err := snapshot.Replay(ctx, func(legacy.Document) error { return nil }); err != nil {
		return err
	}
	s, err := Open(ctx, dir)
	if err != nil {
		return err
	}
	err = s.activate(ctx, snapshot, expected)
	return errors.Join(err, s.Close())
}

func (s *Store) activate(ctx context.Context, snapshot *legacy.Snapshot, expected string) error {
	if s.review {
		return ErrImportTarget
	}
	if err := s.checkImport(ctx, snapshot.Roots); err != nil {
		return err
	}
	if !s.review {
		return ErrActivated
	}
	encoded, err := importSettings(snapshot)
	if err != nil {
		return err
	}
	manifest, err := json.Marshal(snapshot.Report.Manifest)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var ready bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(
  SELECT 1 FROM legacy_import WHERE singleton=1 AND digest=? AND manifest=? AND original_pause=?
   AND phase='complete' AND completed_at>0 AND checkpoint='' AND activated_at=0)
  AND NOT EXISTS(SELECT 1 FROM roots WHERE held_reason!='legacy_review' OR checked OR trial OR follow_up)`,
			expected, string(manifest), snapshot.Report.OriginalPause).Scan(&ready)
		if err != nil {
			return err
		}
		if !ready {
			return ErrReconciliation
		}
		if err := verifyImportSettings(tx, encoded); err != nil {
			return err
		}
		if err := verifyImport(ctx, tx, snapshot); err != nil {
			return err
		}
		if err := checkLegacyOwnership(ctx, tx, snapshot.Report); err != nil {
			return err
		}

		// No legacy intent carries a verified v2 source generation. Keep
		// the immutable originals in legacy_records and retire all leases
		// and queue intents before releasing the review gate.
		now := s.now()
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status='superseded',finished_at=?
   WHERE status='held' AND finished_at=0`, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE files SET status='stopped',revision=revision+1
   WHERE status IN ('pending','queued')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE roots SET held_reason='',active=0,epoch=epoch+1,
   checked=0,available=0,successful_check=0,checked_at=0`); err != nil {
			return err
		}
		if err := changed(tx.ExecContext(ctx, "UPDATE legacy_import SET activated_at=? WHERE activated_at=0", now)); err != nil {
			return err
		}
		return s.event(tx, "info", "legacy_activated", "", "")
	})
}

func checkLegacyOwnership(ctx context.Context, tx *sql.Tx, report legacy.Report) error {
	for _, code := range []string{"historical_output_missing", "historical_input_changed", "cancelled_file_review"} {
		if report.Warnings[code] != 0 {
			return ErrUnsafeHistory
		}
	}
	// Only transcodes tied to a known file had their output paths added
	// to the exclusion set. Any other path could reappear as a source.
	var orphan bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
  SELECT 1 FROM legacy_records j WHERE j.collection='jobs'
   AND (coalesce(json_extract(j.document,'$.preparedOutputPath'),'')!=''
    OR coalesce(json_extract(j.document,'$.finalOutputPath'),'')!='')
   AND (json_extract(j.document,'$.type')!='TRANSCODE_FILE'
    OR NOT EXISTS(SELECT 1 FROM files f WHERE f.id=json_extract(j.document,'$.payload.fileId'))))`).Scan(&orphan)
	if err != nil {
		return err
	}
	if orphan {
		return ErrUnsafeHistory
	}
	return nil
}
