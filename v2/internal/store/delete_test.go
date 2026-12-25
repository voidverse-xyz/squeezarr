package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/storage"
)

type removalFixture struct {
	*fixture
	result publication.Journal
	fileID string
}

func finishedMedia(t *testing.T, mode, retention string) *removalFixture {
	t.Helper()
	f := makeFixture(t, mode)
	f.req.Retention = retention
	if retention == publication.Retain {
		f.session.RetentionDays = 7
	}
	j, err := f.publisher.Prepare(t.Context(), f.req, f.output)
	require(t, err)
	completed, err := f.publisher.Commit(t.Context(), j)
	require(t, err)
	require(t, f.db.SetPaused(t.Context(), true))
	return &removalFixture{fixture: f, result: completed, fileID: f.session.Task.FileID}
}

func (f *removalFixture) revision(t *testing.T) int64 {
	t.Helper()
	var revision int64
	require(t, f.db.db.QueryRow("SELECT revision FROM files WHERE id=?", f.fileID).Scan(&revision))
	return revision
}

func (f *removalFixture) remover(session *RemovalSession) publication.Remover {
	return publication.Remover{Root: f.publisher.Root, Controlled: true, Save: session.Save}
}

func (f *removalFixture) preview(t *testing.T, result string) DeleteScope {
	t.Helper()
	ctx := t.Context()
	session, err := f.db.SelectRemoval(ctx, f.fileID, result, f.revision(t), "")
	require(t, err)
	plan, err := f.remover(session).Inspect(ctx, session.Plan())
	require(t, err)
	scope, err := session.Preview(ctx, plan, "/library")
	require(t, err)
	if scope.FileID != f.fileID || scope.ResultID != result || scope.Confirmation == "" || scope.ExpiresAt <= f.db.now() {
		t.Fatal("missing confirmation evidence")
	}
	return scope
}

func (f *removalFixture) authorize(t *testing.T, scope DeleteScope) *RemovalSession {
	t.Helper()
	session, err := f.db.SelectRemoval(t.Context(), scope.FileID, scope.ResultID, scope.Revision, scope.Confirmation)
	require(t, err)
	return session
}

func (f *removalFixture) selectedPath() string {
	return filepath.Join(f.publisher.Root.Path, f.result.Destination)
}

func TestRemovalOneOutputAndRediscovery(t *testing.T) {
	for _, status := range []string{"transcoded", "rejected"} {
		t.Run(status, func(t *testing.T) {
			f := finishedMedia(t, media.Adjacent, publication.Zero)
			ctx := t.Context()
			if status == "rejected" {
				_, err := f.db.db.Exec("UPDATE results SET status='rejected' WHERE id=?", f.result.ID)
				require(t, err)
			}
			scope := f.preview(t, f.result.ID)
			if len(scope.Items) != 1 || scope.Items[0].Path != "/library/sample.encoded.mkv" || scope.Items[0].Role != "output" {
				t.Fatal("incorrect output scope")
			}
			op := f.authorize(t, scope)
			_, err := f.remover(op).Remove(ctx, op.Plan())
			require(t, err)
			if _, err := os.Stat(f.selectedPath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("output not removed")
			}
			if source, err := os.ReadFile(f.source); err != nil || string(source) != sourceBytes {
				t.Fatal("source changed")
			}
			if _, err := f.db.SelectRemoval(ctx, f.fileID, f.result.ID, scope.Revision, scope.Confirmation); err == nil {
				t.Fatal("reused confirmation")
			}
			if _, err := f.db.SelectRemoval(ctx, f.fileID, f.result.ID, f.revision(t), ""); !errors.Is(err, ErrMissing) {
				t.Fatal("deleted output remained selectable", err)
			}
			var count int
			require(t, f.db.db.QueryRow("SELECT count(*) FROM result_history WHERE removed_at>0").Scan(&count))
			if count != 1 {
				t.Fatal("lost historical result")
			}
			all := f.preview(t, "")
			if len(all.Items) != 1 || all.Items[0].Role != "source" {
				t.Fatal("stale output in scope")
			}
			op = f.authorize(t, all)
			_, err = f.remover(op).Remove(ctx, op.Plan())
			require(t, err)
			totals, err := f.db.Totals(ctx)
			require(t, err)
			if totals.Counts["total"] != 0 || totals.Bytes != 0 {
				t.Fatal("removed catalog entry still counted")
			}
			// A new file at a retired pathname must get a fresh catalog identity.
			require(t, f.db.SetPaused(ctx, false))
			_, err = f.db.RequestScan(ctx, f.result.RootID)
			require(t, err)
			scan, err := f.db.Claim(ctx, Scan, "local")
			require(t, err)
			if scan == nil {
				t.Fatal("missing scan")
			}
			require(t, f.db.Observe(ctx, *scan, []storage.Observation{{Path: f.result.Source, Identity: "rediscovered", Bytes: 31}}))
			var id string
			require(t, f.db.db.QueryRow("SELECT id FROM files WHERE path=? AND removed_at=0", f.result.Source).Scan(&id))
			if id == f.fileID {
				t.Fatal("old lifecycle reused after deletion")
			}
		})
	}
}

