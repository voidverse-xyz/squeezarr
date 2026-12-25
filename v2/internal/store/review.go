package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
)

// The offline importer creates its marker before its first transaction.
// Store.Open must still allow the importer to resume at that boundary.
// A monitor, however, must never boot that directory as an empty catalog.
func (s *Store) checkImport(ctx context.Context) error {
	var digest, phase string
	err := s.db.QueryRowContext(ctx,
		"SELECT digest,phase FROM legacy_import WHERE singleton=1").Scan(&digest, &phase)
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
	s.review = true
	return nil
}
