package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/storage"
)

// All spool objects are single, randomly assigned names in a directory held
// open by descriptor. Neither endpoint accepts a result path from the other.
func directory(path string) (*os.File, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, ErrStorage
	}
	return os.NewFile(uintptr(fd), path), nil
}

func readOnly(f *os.File) bool {
	var st unix.Statfs_t
	return unix.Fstatfs(int(f.Fd()), &st) == nil && st.Flags&unix.ST_RDONLY != 0
}

func available(dir *os.File) (int64, error) {
	var st unix.Statfs_t
	if unix.Fstatfs(int(dir.Fd()), &st) != nil {
		return 0, ErrStorage
	}
	free, err := storage.AvailableBytes(st)
	if err != nil {
		return 0, ErrStorage
	}
	return free, nil
}

func openObject(dir *os.File, id string, create bool) (*os.File, error) {
	if !randomID.MatchString(id) {
		return nil, ErrProtocol
	}
	name := "scratch-" + id
	how := unix.OpenHow{Flags: unix.O_CLOEXEC | unix.O_NONBLOCK,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV}
	if create {
		how.Flags |= unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL
		how.Mode = 0600
	}
	fd, err := unix.Openat2(int(dir.Fd()), name, &how)
	if err != nil {
		return nil, ErrStorage
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		unix.Close(fd)
		return nil, ErrStorage
	}
	return os.NewFile(uintptr(fd), name), nil
}

// The worker keeps a read handle on exactly the inode it created until
// receipt. Never unlink a path if it now refers to a replacement object.
type scratch struct {
	dir    *os.File
	reader *os.File
	writer *os.File
}

func createScratch(dir *os.File, id string) (*scratch, error) {
	w, err := openObject(dir, id, true)
	if err != nil {
		return nil, err
	}
	r, err := openObject(dir, id, false)
	if err != nil {
		w.Close()
		return nil, err
	}
	a, errA := w.Stat()
	b, errB := r.Stat()
	if errA != nil || errB != nil || !os.SameFile(a, b) {
		r.Close()
		w.Close()
		return nil, ErrStorage
	}
	return &scratch{dir: dir, reader: r, writer: w}, nil
}

func (s *scratch) seal() error {
	if s.writer.Chmod(0400) != nil || s.writer.Sync() != nil {
		return ErrStorage
	}
	err := s.writer.Close()
	s.writer = nil
	if err != nil || s.dir.Sync() != nil {
		return ErrStorage
	}
	return nil
}

func (s *scratch) remove() error {
	defer s.reader.Close()
	if s.writer != nil {
		s.writer.Close()
	}

	fd := int(s.dir.Fd())
	var original, current unix.Stat_t
	name := s.reader.Name()
	if unix.Fstat(int(s.reader.Fd()), &original) != nil || unix.Fstatat(fd, name, &current, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		current.Ino != original.Ino || current.Dev != original.Dev || current.Nlink != 1 ||
		unix.Unlinkat(fd, name, 0) != nil || s.dir.Sync() != nil {
		return ErrCleanup
	}
	return nil
}

func (p *Pool) openOutput(workerID, id string, size int64) (*os.File, error) {
	if !identifier.MatchString(workerID) {
		return nil, ErrProtocol
	}
	dir, err := directory(filepath.Join(p.cfg.SpoolDir, workerID))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if !p.isReadOnly(dir) {
		return nil, ErrStorage
	}
	f, err := openObject(dir, id, false)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || info.Size() != size || info.Mode().Perm()&0222 != 0 {
		f.Close()
		return nil, ErrStorage
	}
	return f, nil
}

// Verify enrollment by actually reading the marker on each host. Only a
// challenge-bound digest of its value is transmitted.
func markerProof(root config.Root, nonce string, mountAllowed func(*os.File) bool) (string, error) {
	if mountAllowed != nil {
		dir, err := directory(root.Path)
		if err != nil {
			return "", err
		}
		defer dir.Close()
		if !mountAllowed(dir) {
			return "", ErrStorage
		}
	}
	enrolled, err := storage.Open(root)
	if err != nil {
		return "", ErrStorage
	}
	enrolled.Close()
	return hashBytes([]byte(root.ID + "\x00" + nonce + "\x00" + root.Marker)), nil
}

func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Hash only the observed size and recheck the inode afterwards. ReadAt keeps
// the caller's descriptor position unchanged and bounds a concurrently growing
// input. A progress sample is emitted at most once per second.
func hashFile(ctx context.Context, f *os.File, notify func(int64)) (string, int64, error) {
	return copyDigest(ctx, f, io.Discard, notify)
}

func copyDigest(ctx context.Context, f *os.File, dst io.Writer, notify func(int64)) (string, int64, error) {
	before, err := storage.Inspect(f)
	if err != nil || before.Bytes <= 0 {
		return "", 0, ErrStorage
	}
	h := sha256.New()
	reader := io.NewSectionReader(f, 0, before.Bytes)
	var n int64
	last := time.Now()
	buffer := make([]byte, 256<<10)
	for n < before.Bytes {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		read, err := reader.Read(buffer)
		if read > 0 {
			if nw, err := dst.Write(buffer[:read]); err != nil || nw != read {
				return "", 0, ErrStorage
			}
			h.Write(buffer[:read])
			n += int64(read)
		}
		if err != nil && !(errors.Is(err, io.EOF) && n == before.Bytes) {
			return "", 0, ErrStorage
		}
		if notify != nil && time.Since(last) >= time.Second {
			last = time.Now()
			notify(n)
		}
	}
	after, err := storage.Inspect(f)
	if err != nil || after.Identity != before.Identity {
		return "", 0, ErrSource
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
