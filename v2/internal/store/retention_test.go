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

func TestRollbackRetainsDisplacedEncodeUntilOriginalDeadline(t *testing.T) {
	ctx := t.Context()
	f := finishedMedia(t, media.Overwrite, publication.Retain)
	record, err := f.db.Publication(ctx, f.result.ID)
	require(t, err)
	if record.Expiry <= f.db.now() {
		t.Fatal("no original retention deadline")
	}

	checkBlocked := func() {
		t.Helper()
		details, err := f.db.Details(ctx, f.fileID)
		require(t, err)
		if details.File.RetentionUntil != record.Expiry || len(details.File.Actions) != 0 || details.CanDelete {
			t.Fatal("backup did not protect file", details.File)
		}
		if err := f.db.FileAction(ctx, f.fileID, details.File.Revision, "requeue"); !errors.Is(err, ErrPending) {
			t.Fatal("allowed a second generation before cleanup", err)
		}
	}
	checkBlocked()
	now := record.Expiry - time.Hour.Milliseconds()
	f.db.now = func() int64 { return now }
	session := PublicationSession{Store: f.db, Task: record.Task, FileRevision: f.revision(t)}
	f.publisher.Save = session.Save
	reversed, err := f.publisher.Reverse(ctx, record.Journal)
	require(t, err)
	checkBlocked()
	backup := filepath.Join(f.publisher.Root.Path, reversed.Backup)
	displaced, err := os.ReadFile(backup)
	require(t, err)
	if string(displaced) != encodedBytes {
		t.Fatal("missing displaced encode")
	}
	if due, err := f.db.DueBackup(ctx); err != nil || due != nil {
		t.Fatal("early expiry", err)
	}
	now = record.Expiry
	checkBlocked()
	due, err := f.db.DueBackup(ctx)
	require(t, err)
	if due == nil || due.Journal.ID != reversed.ID || due.Expiry != record.Expiry {
		t.Fatal("rollback changed expiry or selected the wrong backup", due)
	}
	cleanup := PublicationSession{Store: f.db, Task: due.Task, Previous: due.Journal.Phase}
	f.publisher.Save = cleanup.Save
	_, err = f.publisher.Expire(ctx, due.Journal)
	require(t, err)
	if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expired encode remained", err)
	}
	restored, err := os.ReadFile(f.source)
	require(t, err)
	if string(restored) != sourceBytes {
		t.Fatal("cleanup affected the restored source")
	}
	details, err := f.db.Details(ctx, f.fileID)
	require(t, err)
	if !details.CanDelete || details.File.RetentionUntil != 0 || details.File.Status != "stopped" {
		t.Fatal("cleanup failed to release stopped file", details.File)
	}
	require(t, f.db.FileAction(ctx, f.fileID, details.File.Revision, "requeue"))
}
