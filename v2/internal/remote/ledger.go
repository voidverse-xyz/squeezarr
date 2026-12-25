package remote

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// Keep the durable ownership record on the inode itself. It survives a worker
// crash, cannot outlive an unlink, and never grants the monitor write access.
// The authentication tag binds both the issued lease and the original inode.
// An unmarked object, a changed key or a copied attribute proves nothing.
const claimAttribute = "user.squeezarr.scratch.v2"

type scratchIdentity struct {
	Directory      uint64 `json:"directory"`
	Device         uint64 `json:"device"`
	Inode          uint64 `json:"inode"`
	CreatedSeconds int64  `json:"createdSeconds"`
	CreatedNanos   uint32 `json:"createdNanos"`
	UID            uint32 `json:"uid"`
}

type claim struct {
	Worker   string          `json:"worker"`
	Session  string          `json:"session"`
	Owner    owner           `json:"owner"`
	Identity scratchIdentity `json:"identity"`
}

type record struct {
	Claim     claim  `json:"claim"`
	Signature []byte `json:"signature"`
}

func (c claim) sign(token string) []byte {
	raw, _ := json.Marshal(c)
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(claimAttribute + "\x00"))
	mac.Write(raw)
	return mac.Sum(nil)
}

func identify(dir, f *os.File) (scratchIdentity, error) {
	var parent unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &parent); err != nil {
		return scratchIdentity{}, err
	}
	var st unix.Statx_t
	err := unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st)
	if err != nil {
		return scratchIdentity{}, err
	}
	// A pathname plus an inode number is insufficient. Inodes can be reused.
	if st.Mask&unix.STATX_BTIME == 0 || st.Btime.Sec <= 0 {
		return scratchIdentity{}, unix.EOPNOTSUPP
	}
	mode := st.Mode & 07777
	if st.Ino == 0 || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) ||
		(mode != 0600 && mode != 0400) {
		return scratchIdentity{}, ErrStorage
	}
	return scratchIdentity{
		Directory: parent.Ino, Device: unix.Mkdev(st.Dev_major, st.Dev_minor), Inode: st.Ino,
		CreatedSeconds: st.Btime.Sec, CreatedNanos: st.Btime.Nsec, UID: st.Uid,
	}, nil
}

func unsupported(err error) bool {
	return errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES)
}

// Mark while the file is still empty. Unsupported ownership metadata disables
// crash recovery only. Live cleanup continues using the pinned read handle.
func (s *runner) mark(file *scratch, o owner) (bool, error) {
	identity, err := identify(file.dir, file.writer)
	if unsupported(err) {
		return false, nil
	}
	if err != nil {
		return false, ErrStorage
	}
	c := claim{Worker: s.cfg.ID, Session: s.session, Owner: o, Identity: identity}
	raw, err := json.Marshal(record{Claim: c, Signature: c.sign(s.cfg.Token)})
	if err != nil {
		return false, ErrStorage
	}
	err = unix.Fsetxattr(int(file.writer.Fd()), claimAttribute, raw, unix.XATTR_CREATE)
	if unsupported(err) {
		return false, nil
	}
	if err != nil || file.writer.Sync() != nil || file.dir.Sync() != nil {
		return false, ErrStorage
	}
	return true, nil
}

func (s *runner) ownsPrior(f *os.File, id string) bool {
	var buf [2048]byte
	n, err := unix.Fgetxattr(int(f.Fd()), claimAttribute, buf[:])
	if err != nil || n <= 0 {
		return false
	}
	entry, err := decode[record](buf[:n])
	c := entry.Claim
	if err != nil || c.Worker != s.cfg.ID || c.Session == s.session || !randomID.MatchString(c.Session) ||
		c.Owner.Scratch != id || !randomID.MatchString(c.Owner.ID) || !randomID.MatchString(c.Owner.Lease) ||
		!hmac.Equal(entry.Signature, c.sign(s.cfg.Token)) {
		return false
	}
	actual, err := identify(s.spool, f)
	return err == nil && c.Identity == actual
}

// Called once after fresh authorization and reciprocal spool proof, while
// holding the exclusive spool lock. Never recurse or clean by age or prefix.
// Unknown objects remain in place for review. An actual unlink failure blocks
// admission rather than accumulating further files on an unhealthy volume.
func (s *runner) recoverSpool(ctx context.Context) error {
	for {
		entries, err := s.spool.ReadDir(64)
		if err != nil && !errors.Is(err, io.EOF) {
			return ErrStorage
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			id, ok := strings.CutPrefix(entry.Name(), "scratch-")
			if !ok || !randomID.MatchString(id) {
				continue
			}
			if !s.meter.recovery || !entry.Type().IsRegular() {
				s.meter.unresolved++
				continue
			}
			f, err := openObject(s.spool, id, false)
			if err != nil {
				s.meter.unresolved++
				continue
			}
			if !s.ownsPrior(f, id) {
				f.Close()
				s.meter.unresolved++
				continue
			}
			prior := scratch{dir: s.spool, reader: f}
			if err := prior.remove(); err != nil {
				return err
			}
			s.meter.recovered++
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}
