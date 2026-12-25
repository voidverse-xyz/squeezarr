package publication

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

func TestRequestBoundaries(t *testing.T) {
	for _, tc := range []struct {
		label  string
		change func(*fixture)
	}{
		{"no retention policy", func(f *fixture) { f.request.Retention = "" }},
		{"missing source digest", func(f *fixture) { f.request.SourceDigest = "" }},
		{"missing output digest", func(f *fixture) { f.request.OutputDigest = "" }},
		{"not controlled", func(f *fixture) { f.publisher.Controlled = false }},
		{"absolute source", func(f *fixture) { f.request.Source = "/untrusted" }},
		{"reserved name", func(f *fixture) { f.request.Source = ".squeezarr-data" }},
		{"parent escape", func(f *fixture) { f.request.Source = "library/../worker" }},
		{"different overwrite extension", func(f *fixture) { f.request.Plan.Extension = "mp4" }},
		{"adjacent equals source", func(f *fixture) { f.request.Plan.OutputMode = media.Adjacent }},
		{"illegal suffix", func(f *fixture) { f.adjacent(); f.request.Plan.Suffix = "/outside" }},
	} {
		t.Run(tc.label, func(t *testing.T) {
			f := newFixture(t)
			tc.change(f)
			if _, err := f.publisher.Prepare(t.Context(), f.request, f.encoded); err == nil {
				t.Fatal("request accepted")
			}
			if len(f.phases) != 0 {
				t.Fatal("reserved an unsafe operation")
			}
			f.check("library/movie.mkv", originalData)
		})
	}
}

func TestJournalNameChecksAndMountEpoch(t *testing.T) {
	f := newFixture(t)
	current := f.stage()
	for _, mutate := range []func(*Journal){
		func(j *Journal) { j.ID = "../other" },
		func(j *Journal) { j.RootID = "other" },
		func(j *Journal) { j.Stage = "library/worker" },
		func(j *Journal) { j.Stage = j.Source },
		func(j *Journal) { j.Backup = j.Stage },
		func(j *Journal) { j.Destination = "library/unselected" },
		func(j *Journal) { j.Reverses = j.ID },
		func(j *Journal) { j.Retention = "" },
		func(j *Journal) { j.Expired = true },
		func(j *Journal) { j.Output.Stable = "" },
	} {
		changed := current
		mutate(&changed)
		if _, err := f.publisher.Abort(t.Context(), changed); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid journal accepted: %v", err)
		}
	}
	changed := current
	changed.DirectoryID = "different device or container mount ID"
	if _, err := f.publisher.Reconcile(t.Context(), changed); !errors.Is(err, ErrMountChanged) || !errors.Is(err, ErrConflict) {
		t.Fatalf("expected an explicit mount hold, got %v", err)
	}
	f.check(current.Source, originalData)
	f.check(current.Stage, encodedData)
}

func TestLiveDirectoryRejectsMountChange(t *testing.T) {
	f := newFixture(t)
	j := f.stage()
	d, err := openDirectory(f.publisher.Root, "library")
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if err := d.fresh(); err != nil || d.id != j.DirectoryID {
		t.Fatal("unchanged directory rejected", err)
	}
	d.mount++
	if err := d.fresh(); !errors.Is(err, ErrMountChanged) {
		t.Fatal("live mount change accepted", err)
	}
	f.check(j.Source, originalData)
	f.check(j.Stage, encodedData)
}

