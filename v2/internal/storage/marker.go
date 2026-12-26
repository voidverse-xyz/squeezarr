package storage

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	MarkerName = ".squeezarr-root"
	maxMarker  = 128
)

// Resolve every component in the kernel. In particular, never clean a path
// containing ".." before checking whether the preceding component is a link.
func openRootDirectory(path string) (*os.File, error) {
	path = strings.TrimRight(path, "/")
	if !filepath.IsAbs(path) || path != filepath.Clean(path) {
		return nil, ErrInvalid
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// ReadMarker discovers an existing enrollment without granting write access.
// A missing marker or directory can be tested with errors.Is(err, os.ErrNotExist).
func ReadMarker(dir string) (string, error) {
	f, err := openRootDirectory(dir)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return readMarker(f)
}

func readMarker(dir *os.File) (string, error) {
	fd, err := unix.Openat2(int(dir.Fd()), MarkerName, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NOCTTY,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(fd), MarkerName)
	defer f.Close()
	stat, err := refreshStat(f, unix.STATX_TYPE|unix.STATX_NLINK|unix.STATX_SIZE)
	if err != nil {
		return "", err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 || stat.Size < 1 || stat.Size > maxMarker+2 {
		return "", ErrWrongMarker
	}
	// Support one optional LF or CRLF. Bound the read independently of the
	// reported size in case a share serves stale attributes or a file grows.
	raw, err := io.ReadAll(io.LimitReader(f, maxMarker+3))
	if err != nil {
		return "", err
	}
	value := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if uint64(len(raw)) != stat.Size || len(value) > maxMarker || !utf8.ValidString(value) || strings.ContainsAny(value, "\r\n\x00") {
		return "", ErrWrongMarker
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", ErrWrongMarker
	}
	return value, nil
}

// Enroll is an explicit maintenance operation. Never call it during startup,
// discovery or recovery. The operator must verify the intended mount first.
// An existing name always wins. On ambiguous failure leave the name in place
// for inspection rather than unlinking a potential replacement.
func Enroll(dir string) (string, error) {
	parent, err := openRootDirectory(dir)
	if err != nil {
		return "", err
	}
	defer parent.Close()
	fd, err := unix.Openat2(int(parent.Fd()), MarkerName, &unix.OpenHow{
		Flags:   unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Mode:    0600,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return "", err
	}
	value := rand.Text()
	f := os.NewFile(uintptr(fd), MarkerName)
	if _, err = f.WriteString(value + "\n"); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	// Some network clients cannot flush a directory. The file flush above
	// and the fresh path read below are mandatory even on those clients.
	if err := parent.Sync(); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EOPNOTSUPP) {
		return "", err
	}
	current, err := ReadMarker(dir)
	if err != nil {
		return "", err
	}
	if current != value {
		return "", ErrWrongMarker
	}
	return value, nil
}
