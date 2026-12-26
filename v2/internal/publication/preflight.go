package publication

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/storage"
)

// Preflight checks the actual target directory before spending time encoding.
// All handles are closed before the worker starts. Commit repeats the ownership
// checks and uses no-replace moves even after a successful preflight.
func Preflight(ctx context.Context, root config.Root, source string, overwrite bool, required int64) error {
	d, err := openDirectory(root, filepath.Dir(source))
	if err != nil {
		return err
	}
	defer d.close()
	if err := d.lock(); err != nil {
		return err
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(d.fd(), &fs); err != nil {
		return err
	}
	if fs.Flags&unix.ST_RDONLY != 0 {
		return unix.EROFS
	}
	if required <= 0 {
		return ErrInvalid
	}
	available, err := storage.AvailableBytes(fs)
	if err != nil {
		return err
	}
	if available < required {
		return unix.ENOSPC
	}
	file, err := d.open(source, false)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := identify(file); err != nil {
		return err
	}
	if overwrite {
		if err := d.lease(file); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return d.challenge(ctx)
}

// Exercise the exact no-replace rename, read lease and directory barriers
// using a disposable challenge. Its random name and contents cannot alias
// an existing source. A conflicting identity is always left for review.
func (d *directory) challenge(ctx context.Context) error {
	key := newID()
	name := ".squeezarr-check-" + key
	moved := name + ".moved"
	w, err := d.open(name, true)
	if err != nil {
		return err
	}
	defer w.Close()
	if _, err = w.WriteString(key); err != nil {
		return err
	}
	if err = w.Sync(); err != nil {
		return err
	}
	proof, err := identify(w)
	if err != nil {
		return err
	}
	if err = w.Close(); err != nil {
		return err
	}
	if d.smb {
		proof, err = d.closedProof(ctx, name, proof)
		if err != nil {
			return err
		}
	}
	proof.Digest = fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	o, err := d.selectFile(ctx, name, proof, true, false)
	if err != nil {
		return err
	}
	defer o.close()
	if err = d.move(ctx, o, name, moved); err != nil {
		return err
	}
	return d.remove(ctx, o, moved)
}
