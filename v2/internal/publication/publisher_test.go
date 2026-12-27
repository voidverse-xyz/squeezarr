package publication

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

const originalData = "synthetic original"
const encodedData = "encoded"

type fixture struct {
	t         *testing.T
	publisher Publisher
	request   Request
	encoded   *os.File
	durable   Journal
	phases    []string
	before    func(Journal) error
	after     func(Journal) error
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := config.Root{ID: "test-root", Path: t.TempDir(), Marker: "synthetic"}
	f := &fixture{t: t}
	f.publisher = Publisher{Root: root, Controlled: true, Save: f.save}
	f.request = Request{
		Source:    "library/movie.mkv",
		Plan:      media.Plan{OutputMode: media.Overwrite, Extension: "mkv", Format: "matroska"},
		Retention: Retain,
	}
	if err := os.Mkdir(f.path("library"), 0700); err != nil {
		t.Fatal(err)
	}
	f.write(storage.MarkerName, root.Marker)
	f.write(f.request.Source, originalData)
	f.write("worker", encodedData)

	r, err := storage.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	source, err := r.Source(f.request.Source, "")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	info, err := storage.Inspect(source)
	if err != nil {
		t.Fatal(err)
	}
	f.request.Identity = info.Identity
	f.request.SourceDigest, err = Digest(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}

	f.encoded, err = os.Open(f.path("worker"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.encoded.Close() })
	f.request.OutputDigest, err = Digest(t.Context(), f.encoded)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) path(name string) string { return filepath.Join(f.publisher.Root.Path, name) }

