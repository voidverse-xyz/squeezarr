package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOfflineSnapshotAndRestore(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db := openTest(t, dir)
	seed(t, db, 37)
	snapshot := filepath.Join(t.TempDir(), "offline")
	if _, err := Backup(ctx, dir, snapshot); !errors.Is(err, ErrBusy) {
		t.Fatal("backup bypassed running monitor", err)
	}
	require(t, db.Close())
	manifest, err := Backup(ctx, dir, snapshot)
	require(t, err)
	if manifest.Bytes < 1024 || len(manifest.Digest) != 64 {
		t.Fatal(manifest)
	}
	if _, err := Backup(ctx, dir, snapshot); !errors.Is(err, os.ErrExist) {
		t.Fatal("overwrote snapshot", err)
	}
	if _, err := Restore(ctx, snapshot, dir); !errors.Is(err, os.ErrExist) {
		t.Fatal("overwrote original database", err)
	}
	target := filepath.Join(t.TempDir(), "restored")
	restored, err := Restore(ctx, snapshot, target)
	require(t, err)
	if manifest != restored || !ReviewRequired(target) {
		t.Fatal("restore gate missing")
	}
	copy := openTest(t, target)
	defer copy.Close()
	stats, err := copy.Totals(ctx)
	require(t, err)
	if stats.Counts["total"] != 37 || stats.Active != 37 {
		t.Fatal(stats)
	}
	if paused, err := copy.Paused(ctx); err != nil || !paused {
		t.Fatal("restored processing unexpectedly")
	}
	if err := copy.SetPaused(ctx, false); !errors.Is(err, ErrConflict) {
		t.Fatal("resume bypassed review gate")
	}
	require(t, os.WriteFile(filepath.Join(snapshot, snapshotName), []byte("damaged"), 0600))
	if _, err := Restore(ctx, snapshot, filepath.Join(t.TempDir(), "corrupt")); err == nil {
		t.Fatal("damaged backup accepted")
	}
	original := openTest(t, dir)
	defer original.Close()
	if paused, err := original.Paused(ctx); err != nil || paused {
		t.Fatal("source pause was altered")
	}
}

func TestSchemaUpgradeFirstSavesOldVersion(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	installSchema(t, dir, 8)
	upgraded := openTest(t, dir)
	defer upgraded.Close()
	entries, err := migrations.ReadDir("migrations")
	require(t, err)
	version, err := schemaVersion(ctx, upgraded.db)
	require(t, err)
	if version != len(entries) {
		t.Fatalf("missing upgrade: %d", version)
	}
	copies, err := filepath.Glob(filepath.Join(dir, "before-009-*"))
	require(t, err)
	if len(copies) != 1 {
		t.Fatal("missing migration backup")
	}
	old, err := openExisting(ctx, filepath.Join(copies[0], snapshotName))
	require(t, err)
	defer old.Close()
	var n int
	require(t, old.QueryRow("SELECT count(*) FROM migrations").Scan(&n))
	if n != 8 {
		t.Fatal("snapshot is not the old schema", n)
	}
	restored := filepath.Join(t.TempDir(), "v8")
	m, err := Restore(ctx, copies[0], restored)
	require(t, err)
	if m.Schema != 8 {
		t.Fatal("manifest version changed", m.Schema)
	}
	review := openTest(t, restored)
	defer review.Close()
	if !review.ReviewOnly() {
		t.Fatal("upgrade lost restore hold")
	}
	current, err := schemaVersion(ctx, review.db)
	require(t, err)
	if current != version {
		t.Fatalf("restored schema %d, expected %d", current, version)
	}
}

// Install an actual historical prefix. Rolling back individual DDL changes
// would miss triggers, data migrations and later additions to the schema.
func installSchema(t *testing.T, dir string, version int) {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(dir, dbName))
	require(t, err)
	defer db.Close()
	entries, err := migrations.ReadDir("migrations")
	require(t, err)
	if version < 1 || version > len(entries) {
		t.Fatal("invalid fixture version", version)
	}
	tx, err := db.Begin()
	require(t, err)
	defer tx.Rollback()
	_, err = tx.Exec(`CREATE TABLE migrations(name TEXT PRIMARY KEY,digest TEXT NOT NULL,applied_at INTEGER NOT NULL) STRICT`)
	require(t, err)
	for _, entry := range entries[:version] {
		raw, err := migrations.ReadFile("migrations/" + entry.Name())
		require(t, err)
		_, err = tx.Exec(string(raw))
		require(t, err)
		_, err = tx.Exec("INSERT INTO migrations VALUES (?,?,1)", entry.Name(), fingerprint(string(raw)))
		require(t, err)
	}
	require(t, tx.Commit())
}

