package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

func (s *Store) FileAction(ctx context.Context, id string, revision int64, action string) error {
	items := []Selection{{ID: id, Revision: revision}}
	sources, err := s.RequeueSources(ctx, items)
	if err != nil {
		return err
	}
	outcomes, err := s.Batch(ctx, items, action, map[string]int64{id: sources[id].Epoch})
	if err != nil {
		return err
	}
	return outcomes[0]
}

func seed(t *testing.T, db *Store, n int) {
	t.Helper()
	ctx := t.Context()
	settings, err := json.Marshal(Defaults())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Start(ctx, testRoots, settings); err != nil {
		t.Fatal(err)
	}
	ready(t, db)
	if _, err := db.RequestScan(ctx, "movies"); err != nil {
		t.Fatal(err)
	}
	scan, err := db.Claim(ctx, Scan, "local")
	if err != nil || scan == nil {
		t.Fatal(scan, err)
	}
	batch := make([]storage.Observation, 0, n)
	for i := range n {
		batch = append(batch, storage.Observation{Path: fmt.Sprintf("clip%03d.mkv", i), Identity: "first", Bytes: int64(i%3) + 1})
	}
	for range 2 {
		if err := db.Observe(ctx, *scan, batch); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CompleteScan(ctx, *scan); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsReconsiderOnlyEligibleFiles(t *testing.T) {
	db := setup(t)
	seed(t, db, 3)
	ctx := t.Context()
	for range 2 {
		probe, err := db.Claim(ctx, Probe, "local")
		if err != nil || probe == nil {
			t.Fatal(err)
		}
		if err := db.CompleteProbe(ctx, *probe, media.Facts{}, 1, nil, "no_profile_match"); err != nil {
			t.Fatal(err)
		}
	}
	running, _ := db.Claim(ctx, Probe, "local")
	if running == nil {
		t.Fatal("third probe missing")
	}
	if err := db.FileAction(ctx, running.FileID, 1, "stop"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteProbe(ctx, *running, media.Facts{}, 1, nil, "no_profile_match"); !errors.Is(err, ErrStale) {
		t.Fatal("stale owner")
	}
	v := Defaults()
	v.Interval = 0
	v.Profiles[0].Enabled = false
	saved, err := db.SaveSettings(ctx, v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.SaveSettings(ctx, v); !errors.Is(err, ErrConflict) {
		t.Fatal("accepted stale settings")
	}
	if _, err = db.SaveSettings(ctx, saved); err != nil {
		t.Fatal(err)
	}
	page, err := db.Files(ctx, Filter{Status: "stopped"})
	if err != nil || page.Total != 1 || page.Items[0].ID != running.FileID {
		t.Fatal(page, err)
	}
	jobs, err := db.Jobs(ctx, Filter{Status: "pending"})
	if err != nil || jobs.Total != 2 {
		t.Fatalf("expected two pending probes: %+v %v", jobs, err)
	}
	if err := db.FileAction(ctx, running.FileID, 1, "requeue"); !errors.Is(err, ErrConflict) {
		t.Fatal("stale requeue")
	}
	if err := db.FileAction(ctx, running.FileID, page.Items[0].Revision, "requeue"); err != nil {
		t.Fatal(err)
	}
}

func TestPagesUseStableTieBreakers(t *testing.T) {
	db := setup(t)
	db.now = func() int64 { return 1234 }
	seed(t, db, 105)
	for _, sort := range []string{"newest", "oldest", "size", "name"} {
		f := Filter{Limit: 10, Sort: sort}
		seen := map[string]bool{}
		for {
			page, err := db.Files(t.Context(), f)
			if err != nil || page.Total != 105 {
				t.Fatal(err, page.Total)
			}
			for _, item := range page.Items {
				if seen[item.ID] {
					t.Fatalf("%s duplicate %s", sort, item.ID)
				}
				seen[item.ID] = true
			}
			if page.Next == "" {
				break
			}
			f.Cursor = page.Next
		}
		if len(seen) != 105 {
			t.Fatalf("%s has %d files", sort, len(seen))
		}
		f.Status = "ignored"
		if _, err := db.Files(t.Context(), f); !errors.Is(err, ErrFilter) {
			t.Fatal("cross-filter cursor")
		}
	}
	page, err := db.Jobs(t.Context(), Filter{Limit: 200})
	if err != nil || page.Total != 106 {
		t.Fatal("duplicate jobs", page.Total, err)
	}
}
