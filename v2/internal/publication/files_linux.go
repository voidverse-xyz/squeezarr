package publication

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/storage"
)

// directory holds the selected parent across the entire filesystem operation.
// Reopening the enrolled parent detects remounts and detached/replaced parents.
type directory struct {
	file  *os.File
	root  config.Root
	path  string
	id    string
	mount uint64
	smb   bool
}

func openDirectory(root config.Root, path string) (*directory, error) {
	r, err := storage.Open(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	file, err := r.Directory(path)
	if err != nil {
		return nil, err
	}
	d := &directory{file: file, root: root, path: path}
	if err := d.identify(); err != nil {
		file.Close()
		return nil, err
	}
	return d, nil
}

func (d *directory) identify() error {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(d.fd(), &fs); err != nil {
		return err
	}
	switch uint32(fs.Type) {
	case unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC:
		d.smb = true
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.OVERLAYFS_SUPER_MAGIC, unix.TMPFS_MAGIC:
	default:
		return ErrUnsupported
	}
	var st unix.Statx_t
	const fields = unix.STATX_MNT_ID | unix.STATX_INO
	if err := unix.Statx(d.fd(), "", unix.AT_EMPTY_PATH|unix.AT_STATX_FORCE_SYNC, fields|unix.STATX_BTIME, &st); err != nil {
		return err
	}
	if st.Mask&fields != fields {
		return ErrUnsupported
	}
	// A new container receives a different mount ID even for the exact
	// same volume. Fence live operations by mount, but persist only the
	// enrolled directory identity. Every reopen also rechecks file proofs
	// and full content digests before a rename or removal.
	d.mount = st.Mnt_id
	d.id = fmt.Sprintf("%x/%d/%d/%d/%d/%d", sha256.Sum256([]byte(d.root.Marker)), st.Dev_major, st.Dev_minor, st.Ino, st.Btime.Sec, st.Btime.Nsec)
	if d.smb {
		d.id = smbPrefix + d.id
		if err := checkSMBMount(d.mount); err != nil {
			return err
		}
	}
	return nil
}

func (p Publisher) lock(j Journal) (*directory, error) {
	if err := p.validate(j); err != nil {
		return nil, err
	}
	d, err := openDirectory(p.Root, filepath.Dir(j.Source))
	if err != nil {
		return nil, err
	}
	if d.id != j.DirectoryID {
		d.close()
		return nil, ErrMountChanged
	}
	if err := d.lock(); err != nil {
		d.close()
		return nil, err
	}
	return d, nil
}

func (d *directory) lock() error {
	if err := unix.Flock(d.fd(), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return ErrBusy
		}
		return err
	}
	// Check directory flush support before the first mutation.
	return d.file.Sync()
}

func (d *directory) fresh() error {
	current, err := openDirectory(d.root, d.path)
	if err != nil {
		return err
	}
	defer current.close()
	if current.id != d.id || current.mount != d.mount {
		return ErrMountChanged
	}
	return nil
}

func (d *directory) fd() int { return int(d.file.Fd()) }
func (d *directory) close()  { d.file.Close() }