func TestMaintenanceSchemaAndIntegrityChecks(t *testing.T) {
	ctx := t.Context()
	for name, sqlText := range map[string]string{
		"newer schema":       "INSERT INTO migrations VALUES ('unknown','future',1)",
		"gap":                "DELETE FROM migrations WHERE name='003_execution.sql'",
		"different checksum": "UPDATE migrations SET digest='other' WHERE name='003_execution.sql'",
		"foreign key":        "INSERT INTO files(id,root_id,path,identity,bytes,status,added_at) VALUES('file','missing','item.mkv','synthetic',1,'pending',1)",
		"empty history":      "DELETE FROM migrations",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			entries, err := migrations.ReadDir("migrations")
			require(t, err)
			installSchema(t, dir, len(entries))
			path := filepath.Join(dir, dbName)
			db, err := sql.Open("sqlite3", path)
			require(t, err)
			_, err = db.Exec(sqlText)
			require(t, err)
			var version int
			require(t, db.QueryRow("SELECT count(*) FROM migrations").Scan(&version))
			require(t, db.Close())
			out := filepath.Join(t.TempDir(), "backup")
			if _, err := Backup(ctx, dir, out); err == nil {
				t.Fatal("unsafe snapshot accepted")
			}
			assertAbsent(t, out)

			// Also reject an externally supplied copy even with an otherwise
			// matching digest and reported schema count.
			require(t, os.Rename(path, filepath.Join(dir, snapshotName)))
			digest, n, err := fileDigest(filepath.Join(dir, snapshotName))
			require(t, err)
			require(t, writeManifest(dir, "manifest.json", Manifest{Digest: digest, Bytes: n, Schema: version, CreatedAt: 1}))
			if _, err := Restore(ctx, dir, out); err == nil {
				t.Fatal("unsafe restore accepted")
			}
			assertAbsent(t, out)
		})
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected target after failed operation", err)
	}
}

func TestBackupReadsCleanReadOnlyCatalog(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	db := openTest(t, source)
	seed(t, db, 2)
	require(t, db.Close())
	restrict := func(path string) {
		entries, err := os.ReadDir(path)
		require(t, err)
		t.Cleanup(func() { require(t, os.Chmod(path, 0700)) })
		for _, e := range entries {
			require(t, os.Chmod(filepath.Join(path, e.Name()), 0400))
		}
		require(t, os.Chmod(path, 0500))
	}
	restrict(source)
	backup := filepath.Join(t.TempDir(), "offline")
	m, err := Backup(ctx, source, backup)
	require(t, err)
	require(t, standalone(filepath.Join(source, dbName)))
	restrict(backup)
	out := filepath.Join(t.TempDir(), "review")
	_, err = Restore(ctx, backup, out)
	require(t, err)
	digest, n, err := fileDigest(filepath.Join(out, dbName))
	require(t, err)
	if digest != m.Digest || n != m.Bytes {
		t.Fatal("restored bytes differ from approved snapshot")
	}
	review := openTest(t, out)
	defer review.Close()
	totals, err := review.Totals(ctx)
	require(t, err)
	if totals.Counts["total"] != 2 {
		t.Fatal("clean WAL data omitted")
	}
}

func TestBackupIncludesOutstandingWAL(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	installSchema(t, dir, 8)
	path := filepath.Join(dir, dbName)
	// Keep a synthetic SQLite handle open with one committed transaction
	// still in the WAL. It performs no writes while Backup owns the lock.
	db, err := sql.Open("sqlite3", path+"?_journal_mode=WAL")
	require(t, err)
	defer db.Close()
	_, err = db.Exec(`PRAGMA wal_autocheckpoint=0; INSERT INTO events(level,code,created_at) VALUES('info','wal_only',1)`)
	require(t, err)
	wal, err := os.Stat(path + "-wal")
	require(t, err)
	if wal.Size() == 0 {
		t.Fatal("empty WAL fixture")
	}
	dest := filepath.Join(t.TempDir(), "backup")
	_, err = Backup(ctx, dir, dest)
	require(t, err)
	copy, err := openExisting(ctx, filepath.Join(dest, snapshotName))
	require(t, err)
	defer copy.Close()
	var n int
	require(t, copy.QueryRow("SELECT count(*) FROM events WHERE code='wal_only'").Scan(&n))
	if n != 1 {
		t.Fatal("committed WAL row omitted")
	}
}

