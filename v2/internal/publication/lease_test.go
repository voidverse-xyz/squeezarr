package publication

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Publication requires the local kernel to exclude existing writers and
// signal conflicting opens for the duration of a checked move.
func TestLinuxReadLeaseAndNoReplace(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := os.WriteFile(a, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	selected, err := os.Open(a)
	if err != nil {
		t.Fatal(err)
	}
	defer selected.Close()
	writer, err := os.OpenFile(a, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unix.FcntlInt(selected.Fd(), unix.F_SETLEASE, unix.F_RDLCK); !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("writer lease %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.FcntlInt(selected.Fd(), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
		t.Fatal(err)
	}
	if err := unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_NOREPLACE); err != nil {
		t.Fatal(err)
	}
	if lease, err := unix.FcntlInt(selected.Fd(), unix.F_GETLEASE, 0); err != nil || lease != unix.F_RDLCK {
		t.Fatalf("lease after rename %d %v", lease, err)
	}
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
}
