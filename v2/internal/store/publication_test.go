package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/storage"
)

const sourceBytes = "original video with extra bytes"
const encodedBytes = "smaller video"

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	db        *Store
	dir       string
	source    string
	output    *os.File
	req       publication.Request
	publisher publication.Publisher
	session   *PublicationSession
}

func makeFixture(t *testing.T, mode string) *fixture {
	t.Helper()
	ctx := t.Context()
	root := testRoots[0]
	root.Path = t.TempDir()
	dir := t.TempDir()
	db := openTest(t, dir)
	f := &fixture{db: db, dir: dir, source: filepath.Join(root.Path, "sample.mkv")}
	t.Cleanup(func() { f.db.Close() })
	ready(t, db)
	require(t, os.WriteFile(filepath.Join(root.Path, storage.MarkerName), []byte(root.Marker), 0600))
	require(t, os.WriteFile(f.source, []byte(sourceBytes), 0600))
	input, err := os.Open(f.source)
	require(t, err)
	info, err := storage.Inspect(input)
	require(t, err)
	require(t, input.Close())
	info.Path = "sample.mkv"
	output := filepath.Join(t.TempDir(), "encoded")
	require(t, os.WriteFile(output, []byte(encodedBytes), 0600))
	f.output, err = os.Open(output)
	require(t, err)
	t.Cleanup(func() { f.output.Close() })
	plan := media.Plan{ProfileID: "profile", Extension: "mkv", OutputMode: mode}
	if mode == media.Adjacent {
		plan.Suffix = ".encoded"
	}
	f.req = publication.Request{
		Source: info.Path, Identity: info.Identity, SourceDigest: fingerprint(sourceBytes), OutputDigest: fingerprint(encodedBytes),
		Plan: plan, Retention: publication.Zero,
	}
	_, err = db.RequestScan(ctx, root.ID)
	require(t, err)
	scan, err := db.Claim(ctx, Scan, "local")
	require(t, err)
	require(t, db.Observe(ctx, *scan, []storage.Observation{info}))
	require(t, db.CompleteScan(ctx, *scan))
	probe, err := db.Claim(ctx, Probe, "local")
	require(t, err)
	require(t, db.CompleteProbe(ctx, *probe, media.Facts{DurationMS: 8000}, 1, []Candidate{{Plan: plan}}, ""))
	task, err := db.Claim(ctx, Transcode, "local")
	require(t, err)
	f.session = &PublicationSession{Store: db, Task: *task, Verified: &media.Facts{Bytes: int64(len(encodedBytes)), Digest: f.req.OutputDigest}}
	f.publisher = publication.Publisher{Root: root, Controlled: true, Save: f.session.Save}
	return f
}

func (f *fixture) restart(t *testing.T) {
	t.Helper()
	require(t, f.db.Close())
	f.db = openTest(t, f.dir)
	ready(t, f.db)
}

func (f *fixture) reconcile(t *testing.T) {
	t.Helper()
	records, err := f.db.Recovery(t.Context(), "storage", "")
	require(t, err)
	for _, r := range records {
		if owner, err := f.db.Claim(t.Context(), Transcode, "another"); err != nil || owner != nil {
			t.Fatal("reclaimed during recovery", err)
		}
		session := PublicationSession{Store: f.db, Task: r.Task, Previous: r.Journal.Phase}
		f.publisher.Save = session.Save
		_, err = f.publisher.Reconcile(t.Context(), r.Journal)
		require(t, err)
	}
	records, err = f.db.Recovery(t.Context(), "storage", "")
	require(t, err)
	if len(records) > 0 {
		t.Fatal("unsettled work", records)
	}
}

func (f *fixture) expect(t *testing.T, committed bool) {
	t.Helper()
	current, err := os.ReadFile(f.source)
	require(t, err)
	want := sourceBytes
	if committed && f.req.Plan.OutputMode == media.Overwrite {
		want = encodedBytes
	}
	if string(current) != want {
		t.Fatal("wrong copy in source position", string(current))
	}
	details, err := f.db.Details(t.Context(), f.session.Task.FileID)
	require(t, err)
	if committed {
		if len(details.Results) != 1 || details.Jobs[0].Status != "succeeded" {
			t.Fatal("missing committed result", details)
		}
		output, err := os.ReadFile(filepath.Join(f.publisher.Root.Path, details.Results[0].Path))
		require(t, err)
		if string(output) != encodedBytes {
			t.Fatal("wrong output")
		}
	} else if len(details.Results) != 0 {
		t.Fatal("uncommitted result published")
	}
}

