package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/legacy"
)

func legacyFixture(t *testing.T, n int) (string, *legacy.Snapshot) {
	t.Helper()
	dir := t.TempDir()
	// Descending export order makes a checkpoint on record order fail.
	var files strings.Builder
	for i := n - 1; i > 0; i-- {
		fmt.Fprintf(&files, "{\"fileId\":\"f%05d\",\"path\":\"/v1/movie%05d.mkv\",\"status\":\"pending\",\"size\":1}\n", i, i)
	}
	files.WriteString(`{"fileId":"f00000","path":"/v1/film.mkv","addedAt":22,"processedAt":33,
  "status":"transcoded","size":100,"errorMessage":"original diagnostic","ffprobeData":{"streams":[]},
  "retiredOutputPaths":["/v1/.retired.mkv"],
  "transcodeResults":[{"settingId":"default-hevc","settingName":"Previous name","inputSize":100,
    "status":"done","outputPath":"/v1/film.hevc.mkv","outputSize":80,"retainedId":"retained",
    "sourceIdentity":{"size":100},"outputIdentity":{"size":80},"completedAt":33}]}`)
	docs := map[string]string{
		"settings": `{"settingsId":"main","processingPaused":false,"autoScanIntervalMinutes":45,
   "builtinOverrides":[{"id":"default-hevc","enabled":false}]}`,
		"files": files.String(),
		"jobs": `[{"jobId":"finished","type":"TRANSCODE_FILE","payload":{"fileId":"f00000","settingId":"default-hevc"},
    "status":"done","createdAt":21,"startedAt":22,"finishedAt":33,"progress":"11:12:13"},
   {"jobId":"pending","type":"PROBE_FILE","payload":{"fileId":"f00000"},"status":"pending","createdAt":44},
   {"jobId":"missing-history","type":"PROBE_FILE","payload":{"fileId":"pruned"},"status":"failed","finishedAt":12}]`,
	}
	for name, data := range docs {
		if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	roots := []config.Root{{ID: "fixture", Path: "/v1", VirtualPath: "/v2", Marker: "synthetic"}}
	snapshot, err := legacy.Assess(t.Context(), dir, roots)
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshot.Validate(snapshot.Report.Digest); err != nil {
		t.Fatalf("%v %v", err, snapshot.Report.Blockers)
	}
	return dir, snapshot
}

func TestLegacyImportPreservesHistoryAndPreventsActivation(t *testing.T) {
	ctx := t.Context()
	source, snapshot := legacyFixture(t, 3)
	target := filepath.Join(t.TempDir(), "review")
	expected := snapshot.Report.Digest
	for range 2 {
		if err := ImportLegacy(ctx, target, snapshot, expected); err != nil {
			t.Fatal(err)
		}
	}
	after, err := legacy.Assess(ctx, source, snapshot.Roots)
	if err != nil || after.Report.Digest != expected {
		t.Fatal("source export changed")
	}

	s, err := Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := ImportLegacy(ctx, target, snapshot, expected); !errors.Is(err, ErrBusy) {
		t.Fatalf("live target: %v", err)
	}
	for _, query := range []string{
		"SELECT count(*)=3 AND sum(bytes)=102 AND count(facts)=0 FROM files",
		"SELECT count(*)=1 AND sum(output_bytes)=80 AND count(job_id)=0 FROM result_history",
		"SELECT count(*)=1 AND max(retained_id)='retained' FROM legacy_results",
		"SELECT count(*)=2 AND count(lease)=0 AND count(plan)=0 FROM jobs",
		"SELECT status='held' AND finished_at=0 FROM jobs WHERE id='pending'",
		"SELECT status='succeeded' AND finished_at=33 FROM jobs WHERE id='finished'",
		"SELECT count(*)=2 AND sum(released_at)=0 FROM artifacts",
		"SELECT count(*)=7 FROM legacy_records",
		"SELECT json_extract(document,'$.processedAt')=33 AND json_extract(document,'$.errorMessage')='original diagnostic' FROM legacy_records WHERE source_id='f00000'",
		"SELECT phase='complete' AND original_pause=0 FROM legacy_import",
		"SELECT count(*)=0 FROM publications",
	} {
		var pass bool
		if err := s.db.QueryRowContext(ctx, query).Scan(&pass); err != nil || !pass {
			t.Fatalf("%s: %v", query, err)
		}
	}
	if _, err := s.db.Exec("UPDATE legacy_import SET digest='wrong'"); err == nil {
		t.Fatal("mutable manifest")
	}
	if _, err := s.db.Exec("DELETE FROM legacy_records"); err == nil {
		t.Fatal("mutable archive")
	}
	defaults, err := json.Marshal(Defaults())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx, snapshot.Roots, defaults); err != nil {
		t.Fatal(err)
	}
	settings, err := s.Settings(ctx)
	if err != nil || settings.Interval != 45 || settings.Profiles[0].Enabled {
		t.Fatal("effective settings changed")
	}
	if err := s.SetPaused(ctx, false); err == nil {
		t.Fatal("migration activation permitted")
	}
	if paused, err := s.Paused(ctx); err != nil || !paused {
		t.Fatal("migration pause not durable")
	}
	if job, err := s.Claim(ctx, Probe, "worker"); err != nil || job != nil {
		t.Fatalf("dispatched migrated job: %v", err)
	}
}

