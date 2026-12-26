package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/legacy"
	"squeezarr/v2/internal/storage"
)

func TestActivationPreservesArchivedScratchAndProbe(t *testing.T) {
	ctx := t.Context()
	source, fixture := legacyFixture(t, 1)
	files := `[{"fileId":"original","status":"failed","path":"/v1/movie.mkv","size":200},
		{"fileId":"scratch","status":"ignored","path":"/v1/.movie.transcodetmp.job.gen.mkv","size":5}]`
	jobs := `[{"jobId":"job","type":"TRANSCODE_FILE","status":"failed","lifecyclePhase":"failed","finishedAt":1,
		"payload":{"fileId":"original","settingId":"default-hevc"},"taskGenerationId":"gen","outputMode":"overwrite",
		"preparedOutputPath":"/v1/.movie.transcodetmp.job.gen.mkv","finalOutputPath":"/v1/movie.mkv"},
		{"jobId":"probe","type":"PROBE_FILE","payload":{"fileId":"scratch"},"status":"done","finishedAt":2}]`
	require(t, os.WriteFile(filepath.Join(source, "files.json"), []byte(files), 0600))
	require(t, os.WriteFile(filepath.Join(source, "jobs.json"), []byte(jobs), 0600))
	snap, err := legacy.Assess(ctx, source, fixture.Roots)
	require(t, err)
	target := filepath.Join(t.TempDir(), "review")
	require(t, ImportLegacy(ctx, target, snap, snap.Report.Digest))
	require(t, ActivateLegacy(ctx, target, snap, snap.Report.Digest))
	db, err := Open(ctx, target)
	require(t, err)
	defer db.Close()
	require(t, db.Start(ctx, snap.Roots, []byte("{}")))
	var ok bool
	require(t, db.db.QueryRow(`SELECT paused=1 AND
	  (SELECT count(*) FROM legacy_records)=5 AND
	  (SELECT count(*) FROM files)=1 AND (SELECT count(*) FROM jobs)=1 AND
	  EXISTS(SELECT 1 FROM artifacts WHERE file_id='original' AND role='legacy_scratch'
	    AND path='.movie.transcodetmp.job.gen.mkv' AND released_at=0)
	  FROM settings`).Scan(&ok))
	if !ok || db.ReviewOnly() {
		t.Fatal("history, exclusion or pause lost")
	}
}

