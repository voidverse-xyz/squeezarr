package remote

import (
	"context"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/storage"
)

func writableMount(file *os.File) bool {
	var fs unix.Statfs_t
	return unix.Fstatfs(int(file.Fd()), &fs) == nil && fs.Flags&unix.ST_RDONLY == 0
}

func privateDirectory(dir *os.File) bool {
	var st unix.Stat_t
	return unix.Fstat(int(dir.Fd()), &st) == nil && st.Uid == uint32(os.Geteuid()) && st.Mode&0022 == 0 && writableMount(dir)
}

// Only the monitor publishes or removes a library entry. A failed transfer
// leaves an excluded private file whose name cannot be reused by a retry.
func copyRender(ctx context.Context, root *storage.Root, o offer, rendered *os.File, progress func(int64)) (string, int64, error) {
	if o.Stage == "" || o.validate() != nil {
		return "", 0, ErrProtocol
	}
	info, err := storage.Inspect(rendered)
	if err != nil || info.Bytes <= 0 {
		return "", 0, ErrStorage
	}
	if info.Bytes >= o.MaxBytes {
		return "", 0, engine.ErrOutputLimit
	}
	parent, err := root.Directory(filepath.Dir(o.RelativePath))
	if err != nil {
		return "", 0, ErrStorage
	}
	defer parent.Close()
	free, err := available(parent)
	if err != nil || !writableMount(parent) {
		return "", 0, ErrStorage
	}
	if free < info.Bytes {
		return "", 0, ErrCapacity
	}
	if err = ctx.Err(); err != nil {
		return "", 0, err
	}
	name := filepath.Base(o.Stage)
	fd, err := unix.Openat2(int(parent.Fd()), name, &unix.OpenHow{
		Flags:   unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
		Mode:    0600,
	})
	if err != nil {
		return "", 0, ErrStorage
	}
	dst := os.NewFile(uintptr(fd), name)
	sum, n, err := copyDigest(ctx, rendered, dst, progress)
	if err == nil {
		err = dst.Sync()
	}
	closed := dst.Close()
	if ctx.Err() != nil {
		return "", 0, ctx.Err()
	}
	if err != nil || closed != nil || n != info.Bytes || parent.Sync() != nil {
		return "", 0, ErrStorage
	}
	return sum, n, nil
}