func (f *fixture) write(name, value string) {
	f.t.Helper()
	if err := os.WriteFile(f.path(name), []byte(value), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) check(name, value string) {
	f.t.Helper()
	got, err := os.ReadFile(f.path(name))
	if err != nil || string(got) != value {
		f.t.Fatalf("%s got %q %v, want %q", name, got, err, value)
	}
}

func (f *fixture) missing(name string) {
	f.t.Helper()
	if _, err := os.Lstat(f.path(name)); !errors.Is(err, os.ErrNotExist) {
		f.t.Fatalf("unexpected %s: %v", name, err)
	}
}

// Save serializes the complete record. Deliberately distinguish failure
// before durable write from a lost acknowledgment after successful write.
func (f *fixture) save(ctx context.Context, j Journal) error {
	if f.before != nil {
		if err := f.before(j); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(j)
	if err != nil {
		return err
	}
	var saved Journal
	if err := json.Unmarshal(encoded, &saved); err != nil {
		return err
	}
	if saved != j {
		f.t.Fatal("journal lost information")
	}
	f.durable = saved
	f.phases = append(f.phases, j.Phase)
	if f.after != nil {
		return f.after(j)
	}
	return nil
}

func (f *fixture) stage() Journal {
	f.t.Helper()
	j, err := f.publisher.Prepare(f.t.Context(), f.request, f.encoded)
	if err != nil {
		f.t.Fatal(err)
	}
	if j.Phase != Staged || j != f.durable {
		f.t.Fatal("missing durable stage")
	}
	return j
}

func (f *fixture) complete() Journal {
	f.t.Helper()
	j, err := f.publisher.Commit(f.t.Context(), f.stage())
	if err != nil {
		f.t.Fatal(err)
	}
	if j.Phase != Clean || j != f.durable {
		f.t.Fatal("missing durable cleanup")
	}
	return j
}

func (f *fixture) adjacent() {
	f.request.Plan.OutputMode = media.Adjacent
	f.request.Plan.Suffix = ".hevc"
}

func TestStagingAndIndependentVerification(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	if _, err := f.encoded.Seek(3, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	f.before = func(j Journal) error {
		if j.Phase == Reserved {
			f.missing(j.Stage)
		}
		return nil
	}
	j := f.stage()
	if offset, err := f.encoded.Seek(0, io.SeekCurrent); err != nil || offset != 3 {
		t.Fatal("worker offset changed")
	}
	f.write("worker", "stale writer")
	copy, err := f.publisher.OpenStage(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	info, err := copy.Stat()
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("stage is not private")
	}
	if _, err := copy.Write([]byte("bad")); err == nil {
		t.Fatal("verified copy writable")
	}
	contents, err := io.ReadAll(copy)
	if err != nil || string(contents) != encodedData {
		t.Fatal("worker modified the monitor copy")
	}
	if err := copy.Close(); err != nil {
		t.Fatal(err)
	}
	f.check(j.Source, originalData)
	if _, err := f.publisher.Abort(ctx, j); err != nil {
		t.Fatal(err)
	}
	f.missing(j.Stage)
	f.check(j.Source, originalData)
	f.check("worker", "stale writer")
	if !slices.Equal(f.phases, []string{Reserved, Staged, RemovingStage, RolledBack}) {
		t.Fatal(f.phases)
	}
}

func TestRetainThenReverse(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	j := f.complete()
	f.check(j.Source, encodedData)
	f.check(j.Backup, originalData)
	f.missing(j.Stage)
	want := []string{Reserved, Staged, Claimed, MovingOriginal, BackedUp, Promoting, Published, Committed, Clean}
	if !slices.Equal(f.phases, want) {
		t.Fatal(f.phases)
	}
	reversed, err := f.publisher.Reverse(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	if reversed.Reverses != j.ID || reversed.ID == j.ID || reversed.Phase != Clean ||
		reversed.Output.Stable != j.Original.Stable || reversed.Original.Stable != j.Output.Stable {
		t.Fatal("reversal did not preserve the original identities")
	}
	f.check(j.Source, originalData)
	f.check(reversed.Backup, encodedData)
	f.missing(j.Backup)
	if _, err := f.publisher.Reverse(ctx, j); err == nil {
		t.Fatal("repeated a stale reversal")
	}
}

func TestZeroRetentionAfterCommit(t *testing.T) {
	f := newFixture(t)
	f.request.Retention = Zero
	f.before = func(j Journal) error {
		switch j.Phase {
		case Committed, RemovingBackup:
			f.check(j.Backup, originalData)
			f.check(j.Source, encodedData)
		case Clean:
			f.missing(j.Backup)
		}
		return nil
	}
	j := f.complete()
	f.check(j.Source, encodedData)
	f.missing(j.Backup)
	if _, err := f.publisher.Reverse(t.Context(), j); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestAdjacentAllocatesNewNumbersAndPreservesOccupiedFiles(t *testing.T) {
	f := newFixture(t)
	f.adjacent()
	f.publisher.Controlled = false
	f.write("library/movie.hevc.mkv", "existing")
	if err := os.Symlink(f.path("worker"), f.path("library/movie.hevc.1.mkv")); err != nil {
		t.Fatal(err)
	}
	j := f.stage()
	if j.Destination != "library/movie.hevc.2.mkv" {
		t.Fatal(j.Destination)
	}
	f.write(j.Destination, "collision")
	completed, err := f.publisher.Commit(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	if completed.Destination != "library/movie.hevc.3.mkv" || completed.Backup != "" {
		t.Fatal(completed)
	}
	f.check("library/movie.hevc.mkv", "existing")
	f.check(j.Source, originalData)
	f.check(j.Destination, "collision")
	f.check(completed.Destination, encodedData)
	f.check("worker", encodedData)
}

func TestHomeLANStageMustMatchTheAssignedAttempt(t *testing.T) {
	for _, scenario := range []string{"wrong-lease", "wrong-size", "wrong-digest", "mutated", "abort", "commit"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			lease := "worker-attempt"
			stage := storage.RenderPath(f.request.Source, lease)
			f.write(stage, encodedData)
			before, err := os.Stat(f.path(stage))
			if err != nil {
				t.Fatal(err)
			}
			size := before.Size()
			switch scenario {
			case "wrong-lease":
				lease = "new-attempt"
			case "wrong-size":
				size++
			case "wrong-digest":
				f.request.OutputDigest = f.request.SourceDigest
			}
			j, err := f.publisher.Adopt(ctx, f.request, lease, size)
			if scenario == "wrong-lease" || scenario == "wrong-size" || scenario == "wrong-digest" {
				if err == nil || len(f.phases) != 0 {
					t.Fatal("untrusted stage accepted")
				}
				f.check(stage, encodedData)
				f.check(f.request.Source, originalData)
				return
			}
			if err != nil || j.Stage != stage || j.Phase != Staged || !slices.Equal(f.phases, []string{Staged}) {
				t.Fatal("stage not journaled", err)
			}
			f.check(f.request.Source, originalData)
			switch scenario {
			case "mutated":
				f.write(stage, "changed")
				if _, err := f.publisher.Commit(ctx, j); !errors.Is(err, ErrChanged) {
					t.Fatal("changed result accepted", err)
				}
				f.check(j.Source, originalData)
			case "abort":
				if _, err := f.publisher.Abort(ctx, j); err != nil {
					t.Fatal(err)
				}
				f.check(j.Source, originalData)
				f.missing(stage)
			case "commit":
				if _, err := f.publisher.Commit(ctx, j); err != nil {
					t.Fatal(err)
				}
				after, err := os.Stat(f.path(j.Destination))
				if err != nil || !os.SameFile(before, after) {
					t.Fatal("monitor recopied the render", err)
				}
				f.check(j.Backup, originalData)
				f.check(j.Destination, encodedData)
				f.missing(stage)
			}
		})
	}
}