func TestJournalDatabaseRestart(t *testing.T) {
	// Interrupt immediately before and immediately after persisting each
	// boundary. Both leave the publisher without an acknowledgement.
	for _, mode := range []string{media.Adjacent, media.Overwrite} {
		phases := []string{publication.Reserved, publication.Staged, publication.Claimed, publication.Promoting, publication.Published, publication.Committed, publication.Clean}
		if mode == media.Overwrite {
			phases = append(phases, publication.MovingOriginal, publication.BackedUp, publication.RemovingBackup)
		}
		for _, phase := range phases {
			for _, persisted := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/persisted=%v", mode, phase, persisted), func(t *testing.T) {
					ctx := t.Context()
					f := makeFixture(t, mode)
					interruption := errors.New("simulated interruption")
					committed := false
					f.publisher.Save = func(ctx context.Context, j publication.Journal) error {
						if phase == j.Phase && !persisted {
							return interruption
						}
						if err := f.session.Save(ctx, j); err != nil {
							return err
						}
						if j.Phase == publication.Committed {
							committed = true
						}
						if phase == j.Phase {
							return interruption
						}
						return nil
					}
					j, err := f.publisher.Prepare(ctx, f.req, f.output)
					if err == nil {
						_, err = f.publisher.Commit(ctx, j)
					}
					if !errors.Is(err, interruption) {
						t.Fatal("target boundary not reached", err)
					}
					f.restart(t)
					// Losing the stage's identity between copy and Staged is ambiguous.
					// No automatic cleanup or publication is allowed for those bytes.
					if phase == publication.Staged && !persisted {
						records, err := f.db.Recovery(ctx, "storage", "")
						require(t, err)
						if len(records) != 1 {
							t.Fatal(records)
						}
						_, err = f.publisher.Reconcile(ctx, records[0].Journal)
						if !errors.Is(err, publication.ErrConflict) {
							t.Fatal("missing proof accepted", err)
						}
						if _, err := os.Stat(filepath.Join(f.publisher.Root.Path, j.Stage)); err != nil {
							t.Fatal(err)
						}
					} else {
						f.reconcile(t)
						f.restart(t)
						f.reconcile(t)
					}
					f.expect(t, committed)
				})
			}
		}
	}
}

func TestGateRejectsLateStopAndFencesStorageHold(t *testing.T) {
	ctx := t.Context()
	f := makeFixture(t, media.Overwrite)
	j, err := f.publisher.Prepare(ctx, f.req, f.output)
	require(t, err)
	details, err := f.db.Details(ctx, f.session.Task.FileID)
	require(t, err)
	f.publisher.Save = func(ctx context.Context, j publication.Journal) error {
		if err := f.session.Save(ctx, j); err != nil {
			return err
		}
		if j.Phase == publication.BackedUp {
			if err := f.db.FileAction(ctx, details.File.ID, details.File.Revision, "stop"); !errors.Is(err, ErrPending) {
				t.Fatalf("stop after claim: %v", err)
			}
			check(t, f.db, "tv", "root_unavailable")
		}
		return nil
	}
	_, err = f.publisher.Commit(ctx, j)
	if !errors.Is(err, ErrHeld) {
		t.Fatal("hold did not fence promotion", err)
	}
	f.restart(t)
	f.reconcile(t)
	f.expect(t, false)
}

func TestRejectMismatchedJournal(t *testing.T) {
	ctx := t.Context()
	f := makeFixture(t, media.Overwrite)
	j, err := f.publisher.Prepare(ctx, f.req, f.output)
	require(t, err)
	j.Source = "another.mkv"
	raw, err := json.Marshal(j)
	require(t, err)
	_, err = f.db.db.Exec("UPDATE publications SET journal=?,journal_hash=?", string(raw), fingerprint(string(raw)))
	require(t, err)
	if _, err = f.db.Recovery(ctx, "storage", ""); !errors.Is(err, ErrConflict) {
		t.Fatal("accepted mismatched source", err)
	}
}

func TestExpiryRemovesOnlyProvenOriginal(t *testing.T) {
	ctx := t.Context()
	f := makeFixture(t, media.Overwrite)
	f.req.Retention = publication.Retain
	f.session.RetentionDays = 2
	j, err := f.publisher.Prepare(ctx, f.req, f.output)
	require(t, err)
	j, err = f.publisher.Commit(ctx, j)
	require(t, err)
	if due, err := f.db.DueBackup(ctx); err != nil || due != nil {
		t.Fatal("premature expiry", err)
	}
	later := time.Now().Add(49 * time.Hour).UnixMilli()
	f.db.now = func() int64 { return later }
	due, err := f.db.DueBackup(ctx)
	require(t, err)
	if due == nil || due.Journal.ID != j.ID {
		t.Fatal("did not find retained backup")
	}
	_, err = f.publisher.Expire(ctx, due.Journal)
	require(t, err)
	if _, err := os.Stat(filepath.Join(f.publisher.Root.Path, j.Backup)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("backup not expired")
	}
	if due, err := f.db.DueBackup(ctx); err != nil || due != nil {
		t.Fatal("duplicate expiry", err)
	}
	f.expect(t, true)
}
