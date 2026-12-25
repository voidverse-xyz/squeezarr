package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"squeezarr/v2/internal/config"
)

var testRoots = []config.Root{
	{ID: "movies", Group: "storage", Marker: "one"},
	{ID: "tv", Group: "storage", Marker: "two"},
	{ID: "independent", Group: "elsewhere", Marker: "three"},
}

func openTest(t *testing.T, dir string) *Store {
	t.Helper()
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := json.Marshal(Defaults())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Start(t.Context(), testRoots, defaults); err != nil {
		db.Close()
		t.Fatal(err)
	}
	return db
}

func setup(t *testing.T) *Store {
	t.Helper()
	db := openTest(t, t.TempDir())
	t.Cleanup(func() { db.Close() })
	return db
}

func check(t *testing.T, db *Store, id, reason string) {
	t.Helper()
	ctx := t.Context()
	c, err := db.BeginCheck(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishCheck(ctx, c, 42, reason); err != nil {
		t.Fatal(err)
	}
}
func TestHoldRequiresFreshEvidence(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db := openTest(t, dir)
	if _, err := Open(ctx, dir); !errors.Is(err, ErrBusy) {
		t.Fatal("second writer accepted")
	}
	if paused, err := db.Paused(ctx); err != nil || !paused {
		t.Fatal("fresh monitor must be paused")
	}
	old, _ := db.BeginCheck(ctx, "movies")
	check(t, db, "tv", "root_unavailable")
	if err := db.FinishCheck(ctx, old, 1, ""); !errors.Is(err, ErrStale) {
		t.Fatalf("stale success accepted: %v", err)
	}
	check(t, db, "movies", "")
	db.Close()

	db = openTest(t, dir)
	defer db.Close()
	now := time.Now()
	db.now = func() int64 { return now.UnixMilli() }
	states, err := db.Roots(ctx, testRoots)
	if err != nil || states[0].Status != "held" || states[1].Status != "held" || states[2].Status != "unchecked" {
		t.Fatalf("restart: %+v %v", states, err)
	}
	check(t, db, "movies", "")
	check(t, db, "movies", "")
	states, _ = db.Roots(ctx, testRoots)
	if states[0].Status != "recovering" || states[0].Reason != "root_unavailable" {
		t.Fatalf("duplicate success: %+v", states)
	}
	now = now.Add(11 * time.Second)
	check(t, db, "movies", "")
	states, _ = db.Roots(ctx, testRoots)
	if states[0].Reason != "storage_group_held" {
		t.Fatalf("peer health ignored: %+v", states)
	}
}

func TestUnknownMigrationDoesNotStart(t *testing.T) {
	dir := t.TempDir()
	db := openTest(t, dir)
	if _, err := db.db.Exec("UPDATE migrations SET digest='changed'"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(t.Context(), dir); err == nil {
		t.Fatal("schema drift accepted")
	}
}
