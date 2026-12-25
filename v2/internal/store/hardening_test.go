package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
)

func TestTimerEditKeepsLeaseButPolicyEditFencesIt(t *testing.T) {
	f := makeFixture(t, media.Overwrite)
	ctx := t.Context()
	db, task := f.db, f.session.Task
	current, err := db.Settings(ctx)
	require(t, err)
	current.Interval = 0
	current, err = db.SaveSettings(ctx, current)
	require(t, err)
	require(t, db.Authorize(ctx, task))
	current.Profiles[0].Enabled = !current.Profiles[0].Enabled
	_, err = db.SaveSettings(ctx, current)
	require(t, err)
	if err := db.Authorize(ctx, task); !errors.Is(err, ErrConflict) {
		t.Fatal("old plan admitted after policy edit", err)
	}
	require(t, db.Release(ctx, task, "admission_changed"))
	if next, err := db.Claim(ctx, Transcode, "another"); err != nil || next != nil {
		t.Fatal("old decision became runnable", next, err)
	}
	f.expect(t, false)
}

func TestRequeueRequiresEvidenceFromCurrentEpoch(t *testing.T) {
	db := setup(t)
	seed(t, db, 1)
	ctx := t.Context()
	task, err := db.Claim(ctx, Probe, "local")
	require(t, err)
	facts := media.Facts{Bytes: task.Bytes, Streams: []media.Stream{{Type: "video", Codec: "h264"}}}
	require(t, db.CompleteProbe(ctx, *task, facts, 1, nil, "no_match"))
	settings := Defaults()
	settings.Profiles[0].Enabled = false
	_, err = db.SaveSettings(ctx, settings)
	require(t, err)
	probe, err := db.Claim(ctx, Probe, "local")
	require(t, err)
	cached, err := db.CachedFacts(ctx, *probe)
	require(t, err)
	if cached == nil || cached.Bytes != task.Bytes {
		t.Fatal("unchanged observations not reused")
	}
	require(t, db.CompleteProbe(ctx, *probe, *cached, 2, nil, "no_match"))
	d, err := db.Details(ctx, task.FileID)
	require(t, err)
	items := []Selection{{ID: d.File.ID, Revision: d.File.Revision}}
	checkBatch := func(epoch int64, want error) {
		t.Helper()
		out, err := db.Batch(ctx, items, "requeue", map[string]int64{task.FileID: epoch})
		require(t, err)
		if !errors.Is(out[0], want) {
			t.Fatalf("requeue returned %v, want %v", out[0], want)
		}
	}
	checkBatch(0, ErrHeld)
	now := time.Now()
	db.now = func() int64 { return now.UnixMilli() }
	check(t, db, "movies", "storage_timeout")
	for range 2 {
		check(t, db, "tv", "")
		check(t, db, "movies", "")
		now = now.Add(recoverySpacing)
	}
	checkBatch(probe.Epoch, ErrHeld)
	epoch, err := db.Epoch(ctx, "movies")
	require(t, err)
	checkBatch(epoch, nil)
	fresh, err := db.Claim(ctx, Probe, "local")
	require(t, err)
	if fresh == nil {
		t.Fatal("fresh probe missing")
	}
	if cached, err := db.CachedFacts(ctx, *fresh); err != nil || cached != nil {
		t.Fatal("explicit requeue reused facts", err)
	}
}

func TestExpiryAfterStorageLossPreservesBackup(t *testing.T) {
	f := makeFixture(t, media.Overwrite)
	ctx := t.Context()
	f.req.Retention = publication.Retain
	f.session.RetentionDays = 1
	j, err := f.publisher.Prepare(ctx, f.req, f.output)
	require(t, err)
	j, err = f.publisher.Commit(ctx, j)
	require(t, err)
	later := time.Now().Add(25 * time.Hour).UnixMilli()
	f.db.now = func() int64 { return later }
	due, err := f.db.DueBackup(ctx)
	require(t, err)
	if due == nil {
		t.Fatal("expected backup to be eligible")
	}
	check(t, f.db, "tv", "storage_timeout")
	if _, err := f.publisher.Expire(ctx, due.Journal); !errors.Is(err, ErrHeld) {
		t.Fatal("expired after losing admission", err)
	}
	data, err := os.ReadFile(filepath.Join(f.publisher.Root.Path, j.Backup))
	require(t, err)
	if string(data) != sourceBytes {
		t.Fatal("retained original changed")
	}
	f.expect(t, true)
}

func TestAdjacentAllocationRespectsDurableNames(t *testing.T) {
	f := makeFixture(t, media.Adjacent)
	ctx := t.Context()
	f.publisher.Reserved = f.session.Reserved
	_, err := f.db.db.Exec(`INSERT INTO artifacts(id,root_id,file_id,path,role)
 VALUES('prior','movies',?,'sample.encoded.mkv','adjacent')`, f.session.Task.FileID)
	require(t, err)
	j, err := f.publisher.Prepare(ctx, f.req, f.output)
	require(t, err)
	if j.Destination != "sample.encoded.1.mkv" {
		t.Fatalf("selected reserved destination: %s", j.Destination)
	}
	_, err = f.publisher.Commit(ctx, j)
	require(t, err)
	f.expect(t, true)
}

func TestJobInputsSurviveCatalogChangeAndDeletion(t *testing.T) {
	ctx := t.Context()
	db := setup(t)
	seed(t, db, 1)
	probe, err := db.Claim(ctx, Probe, "local")
	require(t, err)
	facts := media.Facts{Codec: "h264", Width: 1920, Height: 1080, DurationMS: 45000, Bytes: probe.Bytes}
	require(t, db.CompleteProbe(ctx, *probe, facts, 1, []Candidate{{Plan: media.Plan{ProfileID: "first"}}}, ""))
	_, err = db.db.Exec(`UPDATE files SET codec='hevc',bytes=9,width=3840,generation=generation+1,
 removed_at=1,removed_path=path,path='tombstone' WHERE id=?`, probe.FileID)
	require(t, err)
	page, err := db.Jobs(ctx, Filter{Search: "clip000"})
	require(t, err)
	if len(page.Items) != 2 {
		t.Fatal("missing job history for removed name", page)
	}
	for _, job := range page.Items {
		if job.Codec != "h264" || job.Width != 1920 || job.Height != 1080 || job.Bytes != probe.Bytes || job.DurationMS != 45000 {
			t.Fatal("job input changed", job)
		}
	}
}