func TestStaleMetadataCannotHideChangedBytes(t *testing.T) {
	f := newFixture(t)
	info, err := os.Stat(f.path(f.request.Source))
	if err != nil {
		t.Fatal(err)
	}
	f.write(f.request.Source, strings.Repeat("z", len(originalData)))
	if err := os.Chtimes(f.path(f.request.Source), time.Now(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	updated, err := os.Open(f.path(f.request.Source))
	if err != nil {
		t.Fatal(err)
	}
	defer updated.Close()
	now, err := storage.Inspect(updated)
	if err != nil {
		t.Fatal(err)
	}
	// Even a caller presenting current size and timestamps cannot substitute
	// different content for a hash captured before the encode.
	f.request.Identity = now.Identity
	if _, err := f.publisher.Prepare(t.Context(), f.request, f.encoded); !errors.Is(err, ErrChanged) {
		t.Fatal(err)
	}
	if len(f.phases) != 0 {
		t.Fatal("staged despite source mismatch")
	}
}

func TestHeldAndCompetingWriters(t *testing.T) {
	f := newFixture(t)
	j := f.stage()
	owner, err := os.OpenFile(f.path(j.Source), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.publisher.Commit(t.Context(), j); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	f.after = func(saved Journal) error {
		if saved.Phase == MovingOriginal {
			writer, err := os.OpenFile(f.path(j.Source), os.O_WRONLY|unix.O_NONBLOCK, 0)
			if err == nil {
				writer.Close()
				t.Fatal("writer bypassed read lease")
			}
			if !errors.Is(err, unix.EWOULDBLOCK) {
				t.Fatal(err)
			}
		}
		return nil
	}
	if _, err := f.publisher.Commit(t.Context(), j); !errors.Is(err, ErrBusy) {
		t.Fatalf("break notification: %v", err)
	}
	f.check(j.Source, originalData)
	f.check(j.Stage, encodedData)
	f.missing(j.Backup)
}

func TestChangedParentOrEnrollmentBlocksMove(t *testing.T) {
	for _, operation := range []string{"parent", "marker"} {
		t.Run(operation, func(t *testing.T) {
			f := newFixture(t)
			j := f.stage()
			f.after = func(saved Journal) error {
				if saved.Phase != MovingOriginal {
					return nil
				}
				if operation == "marker" {
					f.write(storage.MarkerName, "replacement")
					return nil
				}
				if err := os.Rename(f.path("library"), f.path("detached")); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(f.path("library"), 0700); err != nil {
					t.Fatal(err)
				}
				f.write(j.Source, "unrelated")
				return nil
			}
			_, err := f.publisher.Commit(t.Context(), j)
			if operation == "marker" {
				if !errors.Is(err, storage.ErrWrongMarker) {
					t.Fatal(err)
				}
				f.check(j.Source, originalData)
			} else {
				if !errors.Is(err, ErrMountChanged) {
					t.Fatal(err)
				}
				f.check(j.Source, "unrelated")
				f.check("detached/movie.mkv", originalData)
			}
		})
	}
}

func TestNameReboundImmediatelyBeforeMutation(t *testing.T) {
	for _, phase := range []string{MovingOriginal, Promoting, RemovingBackup, RemovingStage} {
		t.Run(phase, func(t *testing.T) {
			f := newFixture(t)
			f.request.Retention = Zero
			j := f.stage()
			var name, expected string
			f.after = func(saved Journal) error {
				if saved.Phase != phase {
					return nil
				}
				name, expected = j.Stage, encodedData
				switch phase {
				case MovingOriginal:
					name, expected = j.Source, originalData
				case RemovingBackup:
					name, expected = j.Backup, originalData
				}
				if err := os.Rename(f.path(name), f.path("preserved")); err != nil {
					t.Fatal(err)
				}
				f.write(name, "unrelated")
				return nil
			}
			var err error
			if phase == RemovingStage {
				_, err = f.publisher.Abort(t.Context(), j)
			} else {
				_, err = f.publisher.Commit(t.Context(), j)
			}
			if err == nil {
				t.Fatal("changed name accepted")
			}
			f.check(name, "unrelated")
			f.check("preserved", expected)
			if _, err := f.publisher.Reconcile(t.Context(), f.durable); err == nil {
				t.Fatal("unrecognized copy was not held")
			}
			f.check(name, "unrelated")
			f.check("preserved", expected)
		})
	}
}

func TestOccupiedDestinationIsNeverClobbered(t *testing.T) {
	f := newFixture(t)
	j := f.stage()
	f.after = func(saved Journal) error {
		if saved.Phase == Promoting {
			f.write(j.Destination, "another writer")
		}
		return nil
	}
	if _, err := f.publisher.Commit(t.Context(), j); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := f.publisher.Reconcile(t.Context(), f.durable); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	f.check(j.Destination, "another writer")
	f.check(j.Backup, originalData)
	f.check(j.Stage, encodedData)
}

func TestLinksCannotAliasPrivateData(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			j := f.stage()
			if kind == "hardlink" {
				if err := os.Link(f.path(j.Stage), f.path("alias")); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(f.path(j.Stage)); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(f.path("worker"), f.path(j.Stage)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.publisher.Commit(t.Context(), j); err == nil {
				t.Fatal("published an aliased stage")
			}
			if _, err := f.publisher.Abort(t.Context(), j); err == nil {
				t.Fatal("removed an aliased stage")
			}
			f.check(j.Source, originalData)
			f.check(j.Stage, encodedData)
			f.check("worker", encodedData)
		})
	}
}

func TestCancellationAndDirectoryOwnership(t *testing.T) {
	f := newFixture(t)
	j := f.stage()
	d, err := f.publisher.lock(j)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.publisher.Commit(t.Context(), j); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	d.close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.publisher.Commit(ctx, j); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if f.durable.Phase != Staged {
		t.Fatal(f.phases)
	}
	f.check(j.Source, originalData)
}
