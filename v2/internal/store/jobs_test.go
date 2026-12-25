package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"
)

func ready(t *testing.T, db *Store) {
	t.Helper()
	for _, r := range testRoots {
		check(t, db, r.ID, "")
	}
	if err := db.SetPaused(t.Context(), false); err != nil {
		t.Fatal(err)
	}
}

func TestSimultaneousScansAndLatePause(t *testing.T) {
	db := setup(t)
	ctx := t.Context()
	ready(t, db)
	run := func() string {
		ids := make(chan string, 40)
		var group sync.WaitGroup
		for range 40 {
			group.Go(func() {
				id, err := db.RequestScan(ctx, "movies")
				if err != nil {
					t.Error(err)
				}
				ids <- id
			})
		}
		group.Wait()
		close(ids)
		unique := map[string]bool{}
		for id := range ids {
			unique[id] = true
		}
		if len(unique) != 1 {
			t.Fatal("duplicate scan", unique)
		}
		for id := range unique {
			return id
		}
		return ""
	}
	first := run()
	scan, err := db.Claim(ctx, Scan, "local")
	if err != nil || scan == nil || scan.ID != first {
		t.Fatal(scan, err)
	}
	if err := db.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(db.Authorize(ctx, *scan), ErrPaused) {
		t.Fatal("late pause bypassed")
	}
	if err := db.Current(ctx, *scan); err != nil {
		t.Fatal("pause interrupted running task", err)
	}
	run()
	if err := db.CompleteScan(ctx, *scan); err != nil {
		t.Fatal(err)
	}
	if next, err := db.Claim(ctx, Scan, "local"); err != nil || next != nil {
		t.Fatal("pause ignored")
	}
	if err := db.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	next, err := db.Claim(ctx, Scan, "local")
	if err != nil || next == nil || next.ID == first {
		t.Fatal("missing follow-up", err)
	}
	if !errors.Is(db.CompleteScan(ctx, *scan), ErrStale) {
		t.Fatal("old result accepted")
	}
	if err := db.CompleteScan(ctx, *next); err != nil {
		t.Fatal(err)
	}
	if next, err := db.Claim(ctx, Scan, "local"); err != nil || next != nil {
		t.Fatal("more than one follow-up")
	}
}

func TestUnavailableStorageContainsBurst(t *testing.T) {
	for _, n := range []int{129, 10000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			db := setup(t)
			ctx := t.Context()
			ready(t, db)
			_, err := db.db.Exec(`WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n<?)
    INSERT INTO files(id,path,root_id,bytes,added_at,status,identity)
     SELECT 'f'||n,'clip'||n||'.mkv',CASE WHEN n%2=0 THEN 'movies' ELSE 'tv' END,1,1,'queued','identity' FROM numbers`, n)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.db.Exec(`INSERT INTO jobs(id,root_id,file_id,generation,kind,created_at,profile_revision)
    SELECT 'j'||id,root_id,id,1,'transcode',1,1 FROM files`)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.RequestScan(ctx, "independent"); err != nil {
				t.Fatal(err)
			}
			first, err := db.Claim(ctx, Transcode, "one")
			if err != nil || first == nil {
				t.Fatal("initial claim", err)
			}
			if err := db.Suspend(ctx, *first, "source_unavailable"); err != nil {
				t.Fatal(err)
			}
			if !errors.Is(db.Authorize(ctx, *first), ErrStale) {
				t.Fatal("revoked work offered")
			}
			if next, err := db.Claim(ctx, Transcode, "one"); err != nil || next != nil {
				t.Fatal("burst not stopped", err)
			}
			var failures, attempts, total int
			err = db.db.QueryRow("SELECT sum(status='failed'),sum(attempts),count(*) FROM jobs WHERE kind='transcode'").Scan(&failures, &attempts, &total)
			if err != nil || attempts != 1 || failures != 0 || total != n {
				t.Fatalf("failures=%d attempts=%d total=%d error=%v", failures, attempts, total, err)
			}
			var failedFiles int
			if err := db.db.QueryRow("SELECT count(*) FROM files WHERE status='failed'").Scan(&failedFiles); err != nil || failedFiles != 0 {
				t.Fatal("media failure during outage")
			}
			other, err := db.Claim(ctx, Scan, "one")
			if err != nil || other == nil || other.RootID != "independent" {
				t.Fatal("healthy group blocked", err)
			}
		})
	}
}
