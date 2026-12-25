// Package storage resolves media relative to an explicitly enrolled directory.
// Every operation anchors its lookup to an open directory, including during scans.
package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/config"
)

const MarkerName = ".squeezarr-root"

var (
	ErrUnenrolled  = errors.New("sentinel_missing")
	ErrWrongMarker = errors.New("sentinel_changed")
	ErrChanged     = errors.New("source_changed")
	ErrInvalid     = errors.New("invalid_media_path")
)

func Reason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrUnenrolled):
		return "sentinel_missing"
	case errors.Is(err, ErrWrongMarker):
		return "sentinel_changed"
	case errors.Is(err, ErrChanged):
		return "source_changed"
	case errors.Is(err, os.ErrNotExist):
		return "source_unavailable"
	case errors.Is(err, os.ErrPermission):
		return "permission_denied"
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		return "insufficient_space"
	case errors.Is(err, unix.EROFS):
		return "read_only_storage"
	case errors.Is(err, ErrInvalid):
		return "invalid_media_path"
	default:
		return "root_unavailable"
	}
}

type Root struct {
	dir        *os.File
	enrollment config.Root
}

func Open(root config.Root) (*Root, error) {
	// Never provision a missing directory or a new sentinel at startup. This
	// distinguishes an unmounted share from an intentionally empty library.
	if root.Marker == "" {
		return nil, ErrUnenrolled
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, root.Path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, err
	}
	r := &Root{dir: os.NewFile(uintptr(fd), root.Path), enrollment: root}
	if err = r.checkMarker(); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func (r *Root) Close() error { return r.dir.Close() }

func (r *Root) checkMarker() error {
	f, err := r.open(MarkerName, false)
	if errors.Is(err, os.ErrNotExist) {
		return ErrUnenrolled
	}
	if err != nil {
		return err
	}
	defer f.Close()
	value, err := io.ReadAll(io.LimitReader(f, 132))
	if err != nil {
		return err
	}
	if len(value) > 130 || strings.TrimSpace(string(value)) != r.enrollment.Marker {
		return ErrWrongMarker
	}
	return nil
}

// Directory returns a held parent for descriptor-relative publication.
// The caller is responsible for closing it.
func (r *Root) Directory(relative string) (*os.File, error) { return r.open(relative, true) }

func (r *Root) Available() (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(r.dir.Fd()), &stat); err != nil {
		return 0, err
	}
	return AvailableBytes(stat)
}

// AvailableBytes uses blocks available to the non-root process. Reject
// inconsistent counters before clamping oversized filesystems, so a wrapped
// negative quota can never pass a write preflight as unlimited space.
func AvailableBytes(stat unix.Statfs_t) (int64, error) {
	if stat.Bsize <= 0 || stat.Bavail > stat.Blocks {
		return 0, unix.EIO
	}
	if stat.Bavail > uint64(math.MaxInt64/stat.Bsize) {
		return math.MaxInt64, nil
	}
	return int64(stat.Bavail) * stat.Bsize, nil
}

func (r *Root) open(path string, directory bool) (*os.File, error) {
	if !filepath.IsLocal(path) || path != filepath.Clean(path) || !utf8.ValidString(path) {
		return nil, ErrInvalid
	}
	flags := uint64(unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK)
	if directory {
		flags |= unix.O_DIRECTORY
	}
	fd, err := unix.Openat2(int(r.dir.Fd()), path, &unix.OpenHow{
		Flags:   flags,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !directory && !info.Mode().IsRegular() {
		f.Close()
		return nil, ErrInvalid
	}
	return f, nil
}

type Observation struct {
	Path     string
	Identity string
	Bytes    int64
}

func Inspect(f *os.File) (Observation, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return Observation{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return Observation{}, ErrInvalid
	}
	// Identity is meaningful only on this monitor. A worker on another mount
	// must compare content instead of reusing these device and inode values.
	id := fmt.Sprintf("%d/%d/%d/%d/%d/%d/%d", st.Dev, st.Ino, st.Size, st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec)
	return Observation{Path: f.Name(), Identity: id, Bytes: st.Size}, nil
}

func (r *Root) Source(path, identity string) (*os.File, error) {
	if Reserved(path) {
		return nil, ErrInvalid
	}
	f, err := r.open(path, false)
	if err != nil {
		return nil, err
	}
	info, err := Inspect(f)
	if err != nil || (identity != "" && info.Identity != identity) {
		f.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrChanged
	}
	return f, nil
}

// Exclude v1 scratch/backup names and the private v2 namespace even when
// catalog recovery is incomplete. Adjacent outputs are also excluded in SQL.
func Reserved(path string) bool {
	for _, part := range strings.Split(strings.ToLower(path), "/") {
		if strings.HasPrefix(part, ".squeezarr") || strings.Contains(part, ".transcodetmp.") || strings.Contains(part, ".transcodebak.") {
			return true
		}
	}
	return false
}

func (r *Root) Walk(ctx context.Context, extensions []string, visit func(Observation) error) error {
	allowed := make(map[string]bool, len(extensions))
	for _, ext := range extensions {
		allowed[ext] = true
	}
	var walk func(string, int) error
	walk = func(path string, depth int) error {
		if depth > 128 {
			return ErrInvalid
		}
		dir, err := r.open(path, true)
		if err != nil {
			return err
		}
		defer dir.Close()
		for {
			entries, readErr := dir.ReadDir(128)
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				if entry.Type()&os.ModeSymlink != 0 || Reserved(entry.Name()) {
					continue
				}
				child := filepath.Join(path, entry.Name())
				if entry.IsDir() {
					if err := walk(child, depth+1); err != nil {
						return err
					}
					continue
				}
				if !entry.Type().IsRegular() || !allowed[strings.TrimPrefix(strings.ToLower(filepath.Ext(child)), ".")] {
					continue
				}
				f, err := r.Source(child, "")
				if err != nil {
					return err
				}
				observed, err := Inspect(f)
				f.Close()
				if err != nil {
					return err
				}
				if err := visit(observed); err != nil {
					return err
				}
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			if readErr != nil {
				return readErr
			}
		}
	}
	if err := walk(".", 0); err != nil {
		return err
	}
	return r.checkMarker()
}
