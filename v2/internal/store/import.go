package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/legacy"
)

var (
	ErrImportTarget   = errors.New("new private import directory or matching partial import required")
	ErrReconciliation = errors.New("legacy import reconciliation failed")
)

const importMarker = "squeezarr-import.json"
const importBatch = 128

// ImportLegacy never attaches to a running Store. The target must be a new
// private configuration directory or a prior import of this exact manifest.
// The ordinary exclusive monitor lock is also taken for the entire import.
func ImportLegacy(ctx context.Context, dir string, snapshot *legacy.Snapshot, expected string) error {
	if err := snapshot.Validate(expected); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if dir == "" {
		return ErrImportTarget
	}
	dir, err := filepath.Abs(dir)
	if err != nil || dir == "/" || !snapshot.SeparateTarget(dir) {
		return ErrImportTarget
	}
	manifest, err := json.Marshal(snapshot.Report.Manifest)
	if err != nil || fingerprint(string(manifest)) != expected {
		return legacy.ErrChanged
	}
	// Reopen the frozen exports before allocating a target. The archive pass
	// repeats this check before the database can leave its partial state.
	if err := snapshot.Replay(ctx, func(legacy.Document) error { return nil }); err != nil {
		return err
	}
	if err := prepareImportDirectory(dir, manifest); err != nil {
		return err
	}
	s, err := Open(ctx, dir)
	if err != nil {
		return err
	}
	err = s.importLegacy(ctx, snapshot, expected, string(manifest))
	return errors.Join(err, s.Close())
}

// Check the sidecar before opening SQLite. Opening an arbitrary installation
// just to inspect it could itself apply schema upgrades. Never do that here.
func prepareImportDirectory(dir string, manifest []byte) error {
	parent := filepath.Dir(dir)
	if actual, err := filepath.EvalSymlinks(parent); err != nil || actual != parent {
		return ErrImportTarget
	}
	if err := os.Mkdir(dir, 0700); err == nil {
		if err := syncDirectory(parent); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return ErrImportTarget
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return ErrImportTarget
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ErrImportTarget
	}
	for _, entry := range entries {
		switch entry.Name() {
		case importMarker, dbName, dbName + "-wal", dbName + "-shm":
		default:
			return ErrImportTarget
		}
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(dir, entry.Name()), &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
			return ErrImportTarget
		}
	}
	name := filepath.Join(dir, importMarker)
	if len(entries) > 0 {
		file, err := os.Open(name)
		if err != nil {
			return ErrImportTarget
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, int64(len(manifest))+1))
		if err != nil || !bytes.Equal(data, manifest) {
			return legacy.ErrChanged
		}
		return nil
	}
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return ErrImportTarget
	}
	if _, err := file.Write(manifest); err != nil {
		file.Close()
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func (s *Store) importLegacy(ctx context.Context, snapshot *legacy.Snapshot, expected, manifest string) error {
	encoded, err := importSettings(snapshot)
	if err != nil {
		return err
	}
	if err := s.beginImport(ctx, snapshot, expected, manifest); err != nil {
		return err
	}
	if err := s.project(ctx, "files", "jobs", len(snapshot.Files),
		func(i int) string { return snapshot.Files[i].ID },
		func(tx *sql.Tx, i int) error { return importFile(tx, snapshot.Files[i]) }); err != nil {
		return err
	}
	if err := s.project(ctx, "jobs", "archive", len(snapshot.Jobs),
		func(i int) string { return snapshot.Jobs[i].ID },
		func(tx *sql.Tx, i int) error { return importJob(tx, snapshot.Jobs[i]) }); err != nil {
		return err
	}

	if err := s.archive(ctx, snapshot); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := verifyImport(ctx, tx, snapshot); err != nil {
			return err
		}
		var phase, checkpoint string
		if err := tx.QueryRow("SELECT phase,checkpoint FROM legacy_import WHERE digest=?", expected).Scan(&phase, &checkpoint); err != nil {
			return err
		}
		if checkpoint != "" || phase != "archive" && phase != "complete" {
			return ErrReconciliation
		}
		if phase == "complete" {
			return verifyImportSettings(tx, encoded)
		}
		if err := changed(tx.Exec("UPDATE legacy_import SET phase='complete',checkpoint='',completed_at=? WHERE phase='archive'", s.now())); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO settings(singleton,paused,config) VALUES (1,1,?)", string(encoded)); err != nil {
			return err
		}
		return s.event(tx, "info", "legacy_import_paused", "", "")
	})
}

