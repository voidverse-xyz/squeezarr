package storage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/config"
)

func TestAvailableBytes(t *testing.T) {
	for _, tc := range []struct {
		name string
		stat unix.Statfs_t
		want int64
		err  error
	}{
		{"full", unix.Statfs_t{Bsize: 4096, Blocks: 1}, 0, nil},
		{"reserved", unix.Statfs_t{Bsize: 4096, Blocks: 1024, Bfree: 50, Bavail: 42}, 42 * 4096, nil},
		{"petabytes", unix.Statfs_t{Bsize: 4096, Blocks: 1 << 40, Bavail: 1 << 40}, 4 << 50, nil},
		{"oversize", unix.Statfs_t{Bsize: 4096, Blocks: 1 << 52, Bavail: 1 << 51}, math.MaxInt64, nil},
		{"invalid block", unix.Statfs_t{Bsize: 0, Blocks: 1, Bavail: 1}, 0, unix.EIO},
		{"wrapped quota", unix.Statfs_t{Bsize: 4096, Blocks: 1024, Bavail: math.MaxUint64}, 0, unix.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := AvailableBytes(tc.stat)
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("available=%d err=%v", got, err)
			}
		})
	}
}

func enrolledRoot(t *testing.T) (*Root, config.Root) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "library")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	marker, err := Enroll(dir)
	if err != nil {
		t.Fatal(err)
	}
	configured := config.Root{Path: dir, Marker: marker}
	root, err := Open(configured)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root, configured
}

func TestScanChecksLiveRoot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		want   error
		marker bool
	}{
		{"detached", ErrUnenrolled, false},
		{"replaced with copied marker", ErrRootChanged, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root := enrolledRoot(t)
			if err := os.WriteFile(filepath.Join(root.Path, "video.mkv"), []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			visits := 0
			err := r.Walk(t.Context(), []string{"mkv"}, func(Observation) error {
				visits++
				if err := os.Rename(root.Path, root.Path+".offline"); err != nil {
					return err
				}
				if err := os.Mkdir(root.Path, 0700); err != nil {
					return err
				}
				if tc.marker {
					return os.WriteFile(filepath.Join(root.Path, MarkerName), []byte(root.Marker), 0600)
				}
				return nil
			})
			if visits != 1 || !errors.Is(err, tc.want) {
				t.Fatalf("visits=%d err=%v", visits, err)
			}
			// A second walk using the old descriptor must fail before a visit.
			err = r.Walk(t.Context(), []string{"mkv"}, func(Observation) error { visits++; return nil })
			if visits != 1 || !errors.Is(err, tc.want) {
				t.Fatalf("stale root reused: visits=%d err=%v", visits, err)
			}
		})
	}
}

func TestReadOnlyScanUsesHeldPathsAndPreservesIdentity(t *testing.T) {
	r, root := enrolledRoot(t)
	dir := filepath.Join(root.Path, "show", "season")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(root.Path, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(dir, "pipe.mkv"), 0600); err != nil {
		t.Fatal(err)
	}
	// Cross the directory read batch boundary and check the identity format
	// against the earlier on-disk representation used by pending jobs.
	expected := make(map[string]string)
	for i := range 132 {
		name := fmt.Sprintf("episode-%d.mkv", i)
		absolute := filepath.Join(dir, name)
		if err := os.WriteFile(absolute, []byte("sample"), 0400); err != nil {
			t.Fatal(err)
		}
		var st unix.Stat_t
		if err := unix.Stat(absolute, &st); err != nil {
			t.Fatal(err)
		}
		expected[filepath.Join("show", "season", name)] = fmt.Sprintf("%d/%d/%d/%d/%d/%d/%d",
			st.Dev, st.Ino, st.Size, st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec)
	}
	if err := r.Walk(t.Context(), []string{"mkv"}, func(o Observation) error {
		if o.Identity == "" || expected[o.Path] != o.Identity || o.Bytes != 6 {
			t.Fatalf("unexpected observation: %v", o)
		}
		delete(expected, o.Path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(expected) != 0 {
		t.Fatalf("missing %d entries", len(expected))
	}
}

func TestStorageDiagnostics(t *testing.T) {
	for err, reason := range map[error]string{
		ErrRootChanged:           "sentinel_changed",
		ErrUnenrolled:            "sentinel_missing",
		unix.ETIMEDOUT:           "storage_timeout",
		context.DeadlineExceeded: "storage_timeout",
		unix.ELOOP:               "invalid_media_path",
		unix.EXDEV:               "invalid_media_path",
		unix.EROFS:               "read_only_storage",
	} {
		if got := Reason(fmt.Errorf("scan: %w", err)); got != reason {
			t.Errorf("%v: got %q, want %q", err, got, reason)
		}
	}
}

func TestEnrollmentAndReadBoundaries(t *testing.T) {
	dir := t.TempDir()
	root := config.Root{Path: dir, Marker: "synthetic"}
	if _, err := Open(root); !errors.Is(err, ErrUnenrolled) {
		t.Fatalf("missing sentinel: %v", err)
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(MarkerName, "wrong")
	if _, err := Open(root); !errors.Is(err, ErrWrongMarker) {
		t.Fatalf("wrong sentinel: %v", err)
	}
	write(MarkerName, "synthetic\n")
	write("test.MKV", "first")
	write(".test.transcodetmp.abc.mkv", "scratch")
	write(".test.transcodebak.abc.mkv", "backup")
	write(".squeezarr-test.mkv", "reserved")
	if err := os.Symlink(filepath.Join(dir, "test.MKV"), filepath.Join(dir, "alias.mkv")); err != nil {
		t.Fatal(err)
	}
	r, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, name := range []string{"../file.mkv", "/other", "alias.mkv", "a/../test.MKV", MarkerName} {
		if f, err := r.Source(name, ""); err == nil {
			f.Close()
			t.Errorf("opened %q", name)
		}
	}
	var seen []Observation
	if err := r.Walk(context.Background(), []string{"mkv"}, func(o Observation) error { seen = append(seen, o); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].Path != "test.MKV" {
		t.Fatal(seen)
	}
	write("test.MKV", "changed")
	if _, err := r.Source(seen[0].Path, seen[0].Identity); !errors.Is(err, ErrChanged) {
		t.Fatal("lost source identity")
	}
}
