package storage

import (
	"context"
	"errors"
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
