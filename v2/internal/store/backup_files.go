package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func checkedDirectory(dir string) (string, error) {
	if dir == "" {
		return "", ErrConflict
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil || resolved != absolute {
		return "", errors.New("directory must exist without symlinks")
	}
	info, err := os.Stat(absolute)
	if err != nil || !info.IsDir() {
		return "", ErrConflict
	}
	return absolute, nil
}

// Prepare both files on the same local filesystem. A crash before the
// no-replace rename leaves only a private, hidden work directory. A monitor
// opening the requested destination cannot see a partial restore.
func publishDirectory(ctx context.Context, destination string, prepare func(string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if destination == "" {
		return ErrConflict
	}
	out, err := filepath.Abs(destination)
	if err != nil {
		return err
	}
	parent, err := checkedDirectory(filepath.Dir(out))
	if err != nil {
		return err
	}
	if _, err := os.Lstat(out); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	staging, err := os.MkdirTemp(parent, ".squeezarr-maintenance-")
	if err != nil {
		return err
	}
	stage, err := os.Open(staging)
	if err != nil {
		return err
	}
	defer stage.Close()
	published := false
	defer func() {
		if published {
			return
		}
		// Only discard files created by this operation. Leave unknown
		// entries and any replacement directory for operator review.
		for _, name := range []string{restoreMarker, "manifest.json", dbName, snapshotName, snapshotName + "-journal", snapshotName + "-wal", snapshotName + "-shm"} {
			unix.Unlinkat(int(stage.Fd()), name, 0)
		}
		if sameDirectory(stage) {
			os.Remove(stage.Name())
		}
	}()
	if err := prepare(staging); err != nil {
		return err
	}
	if !sameDirectory(stage) {
		return ErrConflict
	}
	if err := stage.Sync(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, staging, unix.AT_FDCWD, out, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	published = true
	return syncDirectory(parent)
}

func sameDirectory(dir *os.File) bool {
	held, err := dir.Stat()
	if err != nil {
		return false
	}
	current, err := os.Lstat(dir.Name())
	return err == nil && current.IsDir() && os.SameFile(held, current)
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func regularFile(path string) bool {
	var st unix.Stat_t
	return unix.Lstat(path, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink == 1
}

func openRegular(path string) (*os.File, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		unix.Close(fd)
		return nil, ErrConflict
	}
	return os.NewFile(uintptr(fd), path), nil
}

func hasSidecars(path string) (bool, error) {
	found := false
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		name := path + suffix
		if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return false, err
		}
		if !regularFile(name) {
			return false, ErrConflict
		}
		found = true
	}
	return found, nil
}

func standalone(path string) error {
	found, err := hasSidecars(path)
	if err != nil {
		return err
	}
	if found {
		return errors.New("snapshot has unverified SQLite sidecars")
	}
	return nil
}

func readManifest(path string) (Manifest, error) {
	f, err := openRegular(path)
	if err != nil {
		return Manifest{}, err
	}
	defer f.Close()
	const limit = 4096
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if len(raw) > limit || json.Unmarshal(raw, &m) != nil || m.Schema < 1 || m.Bytes <= 0 || len(m.Digest) != sha256.Size*2 || m.CreatedAt <= 0 {
		return Manifest{}, errors.New("invalid snapshot manifest")
	}
	// Only accept the exact manifest format this version writes. Reject
	// duplicate, aliased or unrecognized fields.
	encoded, err := json.Marshal(m)
	if err != nil || !bytes.Equal(encoded, bytes.TrimSpace(raw)) {
		return Manifest{}, errors.New("unexpected snapshot manifest format")
	}
	return m, nil
}

func writeManifest(dir, filename string, m Manifest) error {
	f, err := os.OpenFile(filepath.Join(dir, filename), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(m)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return syncDirectory(dir)
}

type backupReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r backupReader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buf)
}

func fileDigest(path string) (string, int64, error) {
	return hashFile(context.Background(), path)
}

func hashFile(ctx context.Context, path string) (string, int64, error) {
	src, err := openRegular(path)
	if err != nil {
		return "", 0, err
	}
	defer src.Close()
	digest := sha256.New()
	n, err := io.Copy(digest, backupReader{ctx, src})
	return hex.EncodeToString(digest.Sum(nil)), n, err
}

func restoreFile(ctx context.Context, source, target string, m Manifest) error {
	if err := standalone(source); err != nil {
		return err
	}
	src, err := openRegular(source)
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil || info.Size() != m.Bytes {
		return errors.New("snapshot size mismatch")
	}
	dst, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	digest := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, digest), backupReader{ctx, io.LimitReader(src, m.Bytes)})
	if err = errors.Join(err, dst.Sync(), dst.Close()); err != nil {
		return err
	}
	after, err := os.Lstat(source)
	if err != nil || !os.SameFile(info, after) || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return errors.New("snapshot changed during restore")
	}
	if n != m.Bytes || hex.EncodeToString(digest.Sum(nil)) != m.Digest {
		return errors.New("snapshot manifest mismatch")
	}
	return standalone(source)
}