func TestRemovalRecoveryAfterTemporaryGroupOutage(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "restore withdrawn output"
		if committed {
			name = "finish committed erasure"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := finishedMedia(t, media.Adjacent, publication.Zero)
			op := f.authorize(t, f.preview(t, f.result.ID))
			if err := op.AuthorizeRecovery(ctx); !errors.Is(err, ErrConflict) {
				t.Fatal("new confirmation acquired recovery privileges", err)
			}
			interrupted := errors.New("interrupted decision")
			remover := f.remover(op)
			remover.Save = func(ctx context.Context, j publication.RemovalJournal) error {
				if j.Phase != publication.RemovalCommitted {
					return op.Save(ctx, j)
				}
				if committed {
					require(t, op.Save(ctx, j))
				}
				return interrupted
			}
			journal, err := remover.Remove(ctx, op.Plan())
			if !errors.Is(err, interrupted) {
				t.Fatal("expected interrupted removal", err)
			}
			require(t, f.db.Close())
			f.db = openTest(t, f.dir)
			now := f.db.now()
			f.db.now = func() int64 { return now }

			// No job can serve as a trial while this group is reconciling.
			// Even after a peer outage, both health checks are mandatory.
			recoverMount := func() {
				check(t, f.db, "tv", "root_unavailable")
				check(t, f.db, "movies", "")
				check(t, f.db, "tv", "")
				if ready, err := f.db.CanReconcile(ctx, "storage"); err != nil || ready {
					t.Fatal("one health pass allowed recovery", err)
				}
				now += recoverySpacing.Milliseconds() + 1
				check(t, f.db, "movies", "")
				check(t, f.db, "tv", "")
				if ready, err := f.db.CanReconcile(ctx, "storage"); err != nil || !ready {
					t.Fatal("group did not become ready", err)
				}
			}
			recoverMount()
			stale, _, err := f.db.InterruptedRemoval(ctx, journal.ID)
			require(t, err)
			require(t, stale.AuthorizeRecovery(ctx))
			recoverMount()
			if err := stale.AuthorizeRecovery(ctx); !errors.Is(err, ErrHeld) {
				t.Fatal("old recovery epoch accepted", err)
			}

			resumed, persisted, err := f.db.InterruptedRemoval(ctx, journal.ID)
			require(t, err)
			require(t, resumed.AuthorizeRecovery(ctx))
			_, err = f.db.db.Exec("UPDATE files SET identity='changed' WHERE id=?", f.fileID)
			require(t, err)
			if err := resumed.AuthorizeRecovery(ctx); !errors.Is(err, ErrConflict) {
				t.Fatal("changed catalog identity accepted", err)
			}
			_, err = f.db.db.Exec("UPDATE files SET identity=? WHERE id=?", persisted.Plan.Original.Identity, f.fileID)
			require(t, err)
			require(t, resumed.AuthorizeRecovery(ctx))
			for _, phase := range []string{publication.RemovalMoving, publication.RemovalCommitted} {
				forbidden := persisted
				forbidden.Phase = phase
				if err := resumed.Save(ctx, forbidden); !errors.Is(err, ErrConflict) {
					t.Fatal("recovery issued a new destructive decision", err)
				}
			}
			final, err := f.remover(resumed).Reconcile(ctx, persisted)
			require(t, err)
			require(t, f.db.FinishRecovery(ctx, "storage"))
			if committed {
				if _, err := os.Stat(f.selectedPath()); !errors.Is(err, os.ErrNotExist) || final.Phase != publication.RemovalClean {
					t.Fatal("exact committed cleanup incomplete", err)
				}
			} else {
				f.expect(t, true)
				if final.Phase != publication.RemovalRolledBack {
					t.Fatal("precommit journal did not roll back")
				}
			}
			if data, err := os.ReadFile(f.source); err != nil || string(data) != sourceBytes {
				t.Fatal("source changed during output recovery")
			}
			if _, err := f.db.SelectRemoval(ctx, f.fileID, "", f.revision(t), ""); !errors.Is(err, ErrHeld) {
				t.Fatal("reconciliation cleared the trial gate for new removals", err)
			}
		})
	}
}