func TestActivationRequiresFrozenSourceAndStoppedReview(t *testing.T) {
	ctx := t.Context()
	source, snap := legacyFixture(t, 3)
	dir := filepath.Join(t.TempDir(), "review")
	digest := snap.Report.Digest
	activate := func() error { return ActivateLegacy(ctx, dir, snap, digest) }
	if err := activate(); !errors.Is(err, ErrImportTarget) {
		t.Fatal("nonexistent target accepted", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("created a target during activation")
	}
	require(t, ImportLegacy(ctx, dir, snap, digest))
	db, err := Open(ctx, dir)
	require(t, err)
	require(t, db.Start(ctx, snap.Roots, []byte("{}")))
	if !db.ReviewOnly() || !errors.Is(activate(), ErrBusy) {
		t.Fatal("bypassed running review")
	}
	require(t, db.Close())
	if err := ActivateLegacy(ctx, dir, snap, "wrong"); !errors.Is(err, legacy.ErrChanged) {
		t.Fatal("manifest mismatch", err)
	}
	require(t, os.WriteFile(filepath.Join(source, "jobs.json"), []byte("[]"), 0600))
	if err := activate(); !errors.Is(err, legacy.ErrChanged) {
		t.Fatal("accepted changed export", err)
	}
	db, err = Open(ctx, dir)
	require(t, err)
	defer db.Close()
	require(t, db.Start(ctx, snap.Roots, []byte("{}")))
	if !db.ReviewOnly() || !errors.Is(db.SetPaused(ctx, false), ErrConflict) {
		t.Fatal("failed activation released pause")
	}
}

func TestActivationReconcilesTransactionally(t *testing.T) {
	for name, alter := range map[string]string{
		"settings":     "UPDATE settings SET config='{}'",
		"output":       "UPDATE legacy_results SET path='other.mkv'",
		"file":         "UPDATE files SET path='different.mkv' WHERE id='f00000'",
		"job":          "UPDATE jobs SET revision=3",
		"exclusion":    "UPDATE artifacts SET released_at=42",
		"partial":      "UPDATE legacy_import SET phase='archive'",
		"changed root": "UPDATE roots SET storage_group='other'",
		"mount hold":   "UPDATE roots SET held_reason='storage_unavailable'",
		"late failure": `CREATE TRIGGER interrupt_activation BEFORE INSERT ON events WHEN NEW.code='legacy_activated'
  BEGIN SELECT RAISE(ABORT,'interrupt'); END`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			_, snap := legacyFixture(t, 2)
			dir := filepath.Join(t.TempDir(), "review")
			require(t, ImportLegacy(ctx, dir, snap, snap.Report.Digest))
			s, err := Open(ctx, dir)
			require(t, err)
			_, err = s.db.Exec(alter)
			require(t, err)
			require(t, s.Close())
			if err := ActivateLegacy(ctx, dir, snap, snap.Report.Digest); err == nil {
				t.Fatal("activation succeeded unexpectedly")
			}
			s, err = Open(ctx, dir)
			require(t, err)
			defer s.Close()
			var safe bool
			require(t, s.db.QueryRow(`SELECT l.activated_at=0 AND s.paused AND
  EXISTS(SELECT 1 FROM jobs WHERE status='held') AND EXISTS(SELECT 1 FROM files WHERE status='pending')
  FROM legacy_import l CROSS JOIN settings s`).Scan(&safe))
			if !safe {
				t.Fatal("partial activation was committed")
			}
			if _, err := s.db.Exec("UPDATE settings SET paused=0"); err == nil {
				t.Fatal("review guard bypassed")
			}
		})
	}
}

func TestActivationRejectsUnaccountedOutputs(t *testing.T) {
	for name, job := range map[string]string{
		"orphan": `{"jobId":"lost","type":"TRANSCODE_FILE","payload":{"fileId":"removed","settingId":"default-hevc"},
  "status":"failed","finalOutputPath":"/v1/untracked.mkv"}`,
		"probe": `{"jobId":"probe","type":"PROBE_FILE","payload":{"fileId":"f00000"},
  "status":"failed","preparedOutputPath":"/v1/untracked.mkv"}`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			src, fixture := legacyFixture(t, 2)
			require(t, os.WriteFile(filepath.Join(src, "jobs.json"), []byte(job), 0600))
			snap, err := legacy.Assess(ctx, src, fixture.Roots)
			require(t, err)
			dir := filepath.Join(t.TempDir(), "review")
			require(t, ImportLegacy(ctx, dir, snap, snap.Report.Digest))
			if err := ActivateLegacy(ctx, dir, snap, snap.Report.Digest); !errors.Is(err, ErrUnsafeHistory) {
				t.Fatal("unowned outputs must block activation", err)
			}
		})
	}
}

