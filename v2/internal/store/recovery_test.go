package store

import (
	"errors"
	"testing"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
)

func TestRestartAdmissionIsFencedByAffectedGroupOnly(t *testing.T) {
	f := makeFixture(t, media.Overwrite)
	ctx := t.Context()
	j, err := f.publisher.Prepare(ctx, f.req, f.output)
	require(t, err)
	if j.Phase != publication.Staged {
		t.Fatal(j.Phase)
	}
	f.restart(t)
	groups, err := f.db.RecoveryGroups(ctx)
	require(t, err)
	if len(groups) != 1 || groups[0] != "storage" {
		t.Fatal(groups)
	}
	if ready, err := f.db.CanReconcile(ctx, "storage"); !ready || err != nil {
		t.Fatal("missing fresh health evidence", err)
	}
	if err := f.db.FinishRecovery(ctx, "storage"); !errors.Is(err, ErrPending) {
		t.Fatal("released unsettled group", err)
	}
	for _, root := range []string{"movies", "tv", "independent"} {
		_, err := f.db.RequestScan(ctx, root)
		require(t, err)
	}
	task, err := f.db.Claim(ctx, Scan, "local")
	require(t, err)
	if task == nil || task.RootID != "independent" {
		t.Fatal("independent root was blocked", task)
	}
	require(t, f.db.CompleteScan(ctx, *task))
	if task, err := f.db.Claim(ctx, Scan, "local"); err != nil || task != nil {
		t.Fatal("admitted a scan during recovery", task, err)
	}
	f.reconcile(t)
	require(t, f.db.FinishRecovery(ctx, "storage"))
	if _, err := f.db.Epoch(ctx, "tv"); err != nil {
		t.Fatal("group not released", err)
	}
	f.expect(t, false)
}

func TestOfflinePublicationNeedsHealthAndReconciliation(t *testing.T) {
	ctx := t.Context()
	f := makeFixture(t, media.Overwrite)
	j, err := f.publisher.Prepare(ctx, f.req, f.output)
	require(t, err)
	now := f.db.now()
	f.db.now = func() int64 { return now }
	p, err := f.db.Publication(ctx, j.ID)
	require(t, err)
	require(t, f.db.DeferPublication(ctx, p))
	require(t, f.db.Suspend(ctx, f.session.Task, "publication_recovery"))
	for _, root := range []string{"movies", "tv"} {
		check(t, f.db, root, "")
	}
	if ok, err := f.db.CanReconcile(ctx, "storage"); err != nil || ok {
		t.Fatal("accepted one sample", err)
	}
	now += 11000
	for _, root := range []string{"movies", "tv"} {
		check(t, f.db, root, "")
	}
	if ok, err := f.db.CanReconcile(ctx, "storage"); err != nil || !ok {
		t.Fatal("did not permit repair", err)
	}
	if _, err := f.db.Epoch(ctx, "movies"); !errors.Is(err, ErrHeld) {
		t.Fatal("admitted before repair", err)
	}
	if _, err := f.db.Epoch(ctx, "independent"); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	require(t, f.db.FinishRecovery(ctx, "storage"))
	if _, err := f.db.Epoch(ctx, "movies"); err != nil {
		t.Fatal(err)
	}
	f.expect(t, false)
}
