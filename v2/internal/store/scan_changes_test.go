package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/storage"
)

func TestOnlyExplicitRescanReplacesAHeldScan(t *testing.T) {
	db := setup(t)
	ready(t, db)
	ctx := t.Context()
	now := time.Now().UnixMilli()
	db.now = func() int64 { return now }
	id, err := db.RequestScan(ctx, "movies")
	require(t, err)
	for range 4 {
		scan, err := db.Claim(ctx, Scan, "local")
		require(t, err)
		if scan == nil || scan.ID != id {
			t.Fatal("lost scan before retry limit")
		}
		_, err = db.ScheduleScan(ctx, "movies")
		require(t, err)
		require(t, db.Retry(ctx, *scan, "operation_error"))
		now += time.Minute.Milliseconds()
	}
	defaults, err := json.Marshal(Defaults())
	require(t, err)
	require(t, db.Start(ctx, testRoots, defaults))
	ready(t, db)
	automatic, err := db.ScheduleScan(ctx, "movies")
	require(t, err)
	if scan, err := db.Claim(ctx, Scan, "local"); err != nil || scan != nil || automatic != id {
		t.Fatal("automatic scan bypassed hold", err)
	}
	fresh, err := db.RequestScan(ctx, "movies")
	require(t, err)
	scan, err := db.Claim(ctx, Scan, "local")
	require(t, err)
	if scan == nil || scan.ID != fresh || fresh == id || scan.Attempts != 1 {
		t.Fatal("explicit rescan did not get a new budget")
	}
	require(t, db.CompleteScan(ctx, *scan))
	old, err := db.Job(ctx, id)
	require(t, err)
	if old.Status != "superseded" || old.Attempts != 4 || old.Reason != "operation_error" {
		t.Fatal("lost held scan history", old)
	}
	if extra, err := db.Claim(ctx, Scan, "local"); err != nil || extra != nil {
		t.Fatal("spurious extra scan", err)
	}
}

func TestScanBatchCannotUndoASettledPublication(t *testing.T) {
	for _, mode := range []string{media.Overwrite, media.Adjacent} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := makeFixture(t, mode)
			_, err := f.db.RequestScan(ctx, f.session.Task.RootID)
			require(t, err)
			scan, err := f.db.Claim(ctx, Scan, "local")
			require(t, err)
			if scan == nil {
				t.Fatal("scan missing")
			}
			item := storage.Observation{Path: f.req.Source, Identity: f.req.Identity, Bytes: int64(len(sourceBytes))}
			j, err := f.publisher.Prepare(ctx, f.req, f.output)
			require(t, err)
			if mode == media.Overwrite {
				j, err = f.publisher.Commit(ctx, j)
				require(t, err)
			} else {
				// Buffer the newly promoted adjacent output before a simulated
				// failure forces the publisher to withdraw it.
				lost := errors.New("lost acknowledgement")
				f.publisher.Save = func(ctx context.Context, j publication.Journal) error {
					if err := f.session.Save(ctx, j); err != nil {
						return err
					}
					if j.Phase == publication.Published {
						item = storage.Observation{Path: j.Destination, Identity: j.Output.Identity, Bytes: j.Output.Bytes}
						return lost
					}
					return nil
				}
				if _, err = f.publisher.Commit(ctx, j); !errors.Is(err, lost) {
					t.Fatal("missed published boundary", err)
				}
				f.reconcile(t)
			}
			require(t, f.db.Observe(ctx, *scan, []storage.Observation{item, item}))
			require(t, f.db.CompleteScan(ctx, *scan))
			var count int
			require(t, f.db.db.QueryRow("SELECT count(*) FROM files").Scan(&count))
			if count != 1 {
				t.Fatal("stale scan rediscovered an output")
			}
			if mode == media.Overwrite {
				var identity, status string
				require(t, f.db.db.QueryRow("SELECT identity,status FROM files").Scan(&identity, &status))
				if identity != j.Output.Identity || status != "replaced" {
					t.Fatal("stale scan supplanted verified identity", status)
				}
			}
			require(t, f.db.db.QueryRow("SELECT count(*) FROM scan_changes").Scan(&count))
			if count != 0 {
				t.Fatal("fences leaked beyond the scan")
			}
			require(t, f.db.db.QueryRow("SELECT count(*) FROM jobs WHERE kind='scan' AND finished_at=0").Scan(&count))
			if count != 1 {
				t.Fatal("fresh walk not coalesced", count)
			}
		})
	}
}