func TestActivationOnSplitRootsRequiresObservationBeforePolicyChanges(t *testing.T) {
	ctx := t.Context()
	src, _ := legacyFixture(t, 1)
	roots := []config.Root{
		{ID: "movies", Group: "library", Path: "/data/movies", VirtualPath: "/data/movies", Marker: "synthetic-movies"},
		{ID: "tv", Group: "library", Path: "/data/tv", VirtualPath: "/data/tv", Marker: "synthetic-tv"},
	}
	require(t, os.WriteFile(filepath.Join(src, "files.json"), []byte(`[
  {"fileId":"f00000","path":"/data/movies/a.mkv","size":1234,"status":"ignored"},
  {"fileId":"f00001","path":"/data/tv/b.mkv","size":4321,"status":"queued"}]`), 0600))
	require(t, os.WriteFile(filepath.Join(src, "jobs.json"), []byte(`[
  {"jobId":"scan","type":"SCAN_DIRECTORY","status":"done","finishedAt":12},
  {"jobId":"encode","type":"TRANSCODE_FILE","payload":{"fileId":"f00001","settingId":"default-hevc"},
  "status":"pending"}]`), 0600))
	snap, err := legacy.Assess(ctx, src, roots)
	require(t, err)
	dir := filepath.Join(t.TempDir(), "review")
	require(t, ImportLegacy(ctx, dir, snap, snap.Report.Digest))
	require(t, ActivateLegacy(ctx, dir, snap, snap.Report.Digest))
	db, err := Open(ctx, dir)
	require(t, err)
	defer db.Close()
	if err := db.Start(ctx, roots[:1], []byte("{}")); !errors.Is(err, ErrReconciliation) {
		t.Fatal("accepted a missing TV root", err)
	}
	require(t, db.Start(ctx, roots, []byte("{}")))
	v, err := db.Settings(ctx)
	require(t, err)
	v.Profiles[0].Enabled = !v.Profiles[0].Enabled
	_, err = db.SaveSettings(ctx, v)
	require(t, err)
	var safe bool
	require(t, db.db.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM jobs WHERE finished_at=0)
  AND EXISTS(SELECT 1 FROM files WHERE id='f00000' AND status='ignored')
  AND EXISTS(SELECT 1 FROM files WHERE id='f00001' AND status='stopped')
  AND EXISTS(SELECT 1 FROM jobs WHERE id='encode' AND status='superseded')
  AND EXISTS(SELECT 1 FROM legacy_records WHERE source_id='scan')`).Scan(&safe))
	if !safe {
		t.Fatal("unobserved media became actionable")
	}
}

func TestActivationCannotReleaseARestoredCatalog(t *testing.T) {
	ctx := t.Context()
	_, snap := legacyFixture(t, 2)
	base := t.TempDir()
	dir := filepath.Join(base, "review")
	backup := filepath.Join(base, "backup")
	restored := filepath.Join(base, "restored")
	digest := snap.Report.Digest
	require(t, ImportLegacy(ctx, dir, snap, digest))
	require(t, ActivateLegacy(ctx, dir, snap, digest))
	_, err := Backup(ctx, dir, backup)
	require(t, err)
	_, err = Restore(ctx, backup, restored)
	require(t, err)
	if err := ActivateLegacy(ctx, restored, snap, digest); !errors.Is(err, ErrImportTarget) {
		t.Fatal("restored monitor escaped review", err)
	}
	db, err := Open(ctx, restored)
	require(t, err)
	require(t, db.Start(ctx, snap.Roots, []byte("{}")))
	if !db.ReviewOnly() || !errors.Is(db.SetPaused(ctx, false), ErrConflict) {
		t.Fatal("restored snapshot was runnable")
	}
	require(t, db.Close())
	require(t, os.Remove(filepath.Join(dir, importMarker)))
	db, err = Open(ctx, dir)
	require(t, err)
	defer db.Close()
	if err := db.Start(ctx, snap.Roots, []byte("{}")); !errors.Is(err, ErrImportTarget) {
		t.Fatal("activated monitor accepted a missing manifest", err)
	}
}

func TestActivationPreservesHistoryAndEnforcesFreshWork(t *testing.T) {
	ctx := t.Context()
	_, snap := legacyFixture(t, 2)
	dir := filepath.Join(t.TempDir(), "review")
	digest := snap.Report.Digest
	require(t, ImportLegacy(ctx, dir, snap, digest))
	review, err := Open(ctx, dir)
	require(t, err)
	require(t, review.Start(ctx, snap.Roots, []byte("{}")))
	require(t, review.Close())
	require(t, ActivateLegacy(ctx, dir, snap, digest))
	for _, repeat := range []func() error{
		func() error { return ActivateLegacy(ctx, dir, snap, digest) },
		func() error { return ImportLegacy(ctx, dir, snap, digest) },
	} {
		if err := repeat(); !errors.Is(err, ErrActivated) {
			t.Fatal("repeated activation or import", err)
		}
	}
	db, err := Open(ctx, dir)
	require(t, err)
	mismatch := slices.Clone(snap.Roots)
	mismatch[0].Marker = "different"
	if !errors.Is(db.Start(ctx, mismatch, []byte("{}")), ErrReconciliation) {
		t.Fatal("accepted unrecognized root")
	}
	require(t, db.Start(ctx, snap.Roots, []byte("{}")))
	paused, err := db.Paused(ctx)
	require(t, err)
	if !paused || db.ReviewOnly() {
		t.Fatal("activated monitor must be paused and outside review")
	}
	check(t, db, "fixture", "")
	before, err := db.Details(ctx, "f00000")
	require(t, err)
	if len(before.File.Actions) != 0 {
		t.Fatal("offered actions before seeing the actual source")
	}
	if err := db.FileAction(ctx, "f00000", 1, "requeue"); !errors.Is(err, ErrHeld) {
		t.Fatal("requeued an unobserved import", err)
	}
	require(t, db.SetPaused(ctx, false))
	_, err = db.RequestScan(ctx, "fixture")
	require(t, err)
	scan, err := db.Claim(ctx, Scan, "local")
	require(t, err)
	if scan == nil {
		t.Fatal("activated catalog did not resume")
	}
	require(t, db.Observe(ctx, *scan, []storage.Observation{
		{Path: "film.mkv", Identity: "first", Bytes: 100},
		{Path: "movie00001.mkv", Identity: "second", Bytes: 1},
		{Path: "film.hevc.mkv", Identity: "adjacent", Bytes: 80},
		{Path: ".retired.mkv", Identity: "retired", Bytes: 5},
		{Path: "new.mkv", Identity: "third", Bytes: 40},
	}))
	require(t, db.CompleteScan(ctx, *scan))
	for _, query := range []string{
		"SELECT count(*)=3 FROM files",
		"SELECT status='stopped' AND identity='second' FROM files WHERE id='f00001'",
		"SELECT status='transcoded' AND identity='first' FROM files WHERE id='f00000'",
		"SELECT status='superseded' AND finished_at>0 FROM jobs WHERE id='pending'",
		"SELECT count(*)=1 AND max(input_bytes)=40 FROM jobs WHERE finished_at=0",
		"SELECT count(*)=1 FROM result_history WHERE job_id IS NULL",
		"SELECT count(*)=2 FROM artifacts WHERE released_at=0",
	} {
		var ok bool
		require(t, db.db.QueryRow(query).Scan(&ok))
		if !ok {
			t.Fatal(query)
		}
	}
	require(t, db.SetPaused(ctx, true))
	detail, err := db.Details(ctx, "f00000")
	require(t, err)
	if detail.CanDelete || len(detail.Results) != 1 || detail.Results[0].CanDelete || detail.Results[0].CanReplace || detail.Results[0].CanRollback {
		t.Fatal("legacy history conferred maintenance rights")
	}
	if !slices.Equal(detail.File.Actions, []string{"requeue"}) {
		t.Fatal("freshly scanned source cannot be requeued")
	}
	if _, err := db.SelectRemoval(ctx, "f00000", "", detail.File.Revision, ""); !errors.Is(err, ErrHeld) {
		t.Fatal("unverified file selected for removal", err)
	}
	require(t, db.FileAction(ctx, "f00000", detail.File.Revision, "requeue"))
	require(t, db.Close())
	db, err = Open(ctx, dir)
	require(t, err)
	defer db.Close()
	require(t, db.Start(ctx, snap.Roots, []byte("{}")))
	if db.ReviewOnly() {
		t.Fatal("activation lost after restart")
	}
	require(t, db.SetPaused(ctx, false))
	probe, err := db.Claim(ctx, Probe, "local")
	require(t, err)
	if probe != nil {
		t.Fatal("reused stale health evidence")
	}
	check(t, db, "fixture", "")
	probe, err = db.Claim(ctx, Probe, "local")
	require(t, err)
	if probe == nil || probe.Path != "new.mkv" {
		t.Fatal("unexpected first probe", probe)
	}
}
