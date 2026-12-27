package publication

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const smbPrefix = "smb/"

func (j Journal) OnSMB() bool { return strings.HasPrefix(j.DirectoryID, smbPrefix) }

// Scope mount policy to the held descriptor, including a bind-mounted subdirectory.
// Never log mount options: they can contain private connection details.
func checkSMBMount(id uint64) error {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	defer f.Close()
	return smbOptions(bufio.NewScanner(f), strconv.FormatUint(id, 10))
}

func smbOptions(lines *bufio.Scanner, id string) error {
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) < 10 || fields[0] != id {
			continue
		}
		options := strings.Split(fields[len(fields)-1], ",")
		safeCache, modern := false, false
		for _, option := range options {
			switch option {
			case "nobrl", "nostrictsync", "cache=loose", "cache=ro", "cache=singleclient":
				return ErrUnsupported
			case "cache=none", "cache=strict":
				safeCache = true
			case "vers=3.0", "vers=3.02", "vers=3.0.2", "vers=3.1.1", "vers=3.11":
				modern = true
			}
		}
		if safeCache && modern {
			return nil
		}
		return ErrUnsupported
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return ErrMountChanged
}

const smbSettle = 1500 * time.Millisecond

func waitForClose(ctx context.Context) error {
	// Linux CIFS can defer closing a write handle past close(2). Allow the
	// default one-second cache to expire; never relax the subsequent checks.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(smbSettle):
		return nil
	}
}

// The server can assign the final timestamps on close. Bind that observation
// to the inode just created, then require exact identities for all later reads.
func (d *directory) closedProof(ctx context.Context, name string, written Proof) (Proof, error) {
	if err := waitForClose(ctx); err != nil {
		return Proof{}, err
	}
	f, err := d.open(name, false)
	if err != nil {
		return Proof{}, err
	}
	defer f.Close()
	current, err := identify(f)
	if err != nil {
		return Proof{}, err
	}
	if current.Bytes != written.Bytes || !sameInode(current.Identity, written.Identity) {
		return Proof{}, ErrChanged
	}
	return current, nil
}

func sameInode(a, b string) bool {
	x, y := strings.SplitN(a, "/", 3), strings.SplitN(b, "/", 3)
	return len(x) == 3 && len(y) == 3 && x[0] == y[0] && x[1] == y[1]
}

func (o *object) verifyBytes(ctx context.Context, d *directory, name string) error {
	hash, err := Digest(ctx, o.file)
	if err != nil {
		return err
	}
	if hash != o.proof.Digest {
		return ErrChanged
	}
	return o.check(d, name, false)
}

// Check the directory entry again after closing the last read handle. Only
// unlink a private name that still points to the exact object we verified.
func (d *directory) closeForRemoval(ctx context.Context, o *object, name string) error {
	if err := d.fresh(); err != nil {
		return err
	}
	if err := o.check(d, name, false); err != nil {
		return err
	}
	var held, named unix.Stat_t
	if err := unix.Fstat(int(o.file.Fd()), &held); err != nil {
		return err
	}
	if err := o.file.Close(); err != nil {
		return err
	}
	o.file = nil
	if err := unix.Fstatat(d.fd(), filepath.Base(name), &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if held.Dev != named.Dev || held.Ino != named.Ino || held.Size != named.Size || held.Mode != named.Mode ||
		held.Mtim != named.Mtim || held.Ctim != named.Ctim || named.Nlink != 1 {
		return ErrChanged
	}
	return ctx.Err()
}

func OnSMB(path string) (bool, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return false, err
	}
	return uint32(fs.Type) == unix.SMB2_SUPER_MAGIC || uint32(fs.Type) == unix.CIFS_SUPER_MAGIC, nil
}