func TestLegacyImportCheckpointAndRestart(t *testing.T) {
	ctx := t.Context()
	source, snapshot := legacyFixture(t, importBatch+10)
	target := filepath.Join(t.TempDir(), "restart")
	expected := snapshot.Report.Digest
	manifest, err := json.Marshal(snapshot.Report.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareImportDirectory(target, manifest); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`CREATE TRIGGER interrupt_test BEFORE INSERT ON files WHEN NEW.id='f00129'
 BEGIN SELECT RAISE(ABORT,'synthetic interruption'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.importLegacy(ctx, snapshot, expected, string(manifest)); err == nil {
		t.Fatal("expected interruption")
	}
	var count int
	var last string
	if err := s.db.QueryRow("SELECT (SELECT count(*) FROM files),checkpoint FROM legacy_import").Scan(&count, &last); err != nil {
		t.Fatal(err)
	}
	if count != importBatch || last != "f00127" {
		t.Fatalf("checkpoint count=%d last=%s", count, last)
	}
	if err := s.Start(ctx, snapshot.Roots, []byte("{}")); err == nil {
		t.Fatal("booted a partial import")
	}
	if _, err := s.db.Exec("DROP TRIGGER interrupt_test"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	jobs := filepath.Join(source, "jobs.json")
	original, err := os.ReadFile(jobs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jobs, append(original, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	changed, err := legacy.Assess(ctx, source, snapshot.Roots)
	if err != nil {
		t.Fatal(err)
	}
	if err := ImportLegacy(ctx, target, changed, changed.Report.Digest); !errors.Is(err, legacy.ErrChanged) {
		t.Fatal(err)
	}
	if err := os.WriteFile(jobs, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := ImportLegacy(ctx, target, snapshot, expected); err != nil {
		t.Fatal(err)
	}
	if err := ImportLegacy(ctx, target, snapshot, expected); err != nil {
		t.Fatal(err)
	}
}

func TestImportRefusesUnsafeTargetsBeforeOpeningSQLite(t *testing.T) {
	source, snapshot := legacyFixture(t, 1)
	parent := t.TempDir()
	existing := filepath.Join(parent, "existing")
	if err := os.Mkdir(existing, 0700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(existing, "squeezarr-v2.db")
	if err := os.WriteFile(db, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(existing, link); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{source, filepath.Join(source, "nested"), existing, link, filepath.Join(link, "nested")} {
		if err := ImportLegacy(t.Context(), target, snapshot, snapshot.Report.Digest); !errors.Is(err, ErrImportTarget) {
			t.Fatalf("unsafe target accepted: %v", err)
		}
	}
	if data, err := os.ReadFile(db); err != nil || string(data) != "unrelated" {
		t.Fatal("unrelated database changed")
	}
	target := filepath.Join(parent, "never-created")
	if err := ImportLegacy(t.Context(), target, snapshot, "wrong"); !errors.Is(err, legacy.ErrChanged) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ImportLegacy(ctx, target, snapshot, snapshot.Report.Digest); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created target on failed validation")
	}
}

func TestLegacyImportRejectsEqualCountEdits(t *testing.T) {
	ctx := t.Context()
	_, snapshot := legacyFixture(t, 2)
	target := filepath.Join(t.TempDir(), "review")
	require(t, ImportLegacy(ctx, target, snapshot, snapshot.Report.Digest))
	s, err := Open(ctx, target)
	require(t, err)
	defer s.Close()
	for name, query := range map[string]string{
		"enrollment":         "UPDATE roots SET binding='different'",
		"storage group":      "UPDATE roots SET storage_group='different'",
		"history path":       "UPDATE legacy_results SET path='changed'",
		"history ordinal":    "UPDATE legacy_results SET ordinal=3",
		"history owner":      "UPDATE legacy_results SET file_id='f00001'",
		"retained ID":        "UPDATE legacy_results SET retained_id='different'",
		"exclusion path":     "UPDATE artifacts SET path='changed' WHERE path='.retired.mkv'",
		"exclusion role":     "UPDATE artifacts SET role='output'",
		"exclusion owner":    "UPDATE artifacts SET file_id='f00001'",
		"untrusted identity": "UPDATE artifacts SET identity='claimed'",
		"released exclusion": "UPDATE artifacts SET released_at=123",
		"extra exclusion":    "INSERT INTO artifacts(id,root_id,file_id,path,role,released_at) VALUES('extra','fixture','f00000','orphan.mkv','historical',1)",
		"generated metadata": "UPDATE files SET codec='h264'",
		"removed source":     "UPDATE files SET removed_at=1",
		"active fallback":    "UPDATE jobs SET fallback='{}'",
		"manual replacement": "UPDATE jobs SET manual_result='retained'",
		"extra result":       "INSERT INTO results(id,file_id,job_id,profile_id,status,reason,original_bytes,output_bytes,recorded_at) VALUES('extra','f00000','finished','default-hevc','done','',1,1,10)",
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := s.db.BeginTx(ctx, nil)
			require(t, err)
			defer tx.Rollback()
			result, err := tx.ExecContext(ctx, query)
			require(t, err)
			n, err := result.RowsAffected()
			require(t, err)
			if n == 0 {
				t.Fatal("test did not alter the projection")
			}
			if err := verifyImport(ctx, tx, snapshot); !errors.Is(err, ErrReconciliation) {
				t.Fatalf("modified projection accepted: %v", err)
			}
		})
	}
}

func TestLegacyImportDoesNotCompleteAlteredCheckpoint(t *testing.T) {
	ctx := t.Context()
	_, snapshot := legacyFixture(t, 1)
	target := filepath.Join(t.TempDir(), "review")
	manifest, err := json.Marshal(snapshot.Report.Manifest)
	require(t, err)
	require(t, prepareImportDirectory(target, manifest))
	s, err := Open(ctx, target)
	require(t, err)
	_, err = s.db.Exec(`CREATE TRIGGER interrupt_test BEFORE INSERT ON settings
     BEGIN SELECT RAISE(ABORT,'synthetic interruption'); END`)
	require(t, err)
	if err := s.importLegacy(ctx, snapshot, snapshot.Report.Digest, string(manifest)); err == nil {
		t.Fatal("expected interruption")
	}
	_, err = s.db.Exec("DROP TRIGGER interrupt_test; UPDATE legacy_results SET path='changed'")
	require(t, err)
	require(t, s.Close())
	if err := ImportLegacy(ctx, target, snapshot, snapshot.Report.Digest); !errors.Is(err, ErrReconciliation) {
		t.Fatalf("incorrect resume result: %v", err)
	}
	s, err = Open(ctx, target)
	require(t, err)
	defer s.Close()
	var phase string
	require(t, s.db.QueryRow("SELECT phase FROM legacy_import").Scan(&phase))
	if phase != "archive" || s.Start(ctx, snapshot.Roots, []byte("{}")) == nil {
		t.Fatal("modified import became available")
	}
}

func TestLegacyImportHeldTranscodeSurvivesFirstStart(t *testing.T) {
	ctx := t.Context()
	source, fixture := legacyFixture(t, 2)
	jobs := `[{"jobId":"pending","type":"TRANSCODE_FILE","payload":{"fileId":"f00001","settingId":"default-hevc"},"status":"pending","createdAt":22}]`
	require(t, os.WriteFile(filepath.Join(source, "jobs.json"), []byte(jobs), 0600))
	snapshot, err := legacy.Assess(ctx, source, fixture.Roots)
	require(t, err)
	target := filepath.Join(t.TempDir(), "review")
	require(t, ImportLegacy(ctx, target, snapshot, snapshot.Report.Digest))
	s, err := Open(ctx, target)
	require(t, err)
	defer s.Close()
	require(t, s.Start(ctx, snapshot.Roots, []byte("{}")))
	var valid bool
	require(t, s.db.QueryRow(`SELECT status='held' AND reason='legacy_review' AND finished_at=0
       AND lease IS NULL AND plan IS NULL FROM jobs WHERE id='pending'`).Scan(&valid))
	if !valid {
		t.Fatal("monitor changed the imported transcode's hold")
	}
}

func TestLegacyImportResumeAtPhaseBoundaries(t *testing.T) {
	ctx := t.Context()
	_, snapshot := legacyFixture(t, importBatch+10)
	digest := snapshot.Report.Digest
	manifest, err := json.Marshal(snapshot.Report.Manifest)
	require(t, err)
	total := len(snapshot.Files)
	for _, tc := range []struct {
		name, trigger, phase  string
		files, jobs, archived int
	}{
		{"after sidecar", "", "", 0, 0, 0},
		{"initial enrollment", "roots", "", 0, 0, 0},
		{"job batch", "jobs WHEN NEW.id='pending'", "jobs", total, 0, 0},
		{"archive batch", "legacy_records WHEN NEW.source_id='f00001'", "archive", total, 2, importBatch},
		{"final transaction", "events WHEN NEW.code='legacy_import_paused'", "archive", total, 2, total + 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "partial")
			require(t, prepareImportDirectory(target, manifest))
			s, err := Open(ctx, target)
			require(t, err)
			if tc.trigger != "" {
				_, err = s.db.Exec("CREATE TRIGGER interrupt_test BEFORE INSERT ON " + tc.trigger +
					" BEGIN SELECT RAISE(ABORT,'synthetic interruption'); END")
				require(t, err)
				if err := s.importLegacy(ctx, snapshot, digest, string(manifest)); err == nil {
					t.Fatal("expected interruption")
				}
				_, err = s.db.Exec("DROP TRIGGER interrupt_test")
				require(t, err)
			}
			var phase string
			var files, jobs, archived, settings int
			require(t, s.db.QueryRow(`SELECT coalesce((SELECT phase FROM legacy_import),''),
              (SELECT count(*) FROM files), (SELECT count(*) FROM jobs),
              (SELECT count(*) FROM legacy_records), (SELECT count(*) FROM settings)`).
				Scan(&phase, &files, &jobs, &archived, &settings))
			if phase != tc.phase || files != tc.files || jobs != tc.jobs || archived != tc.archived || settings != 0 {
				t.Fatalf("partial state phase=%q files=%d jobs=%d archived=%d settings=%d", phase, files, jobs, archived, settings)
			}
			if err := s.Start(ctx, snapshot.Roots, []byte("{}")); !errors.Is(err, ErrImportTarget) {
				t.Fatalf("monitor accepted partial target: %v", err)
			}
			require(t, s.Close())
			require(t, ImportLegacy(ctx, target, snapshot, digest))
			require(t, ImportLegacy(ctx, target, snapshot, digest))
		})
	}
}

func TestLegacyImportReviewAfterBackupRestore(t *testing.T) {
	ctx := t.Context()
	_, snapshot := legacyFixture(t, 2)
	parent := t.TempDir()
	original := filepath.Join(parent, "original")
	backup := filepath.Join(parent, "backup")
	restored := filepath.Join(parent, "restored")
	require(t, ImportLegacy(ctx, original, snapshot, snapshot.Report.Digest))
	_, err := Backup(ctx, original, backup)
	require(t, err)
	_, err = Restore(ctx, backup, restored)
	require(t, err)
	s, err := Open(ctx, restored)
	require(t, err)
	defer s.Close()
	require(t, s.Start(ctx, snapshot.Roots, []byte("{}")))
	if err := s.SetPaused(ctx, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("restored legacy snapshot lost review hold: %v", err)
	}
	var records int
	require(t, s.db.QueryRow("SELECT count(*) FROM legacy_records").Scan(&records))
	if records != 6 {
		t.Fatalf("restored legacy archive has %d records", records)
	}
	require(t, os.WriteFile(filepath.Join(original, importMarker), []byte("{}"), 0600))
	damaged, err := Open(ctx, original)
	require(t, err)
	defer damaged.Close()
	if err := damaged.Start(ctx, snapshot.Roots, []byte("{}")); !errors.Is(err, ErrImportTarget) {
		t.Fatalf("accepted changed marker: %v", err)
	}
}