func TestRemovalRequiresExactScopeAndAuthority(t *testing.T) {
	f := finishedMedia(t, media.Adjacent, publication.Zero)
	ctx := t.Context()
	scope := f.preview(t, "")
	if len(scope.Items) != 2 || scope.Items[0].ResultID != f.result.ID || scope.Items[1].Role != "source" {
		t.Fatal("incomplete scope")
	}
	for _, changed := range []DeleteScope{
		{FileID: f.fileID, ResultID: f.result.ID, Revision: scope.Revision, Confirmation: scope.Confirmation},
		{FileID: f.fileID, Revision: scope.Revision + 1, Confirmation: scope.Confirmation},
		{FileID: f.fileID, Revision: scope.Revision, Confirmation: "unknown"},
		{FileID: "someone-else", Revision: scope.Revision, Confirmation: scope.Confirmation},
	} {
		if _, err := f.db.SelectRemoval(ctx, changed.FileID, changed.ResultID, changed.Revision, changed.Confirmation); err == nil {
			t.Fatal("expanded a confirmation")
		}
	}
	prior := f.authorize(t, scope)
	f.preview(t, "")
	if _, err := f.remover(prior).Remove(ctx, prior.Plan()); !errors.Is(err, ErrConflict) {
		t.Fatal("superseded preview", err)
	}
	scope = f.preview(t, "")
	prior = f.authorize(t, scope)
	require(t, f.db.SetPaused(ctx, false))
	if _, err := f.db.SelectRemoval(ctx, f.fileID, "", scope.Revision, ""); !errors.Is(err, ErrHeld) {
		t.Fatal(err)
	}
	require(t, f.db.SetPaused(ctx, true))
	if _, err := f.remover(prior).Remove(ctx, prior.Plan()); !errors.Is(err, ErrConflict) {
		t.Fatal("pause cycle did not fence token", err)
	}
	scope = f.preview(t, "")
	f.db.now = func() int64 { return scope.ExpiresAt + time.Minute.Milliseconds() }
	if _, err := f.db.SelectRemoval(ctx, f.fileID, "", scope.Revision, scope.Confirmation); !errors.Is(err, ErrConflict) {
		t.Fatal("expired token accepted", err)
	}
	var count int
	require(t, f.db.db.QueryRow("SELECT count(*) FROM removals").Scan(&count))
	if count != 0 {
		t.Fatal("unconfirmed request wrote a removal journal")
	}
	f.expect(t, true)
}

func TestRemovalRefusesUnprovenOrAmbiguousHistory(t *testing.T) {
	for _, tc := range []struct{ name, sql string }{
		{"inactive artifact", "UPDATE artifacts SET released_at=1"},
		{"wrong owner", "UPDATE artifacts SET role='unknown'"},
		{"wrong identity", "UPDATE artifacts SET identity='other'"},
		{"tampered publication", "UPDATE publications SET journal_hash='other'"},
		{"needs review", "UPDATE publications SET needs_review=1"},
		{"unsettled", "UPDATE publications SET settled_at=0"},
		{"reversed", "UPDATE results SET reversed_at=1"},
		{"prior removal", "UPDATE results SET removed_at=1"},
		{"legacy", "UPDATE files SET identity='legacy-unverified:other'"},
		{"storage hold", "UPDATE roots SET held_reason='unavailable'"},
		{"sibling recovering", "UPDATE roots SET trial=1 WHERE id='tv'"},
		{"undeclared missing copy", "UPDATE artifacts SET released_at=1; UPDATE results SET removed_at=1"},
		{"unrecognized output", "UPDATE results SET status='unknown'"},
		{"pending probe", `INSERT INTO jobs(id,kind,root_id,file_id,generation,created_at)
   SELECT 'pending','probe',root_id,id,generation,1 FROM files`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := finishedMedia(t, media.Adjacent, publication.Zero)
			_, err := f.db.db.Exec(tc.sql)
			require(t, err)
			for _, result := range []string{"", f.result.ID} {
				if _, err := f.db.SelectRemoval(t.Context(), f.fileID, result, f.revision(t), ""); err == nil {
					t.Fatal("ambiguous record authorized")
				}
			}
			if out, err := os.ReadFile(f.selectedPath()); err != nil || string(out) != encodedBytes {
				t.Fatal("output changed")
			}
		})
	}
	for _, retention := range []string{publication.Zero, publication.Retain} {
		f := finishedMedia(t, media.Overwrite, retention)
		if _, err := f.db.SelectRemoval(t.Context(), f.fileID, f.result.ID, f.revision(t), ""); err == nil {
			t.Fatal("overwrite selected as adjacent")
		}
		if retention == publication.Retain {
			if _, err := f.db.SelectRemoval(t.Context(), f.fileID, "", f.revision(t), ""); !errors.Is(err, ErrPending) {
				t.Fatal("backup ignored", err)
			}
		}
	}
}

