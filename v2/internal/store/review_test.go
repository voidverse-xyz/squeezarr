package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReviewRefusesBlankCatalogUntilManifestMatches(t *testing.T) {
	ctx := t.Context()
	_, snapshot := legacyFixture(t, 2)
	dir := filepath.Join(t.TempDir(), "review")
	data, err := json.Marshal(snapshot.Report.Manifest)
	require(t, err)
	require(t, prepareImportDirectory(dir, data))
	db, err := Open(ctx, dir)
	require(t, err)
	if err := db.Start(ctx, snapshot.Roots, []byte("{}")); !errors.Is(err, ErrImportTarget) {
		t.Fatal("booted before first import transaction", err)
	}
	var count int
	require(t, db.db.QueryRow("SELECT count(*) FROM settings").Scan(&count))
	if count != 0 {
		t.Fatal("monitor wrote defaults before the import was complete")
	}
	require(t, db.Close())
	require(t, ImportLegacy(ctx, dir, snapshot, snapshot.Report.Digest))
	db, err = Open(ctx, dir)
	require(t, err)
	defer db.Close()
	marker := filepath.Join(dir, importMarker)
	require(t, os.WriteFile(marker, []byte("{}"), 0600))
	if err := db.Start(ctx, snapshot.Roots, []byte("{}")); !errors.Is(err, ErrImportTarget) {
		t.Fatal("accepted a different manifest", err)
	}
	require(t, os.WriteFile(marker, data, 0600))
	require(t, db.Start(ctx, snapshot.Roots, []byte("{}")))
	if !db.ReviewOnly() {
		t.Fatal("import was activated")
	}
}

func TestIncompleteRestoreDoesNotCreateSchema(t *testing.T) {
	dir := t.TempDir()
	require(t, os.WriteFile(filepath.Join(dir, restoreMarker), []byte("{}"), 0600))
	if db, err := Open(t.Context(), dir); err == nil {
		db.Close()
		t.Fatal("a restore marker without its database must fail closed")
	}
}