func (d *directory) open(name string, write bool) (*os.File, error) {
	flags := uint64(unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOFOLLOW)
	var mode uint64
	if d.smb && !write {
		// A checksum must come from a new NAS read, not the client's dirty pages.
		flags |= unix.O_DIRECT
	}
	if write {
		flags = unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL | unix.O_CLOEXEC | unix.O_NOFOLLOW
		mode = 0600
	}
	fd, err := unix.Openat2(d.fd(), filepath.Base(name), &unix.OpenHow{
		Flags: flags, Mode: mode,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (d *directory) absent(name string) (bool, error) {
	var st unix.Stat_t
	err := unix.Fstatat(d.fd(), filepath.Base(name), &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return true, nil
	}
	return false, err
}

func (d *directory) vacant(name string) error {
	absent, err := d.absent(name)
	if err != nil {
		return err
	}
	if !absent {
		return ErrConflict
	}
	return nil
}

func (p Publisher) allocate(ctx context.Context, d *directory, j *Journal) error {
	for ; j.Number < maxCopies; j.Number++ {
		j.Destination = j.target()
		if err := j.checkNames(); err != nil {
			return err
		}
		absent, err := d.absent(j.Destination)
		if err != nil {
			return err
		}
		if absent {
			if p.Reserved != nil {
				taken, err := p.Reserved(ctx, *j)
				if err != nil {
					return err
				}
				if taken {
					continue
				}
			}
			return nil
		}
	}
	return ErrConflict
}

// Digest hashes exactly the opened file's observed byte range. It rejects
// short reads and concurrent edits, including equal-length replacements.
// It leaves the file offset unchanged.
func Digest(ctx context.Context, file *os.File) (string, error) {
	return CopyAndHash(ctx, file, io.Discard)
}

// CopyAndHash reads from offset zero without changing the caller's offset.
func CopyAndHash(ctx context.Context, file *os.File, out io.Writer) (string, error) {
	if file == nil {
		return "", ErrInvalid
	}
	before, err := storage.Inspect(file)
	if err != nil {
		return "", err
	}
	if before.Bytes <= 0 {
		return "", ErrInvalid
	}
	reader := io.NewSectionReader(file, 0, before.Bytes)
	digest := sha256.New()
	writer := io.MultiWriter(out, digest)
	buffer := make([]byte, 256<<10)
	for left := before.Bytes; left > 0; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := io.ReadFull(reader, buffer[:min(int64(len(buffer)), left)])
		if err != nil {
			return "", err
		}
		if _, err := writer.Write(buffer[:n]); err != nil {
			return "", err
		}
		left -= int64(n)
	}
	after, err := storage.Inspect(file)
	if err != nil {
		return "", err
	}
	if before.Identity != after.Identity {
		return "", ErrChanged
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

type object struct {
	file   *os.File
	proof  Proof
	leased bool
}

func (o *object) close() {
	if o != nil && o.file != nil {
		o.file.Close()
	}
}

func (d *directory) lease(file *os.File) error {
	if d.smb {
		if err := unix.Flock(int(file.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
			if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EACCES) {
				return ErrBusy
			}
			return err
		}
	}
	return readLease(file, d.smb)
}

func lease(file *os.File) error { return readLease(file, false) }

func readLease(file *os.File, smb bool) error {
	if _, err := unix.FcntlInt(file.Fd(), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
		if errors.Is(err, unix.EAGAIN) {
			if smb {
				return errSMBLease
			}
			return ErrBusy
		}
		return fmt.Errorf("%w: %w", ErrLease, err)
	}
	return nil
}

func (o *object) intact() error {
	if !o.leased {
		return nil
	}
	lock, err := unix.FcntlInt(o.file.Fd(), unix.F_GETLEASE, 0)
	if err != nil {
		return err
	}
	if lock != unix.F_RDLCK {
		return ErrBusy
	}
	return nil
}

func identify(file *os.File) (Proof, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &st); err != nil {
		return Proof{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size <= 0 {
		return Proof{}, ErrConflict
	}
	info, err := storage.Inspect(file)
	if err != nil {
		return Proof{}, err
	}
	stable := fmt.Sprintf("%d/%d/%d/%d/%d/%d/%d/%d", st.Dev, st.Ino, st.Size, st.Mtim.Sec, st.Mtim.Nsec, st.Mode, st.Uid, st.Gid)
	return Proof{Identity: info.Identity, Stable: stable, Bytes: st.Size}, nil
}

// selectFile verifies full content once per operation. A checked read lease
// then keeps the selected inode free from competing writers across renames.
func (d *directory) selectFile(ctx context.Context, name string, want Proof, leased, moved bool) (*object, error) {
	f, err := d.open(name, false)
	if err != nil {
		return nil, err
	}
	o := &object{file: f, leased: leased}
	if leased {
		if err := d.lease(f); err != nil {
			o.close()
			return nil, err
		}
	}
	proof, err := identify(f)
	if err != nil {
		o.close()
		return nil, err
	}
	if (want.Stable != "" && proof.Stable != want.Stable) ||
		(want.Identity != "" && !moved && proof.Identity != want.Identity) ||
		(want.Bytes != 0 && proof.Bytes != want.Bytes) {
		o.close()
		return nil, ErrChanged
	}
	digest, err := Digest(ctx, f)
	if err != nil {
		o.close()
		return nil, err
	}
	if digest != want.Digest {
		o.close()
		return nil, ErrChanged
	}
	proof.Digest = digest
	o.proof = proof
	if err := o.check(d, name, false); err != nil {
		o.close()
		return nil, err
	}
	return o, nil
}

// check reconciles the held descriptor with its current name. Only the
// ctime of a file just moved by a write-ahead intent may change.
func (o *object) check(d *directory, name string, moved bool) error {
	if err := o.intact(); err != nil {
		return err
	}
	proof, err := identify(o.file)
	if err != nil {
		return err
	}
	if proof.Stable != o.proof.Stable || (!moved && proof.Identity != o.proof.Identity) {
		return ErrChanged
	}
	fresh, err := d.open(name, false)
	if err != nil {
		return err
	}
	defer fresh.Close()
	observed, err := identify(fresh)
	if err != nil {
		return err
	}
	if proof != observed {
		return ErrChanged
	}
	proof.Digest = o.proof.Digest
	o.proof = proof
	return nil
}

// No check-then-replace fallback is safe. After a failed syscall the durable
// intent remains outstanding until Reconcile observes every name again.
func (d *directory) move(ctx context.Context, o *object, from, to string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.fresh(); err != nil {
		return err
	}
	if err := o.file.Sync(); err != nil {
		return err
	}
	if err := o.check(d, from, false); err != nil {
		return err
	}
	if err := unix.Renameat2(d.fd(), filepath.Base(from), d.fd(), filepath.Base(to), unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return ErrConflict
		}
		return err
	}
	if err := d.file.Sync(); err != nil {
		return err
	}
	if err := d.vacant(from); err != nil {
		return err
	}
	if err := o.check(d, to, true); err != nil {
		return err
	}
	return d.fresh()
}

func (d *directory) remove(ctx context.Context, o *object, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.fresh(); err != nil {
		return err
	}
	if !o.leased {
		return ErrLease
	}
	if err := o.check(d, name, false); err != nil {
		return err
	}
	if d.smb {
		// Some servers reject deletion of an open file. Release only private
		// names after a final digest check while holding the directory lock.
		if !storage.Reserved(name) {
			return ErrConflict
		}
		if err := o.verifyBytes(ctx, d, name); err != nil {
			return err
		}
		if err := d.closeForRemoval(ctx, o, name); err != nil {
			return err
		}
	}
	if err := unix.Unlinkat(d.fd(), filepath.Base(name), 0); err != nil {
		return err
	}
	if err := d.file.Sync(); err != nil {
		return err
	}
	if err := d.vacant(name); err != nil {
		return err
	}
	return d.fresh()
}