func TestRemovalDatabaseRecovery(t *testing.T) {
	for _, phase := range []string{publication.RemovalMoving, publication.RemovalCommitted, publication.RemovalErasing, publication.RemovalClean} {
		for _, after := range []bool{false, true} {
			label := phase + "/before"
			if after {
				label = phase + "/after"
			}
			t.Run(label, func(t *testing.T) {
				f := finishedMedia(t, media.Adjacent, publication.Zero)
				ctx := t.Context()
				scope := f.preview(t, "")
				session := f.authorize(t, scope)
				remover := f.remover(session)
				fail := errors.New("lost acknowledgment")
				remover.Save = func(ctx context.Context, j publication.RemovalJournal) error {
					selected := j.Phase == phase && (phase != publication.RemovalMoving || j.Index == 1)
					if selected && !after {
						return fail
					}
					if err := session.Save(ctx, j); err != nil {
						return err
					}
					if selected {
						return fail
					}
					return nil
				}
				if _, err := remover.Remove(ctx, session.Plan()); !errors.Is(err, fail) {
					t.Fatal(err)
				}
				require(t, f.db.Close())
				f.db = openTest(t, f.dir)
				for _, r := range testRoots {
					check(t, f.db, r.ID, "")
				}
				ids, err := f.db.PendingRemovals(ctx, "storage", "")
				require(t, err)
				if len(ids) > 0 {
					if err := f.db.SetPaused(ctx, false); err == nil {
						t.Fatal("resumed before recovery")
					}
					resumed, j, err := f.db.InterruptedRemoval(ctx, ids[0])
					require(t, err)
					_, err = f.remover(resumed).Reconcile(ctx, j)
					require(t, err)
					require(t, f.db.FinishRecovery(ctx, "storage"))
				}
				ids, err = f.db.PendingRemovals(ctx, "storage", "")
				require(t, err)
				if len(ids) != 0 {
					t.Fatal("unresolved removal")
				}
				committed := phase == publication.RemovalClean || phase == publication.RemovalErasing || (phase == publication.RemovalCommitted && after)
				if committed {
					for _, name := range []string{f.source, f.selectedPath()} {
						if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
							t.Fatal("committed file remained")
						}
					}
				} else {
					f.expect(t, true)
					f.preview(t, "") // refreshed ctime proofs permit a new, independent preview
					prior, err := f.db.Publication(ctx, f.result.ID)
					require(t, err)
					var current string
					require(t, f.db.db.QueryRow("SELECT identity FROM files WHERE id=?", f.fileID).Scan(&current))
					if prior.Journal.Original.Identity != current {
						t.Fatal("lost eligibility after a restored move")
					}
				}
			})
		}
	}
}

func TestRemovalTimelyConfirmationAndLongVerification(t *testing.T) {
	for _, elapsed := range []time.Duration{confirmationTTL + time.Minute, removalRecheckLimit + time.Millisecond} {
		t.Run(elapsed.String(), func(t *testing.T) {
			f := finishedMedia(t, media.Adjacent, publication.Zero)
			now := f.db.now()
			f.db.now = func() int64 { return now }
			scope := f.preview(t, "")
			op := f.authorize(t, scope)
			now += elapsed.Milliseconds()
			if _, err := f.db.SelectRemoval(t.Context(), scope.FileID, "", scope.Revision, scope.Confirmation); !errors.Is(err, ErrConflict) {
				t.Fatal("late confirmation accepted")
			}
			_, err := f.remover(op).Remove(t.Context(), op.Plan())
			if elapsed > removalRecheckLimit {
				if !errors.Is(err, ErrConflict) {
					t.Fatal("unbounded confirmation", err)
				}
				f.expect(t, true)
			} else {
				require(t, err)
			}
		})
	}
}
