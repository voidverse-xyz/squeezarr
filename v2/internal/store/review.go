package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"

	"squeezarr/v2/internal/config"
)

// A v1 output has no v2 publication proof. Keep its file's maintenance
// actions blocked even after activation. A pathless rejection is history
// only and does not constrain independently verified v2 outputs.
const legacyProtected = `(EXISTS(SELECT 1 FROM legacy_review)
 OR f.reason='legacy_unverified' OR f.identity='legacy-unverified:'||f.id
 OR EXISTS(SELECT 1 FROM legacy_results WHERE file_id=f.id AND path!='')
 OR EXISTS(SELECT 1 FROM artifacts WHERE file_id=f.id AND role GLOB 'legacy_*'))`

// The offline importer creates its marker before its first transaction.
// Store.Open must still allow the importer to resume at that boundary.
// A monitor, however, must never boot that directory as an empty catalog.
func (s *Store) checkImport(ctx context.Context, roots []config.Root) error {
	var digest, phase string
	var activated bool
	err := s.db.QueryRowContext(ctx,
		"SELECT digest,phase,activated_at!=0 FROM legacy_import WHERE singleton=1").Scan(&digest, &phase, &activated)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return err
	}
	marker := filepath.Join(s.lock.Name(), importMarker)
	_, err = os.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		// A restored snapshot includes the database and a restore marker only.
		if missing || (s.review && phase == "complete") {
			return nil
		}
		return ErrImportTarget
	}
	if err != nil {
		return err
	}
	if missing || phase != "complete" {
		return ErrImportTarget
	}
	actual, _, err := fileDigest(marker)
	if err != nil || digest != actual {
		return ErrImportTarget
	}
	if !activated {
		s.review = true
	}
	// Never attach another root to an imported catalog by accident. It
	// could expose a legacy output under a different ID as a new source.
	return verifyRootBindings(ctx, s.db, roots)
}

func verifyRootBindings(ctx context.Context, q queryer, roots []config.Root) error {
	var count int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM roots").Scan(&count); err != nil {
		return err
	}
	if count == 0 || count != len(roots) {
		return ErrReconciliation
	}
	seen := map[string]bool{}
	for _, root := range roots {
		var matches bool
		err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM roots WHERE id=? AND storage_group=? AND binding=?)",
			root.ID, root.Group, fingerprint(root.VirtualPath+"\x00"+root.Marker)).Scan(&matches)
		if err != nil {
			return err
		}
		if !matches || seen[root.ID] {
			return ErrReconciliation
		}
		seen[root.ID] = true
	}
	return nil
}