func importSettings(snapshot *legacy.Snapshot) ([]byte, error) {
	settings := Settings{Revision: 1, Extensions: snapshot.Settings.Extensions,
		Interval: snapshot.Settings.Interval, Profiles: snapshot.Settings.Profiles}
	if err := settings.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(settings)
}

func verifyImportSettings(tx *sql.Tx, encoded []byte) error {
	var valid bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM settings WHERE singleton=1 AND paused=1 AND revision=1 AND config=?)", string(encoded)).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return ErrReconciliation
	}
	return nil
}

func (s *Store) beginImport(ctx context.Context, snapshot *legacy.Snapshot, expected, manifest string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var previous, stored string
		var paused, activated bool
		err := tx.QueryRow("SELECT digest,manifest,original_pause,activated_at!=0 FROM legacy_import WHERE singleton=1").
			Scan(&previous, &stored, &paused, &activated)
		if err == nil {
			if activated {
				return ErrActivated
			}
			if stored != manifest || previous != expected || paused != snapshot.Report.OriginalPause {
				return legacy.ErrChanged
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, table := range []string{"settings", "roots", "files", "jobs", "attempts", "workers", "artifacts", "events", "commands", "results", "publications", "removals", "removal_previews", "legacy_records", "legacy_results"} {
			var exists bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM " + table + ")").Scan(&exists); err != nil {
				return err
			}
			if exists {
				return ErrImportTarget
			}
		}
		_, err = tx.Exec(`INSERT INTO legacy_import(singleton,digest,manifest,original_pause,phase,started_at)
   VALUES (1,?,?,?,'files',?)`, expected, manifest, snapshot.Report.OriginalPause, s.now())
		if err != nil {
			return err
		}
		for _, root := range snapshot.Roots {
			binding := fingerprint(root.VirtualPath + "\x00" + root.Marker)
			if _, err := tx.Exec(`INSERT INTO roots(id,storage_group,binding,active,held_reason)
    VALUES (?,?,?,0,'legacy_review')`, root.ID, root.Group, binding); err != nil {
				return err
			}
		}
		return nil
	})
}

// Stable-ID projection batches and the corresponding checkpoint commit
// together. No cancellation can advance a checkpoint past a missing record.
func (s *Store) project(ctx context.Context, phase, next string, n int, id func(int) string, insert func(*sql.Tx, int) error) error {
	for {
		var current, last string
		if err := s.db.QueryRowContext(ctx, "SELECT phase,checkpoint FROM legacy_import").Scan(&current, &last); err != nil {
			return err
		}
		if current != phase {
			return nil
		}
		start := sort.Search(n, func(i int) bool { return id(i) > last })
		if last != "" && (start == 0 || id(start-1) != last) {
			return ErrReconciliation
		}
		end := min(n, start+importBatch)
		err := s.write(ctx, func(tx *sql.Tx) error {
			for i := start; i < end; i++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := insert(tx, i); err != nil {
					return err
				}
			}
			updated, checkpoint := next, ""
			if end < n {
				updated, checkpoint = phase, id(end-1)
			}
			return changed(tx.Exec("UPDATE legacy_import SET phase=?,checkpoint=? WHERE phase=? AND checkpoint=?",
				updated, checkpoint, phase, last))
		})
		if err != nil {
			return err
		}
		if end == n {
			return nil
		}
	}
}