func TestRestoreRejectsUnsafeInputs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	installSchema(t, dir, 8)
	for _, issue := range []string{"manifest symlink", "manifest oversized", "manifest duplicate", "database symlink", "database changed", "-wal", "-shm", "-journal"} {
		t.Run(issue, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "snapshot")
			_, err := Backup(ctx, dir, source)
			require(t, err)
			path := filepath.Join(source, snapshotName)
			manifest := filepath.Join(source, "manifest.json")
			switch issue {
			case "manifest symlink", "database symlink":
				if issue == "manifest symlink" {
					path = manifest
				}
				require(t, os.Rename(path, path+".other"))
				require(t, os.Symlink(path+".other", path))
			case "manifest oversized":
				require(t, os.WriteFile(manifest, []byte(strings.Repeat(" ", 4097)), 0600))
			case "manifest duplicate":
				raw, err := os.ReadFile(manifest)
				require(t, err)
				require(t, os.WriteFile(manifest, append([]byte(`{"schema":8,`), raw[1:]...), 0600))
			case "database changed":
				raw, err := os.ReadFile(path)
				require(t, err)
				raw[len(raw)-1] ^= 1
				require(t, os.WriteFile(path, raw, 0600))
			default:
				require(t, os.WriteFile(path+issue, []byte("unexpected"), 0600))
			}
			out := filepath.Join(t.TempDir(), "restore")
			if _, err := Restore(ctx, source, out); err == nil {
				t.Fatal("unexpected restore")
			}
			assertAbsent(t, out)
		})
	}
}

func TestInterruptedRestoreNeverPublishes(t *testing.T) {
	ctx := t.Context()
	m := Manifest{Schema: 8, Bytes: 8192, Digest: strings.Repeat("a", 64), CreatedAt: 1}
	// A prior, interrupted version of the restore command could leave only
	// its hold marker at the final destination.
	partial := t.TempDir()
	require(t, writeManifest(partial, restoreMarker, m))
	if db, err := Open(ctx, partial); err == nil {
		db.Close()
		t.Fatal("booted interrupted marker-only restore")
	}
	for _, issue := range []string{"cancelled", "copy failed", "destination race"} {
		t.Run(issue, func(t *testing.T) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			out := filepath.Join(t.TempDir(), "new")
			err := publishDirectory(ctx, out, func(staging string) error {
				require(t, writeManifest(staging, restoreMarker, m))
				assertAbsent(t, out)
				switch issue {
				case "cancelled":
					cancel()
				case "copy failed":
					return errors.New("synthetic failure")
				case "destination race":
					require(t, os.Mkdir(out, 0700))
				}
				return nil
			})
			if err == nil {
				t.Fatal("unexpected publish")
			}
			if issue == "destination race" {
				if !errors.Is(err, os.ErrExist) {
					t.Fatal(err)
				}
				entries, err := os.ReadDir(out)
				require(t, err)
				if len(entries) != 0 {
					t.Fatal("concurrent destination replaced")
				}
			} else {
				assertAbsent(t, out)
			}
		})
	}
}

func TestMaintenanceDoesNotPublishReboundStagingDirectory(t *testing.T) {
	parent := t.TempDir()
	out := filepath.Join(parent, "target")
	var other string
	err := publishDirectory(t.Context(), out, func(staging string) error {
		other = staging
		require(t, os.Rename(staging, filepath.Join(parent, "moved")))
		require(t, os.Mkdir(staging, 0700))
		return os.WriteFile(filepath.Join(staging, dbName), []byte("unrelated"), 0600)
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("rebound directory accepted: %v", err)
	}
	assertAbsent(t, out)
	data, err := os.ReadFile(filepath.Join(other, dbName))
	require(t, err)
	if string(data) != "unrelated" {
		t.Fatal("replacement directory changed")
	}
}