func importFile(tx *sql.Tx, f legacy.File) error {
	_, err := tx.Exec(`INSERT INTO files(id,root_id,path,identity,bytes,status,reason,added_at)
  VALUES (?,?,?, ?,?,?,'legacy_unverified',?)`, f.ID, f.RootID, f.Path, "legacy-unverified:"+f.ID, f.Bytes, f.Status, f.AddedAt)
	if err != nil {
		return err
	}
	for i, r := range f.Results {
		_, err = tx.Exec(`INSERT INTO legacy_results(id,file_id,ordinal,retained_id,profile_id,status,reason,
   original_bytes,output_bytes,path,recorded_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			r.ID, f.ID, i, r.RetainedID, r.ProfileID, r.Status, r.Reason, r.OriginalBytes, r.OutputBytes, r.Path, r.RecordedAt)
		if err != nil {
			return err
		}
	}
	for _, item := range f.Artifacts {
		_, err = tx.Exec("INSERT INTO artifacts(id,root_id,file_id,path,role) VALUES (?,?,?,?,?)",
			item.ID, item.RootID, f.ID, item.Path, item.Role)
		if err != nil {
			return err
		}
	}
	return nil
}

func importJob(tx *sql.Tx, j legacy.Job) error {
	// Preserve held transcodes through startup's profile revision check.
	// Historical payloads never become a runnable v2 plan or acquire a lease.
	var revision int
	if j.Kind == "transcode" && j.Status == "held" {
		revision = 1
	}
	_, err := tx.Exec(`INSERT INTO jobs(id,kind,root_id,file_id,generation,profile_id,profile_revision,status,reason,created_at,started_at,finished_at)
   VALUES(?,?,?,nullif(?,''),1,?,?,?,'legacy_review',?,?,?)`,
		j.ID, j.Kind, j.RootID, j.FileID, j.ProfileID, revision, j.Status, j.CreatedAt, j.StartedAt, j.FinishedAt)
	return err
}

func (s *Store) archive(ctx context.Context, snapshot *legacy.Snapshot) error {
	var complete bool
	if err := s.db.QueryRowContext(ctx, "SELECT phase='complete' FROM legacy_import").Scan(&complete); err != nil {
		return err
	}
	batch := make([]legacy.Document, 0, importBatch)
	bytes := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := s.write(ctx, func(tx *sql.Tx) error {
			for _, doc := range batch {
				if _, err := tx.ExecContext(ctx, `INSERT INTO legacy_records(collection,source_id,digest,document)
     VALUES (?,?,?,?) ON CONFLICT(collection,source_id) DO NOTHING`,
					doc.Collection, doc.ID, doc.Digest, string(doc.Raw)); err != nil {
					return err
				}
			}
			return nil
		})
		clear(batch)
		batch = batch[:0]
		bytes = 0
		return err
	}
	err := snapshot.Replay(ctx, func(doc legacy.Document) error {
		if complete {
			return nil
		}
		batch = append(batch, doc)
		bytes += len(doc.Raw)
		if len(batch) >= importBatch || bytes >= 8<<20 {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	return flush()
}

func verifyImport(ctx context.Context, tx *sql.Tx, s *legacy.Snapshot) error {
	var integrity string
	if err := tx.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return ErrReconciliation
	}
	var invalid bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return ErrReconciliation
	}
	totals := s.Report.Totals
	var documents int64
	for _, collection := range s.Report.Manifest.Collections {
		documents += collection.Rows
	}
	expected := []struct {
		query string
		want  int64
	}{
		{"count(*) FROM files", int64(len(s.Files))},
		{"coalesce(sum(bytes),0) FROM files", totals.Bytes},
		{"count(*) FROM jobs", int64(len(s.Jobs))},
		{"count(*) FROM jobs WHERE status='held'", totals.HeldJobs},
		{"count(*) FROM attempts", 0},
		{"count(*) FROM scan_changes", 0},
		{"count(*) FROM commands", 0},
		{"count(*) FROM workers", 0},
		{"count(*) FROM publications", 0},
		{"count(*) FROM removals", 0},
		{"count(*) FROM removal_previews", 0},
		{"count(*) FROM results", 0},
		{"count(*) FROM legacy_records", documents},
		{"count(*) FROM legacy_results", totals.Results},
		{"coalesce(sum(original_bytes),0) FROM legacy_results", totals.InputBytes},
		{"coalesce(sum(output_bytes),0) FROM legacy_results", totals.OutputBytes},
		{"count(*) FROM artifacts", totals.Exclusions},
	}
	for _, check := range expected {
		var got int64
		if err := tx.QueryRowContext(ctx, "SELECT "+check.query).Scan(&got); err != nil {
			return err
		}
		if got != check.want {
			return fmt.Errorf("%w: %s", ErrReconciliation, check.query)
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT collection,source_id,digest,document FROM legacy_records")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var doc legacy.Document
		var raw []byte
		if err := rows.Scan(&doc.Collection, &doc.ID, &doc.Digest, &raw); err != nil {
			return err
		}
		doc.Raw = raw
		if !s.Matches(doc) {
			return ErrReconciliation
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return verifyProjection(ctx, tx, s)
}

// Compare every catalog identity and every job, including inactive history.
// The original, untrusted JSON is reconciled independently above.
func verifyProjection(ctx context.Context, tx *sql.Tx, s *legacy.Snapshot) error {
	if err := verifyRootBindings(ctx, tx, s.Roots); err != nil {
		return err
	}
	files, err := tx.QueryContext(ctx, `SELECT id,root_id,path,bytes,status,added_at FROM files
  WHERE facts IS NULL AND identity='legacy-unverified:'||id AND reason='legacy_unverified'
  AND revision=1 AND generation=1 AND removed_at=0 AND removed_path='' AND last_scan=''
  AND codec='' AND width=0 AND height=0 AND duration_ms=0 AND color='' ORDER BY id`)
	if err != nil {
		return err
	}
	defer files.Close()
	for _, want := range s.Files {
		var got legacy.File
		if !files.Next() {
			return ErrReconciliation
		}
		if err := files.Scan(&got.ID, &got.RootID, &got.Path, &got.Bytes, &got.Status, &got.AddedAt); err != nil {
			return err
		}
		if got.ID != want.ID || got.RootID != want.RootID || got.Path != want.Path || got.Bytes != want.Bytes ||
			got.Status != want.Status || got.AddedAt != want.AddedAt {
			return ErrReconciliation
		}
	}
	if files.Next() || files.Err() != nil {
		return ErrReconciliation
	}
	jobs, err := tx.QueryContext(ctx, `SELECT id,kind,root_id,coalesce(file_id,''),profile_id,status,created_at,started_at,finished_at
  FROM jobs WHERE lease IS NULL AND plan IS NULL AND fallback IS NULL AND manual_result='' AND revision=1 AND stage=''
  AND generation=1 AND attempts=0 AND reason='legacy_review' AND worker_id='' AND progress IS NULL
  AND priority=10 AND due_at=0 AND fps=0 AND speed=0 AND eta_seconds=0 AND profile_name=''
  AND input_codec='' AND input_width=0 AND input_height=0 AND input_duration_ms=0 AND input_bytes=0
  AND profile_revision=(kind='transcode' AND status='held') ORDER BY id`)
	if err != nil {
		return err
	}
	defer jobs.Close()
	for _, want := range s.Jobs {
		var got legacy.Job
		if !jobs.Next() {
			return ErrReconciliation
		}
		if err := jobs.Scan(&got.ID, &got.Kind, &got.RootID, &got.FileID, &got.ProfileID, &got.Status, &got.CreatedAt, &got.StartedAt, &got.FinishedAt); err != nil {
			return err
		}
		if got != want {
			return ErrReconciliation
		}
	}
	if jobs.Next() || jobs.Err() != nil {
		return ErrReconciliation
	}
	if err := verifyHistory(ctx, tx, s.Files); err != nil {
		return err
	}
	return verifyExclusions(ctx, tx, s.Files)
}

// A matching byte sum can hide swapped names, owners or result ordering.
// Stream both projections in file-ID order to avoid a second catalog copy.
func verifyHistory(ctx context.Context, tx *sql.Tx, files []legacy.File) error {
	rows, err := tx.QueryContext(ctx, `SELECT file_id,ordinal,id,retained_id,profile_id,status,reason,
      original_bytes,output_bytes,path,recorded_at FROM legacy_results ORDER BY file_id,ordinal`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for _, file := range files {
		for index, want := range file.Results {
			if !rows.Next() {
				return ErrReconciliation
			}
			var owner string
			var ordinal int
			var got legacy.Result
			if err := rows.Scan(&owner, &ordinal, &got.ID, &got.RetainedID, &got.ProfileID, &got.Status, &got.Reason,
				&got.OriginalBytes, &got.OutputBytes, &got.Path, &got.RecordedAt); err != nil {
				return err
			}
			if owner != file.ID || ordinal != index || got != want {
				return ErrReconciliation
			}
		}
	}
	if rows.Next() {
		return ErrReconciliation
	}
	return rows.Err()
}

func verifyExclusions(ctx context.Context, tx *sql.Tx, files []legacy.File) error {
	rows, err := tx.QueryContext(ctx, `SELECT file_id,id,root_id,path,role FROM artifacts
      WHERE released_at=0 AND identity='' ORDER BY file_id,id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for _, file := range files {
		expected := file.Artifacts
		if len(expected) > 1 {
			expected = slices.Clone(expected)
			sort.Slice(expected, func(i, j int) bool { return expected[i].ID < expected[j].ID })
		}
		for _, want := range expected {
			if !rows.Next() {
				return ErrReconciliation
			}
			var owner string
			var got legacy.Artifact
			if err := rows.Scan(&owner, &got.ID, &got.RootID, &got.Path, &got.Role); err != nil {
				return err
			}
			if owner != file.ID || got != want {
				return ErrReconciliation
			}
		}
	}
	if rows.Next() {
		return ErrReconciliation
	}
	return rows.Err()
}
