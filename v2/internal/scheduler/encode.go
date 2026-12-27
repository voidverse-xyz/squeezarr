package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/remote"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

// Budget room for the private encode and the independently verified stage.
// A budget is an upper bound, never proof of a complete output.
const (
	freeReserve   int64 = 64 << 20
	minimumOutput int64 = 8 << 20
	maxSourceSize int64 = (math.MaxInt64 - freeReserve) / 4
)

func freeSpace(dir string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	if stat.Flags&unix.ST_RDONLY != 0 {
		return 0, unix.EROFS
	}
	return storage.AvailableBytes(stat)
}

func outputBudget(size int64) (int64, error) {
	if size < 1 || size > maxSourceSize {
		return 0, engine.ErrInvalidSource
	}
	return max(minimumOutput, size*2), nil
}

// Invert outputBudget before taking a lease. A small file still requires
// the minimum scratch allocation.
func sourceLimit(available int64) int64 {
	if available < minimumOutput {
		return 0
	}
	return min(available/2, maxSourceSize)
}

func (m *Monitor) transcode(ctx context.Context, t store.Task, r config.Root, root *storage.Root) error {
	var plan media.Plan
	if err := json.Unmarshal([]byte(t.Plan), &plan); err != nil {
		return engine.ErrInvalidPlan
	}
	if plan.DeviceID != t.DeviceID {
		return engine.ErrInvalidPlan
	}
	if m.mode == config.Disabled || plan.OutputMode == media.Overwrite && m.mode != config.Controlled {
		return store.ErrPaused
	}
	source, err := root.Source(t.Path, t.Identity)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	closeSource := sync.OnceValue(source.Close)
	defer closeSource()
	limit, err := outputBudget(t.Bytes)
	if err != nil {
		return err
	}
	if err := publication.Preflight(ctx, r, t.Path, plan.OutputMode == media.Overwrite, limit+freeReserve); err != nil {
		return publishError(err)
	}
	digest, err := publication.Digest(ctx, source)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	before, err := m.inspect(ctx, source, t.Bytes, digest)
	if err != nil {
		if reason, ok := media.RejectedBy(err); ok {
			if err := sameSource(r, t); err != nil {
				return err
			}
			return m.DB.Reject(ctx, t, reason, 0)
		}
		if errors.Is(err, engine.ErrStorage) {
			return storageFault{"root_unavailable"}
		}
		return err
	}
	if err := m.revalidate(ctx, t, r, plan, before); err != nil {
		return err
	}
	if err := m.DB.Authorize(ctx, t); err != nil {
		return err
	}

	if err := m.DB.Stage(ctx, t, store.Encoding); err != nil {
		return err
	}
	out, err := m.encode(ctx, t, plan, digest, limit, source)
	if err != nil {
		return err
	}
	closeOutput := sync.OnceValue(out.Close)
	out.Close = closeOutput
	defer func() {
		if err := closeOutput(); err != nil {
			m.coolDown(t.WorkerID)
			_ = m.DB.Record(ctx, "warn", "worker_cleanup", t.RootID, t.WorkerID)
		}
	}()
	if err := closeSource(); err != nil {
		return storageFault{storage.Reason(err)}
	}
	if err := m.DB.Current(ctx, t); err != nil {
		return err
	}
	if err := sameSource(r, t); err != nil {
		return err
	}
	if err := media.CheckSavings(plan, before, media.Facts{Bytes: out.Bytes, Digest: out.SHA256}); err != nil {
		if reason, rejected := media.RejectedBy(err); rejected {
			if !plan.DeleteOnReject {
				return m.publish(ctx, t, r, plan, before, out, reason)
			}
			// A Home LAN file already exists on the share. The monitor must
			// authenticate and journal it before the rejection can remove it.
			if m.homeLAN && t.WorkerID != "local" {
				return m.publish(ctx, t, r, plan, before, out, "")
			}
			return m.DB.Reject(ctx, t, reason, out.Bytes)
		}
		return err
	}
	return m.publish(ctx, t, r, plan, before, out, "")
}

func sameSource(r config.Root, t store.Task) error {
	current, err := storage.Open(r)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	defer current.Close()
	f, err := current.Source(t.Path, t.Identity)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	return f.Close()
}

// Probe fully decoded frame counts and obtain packet evidence independently
// of the encoder. Never trust a worker's media report for publication.
func (m *Monitor) inspect(ctx context.Context, f *os.File, size int64, digest string) (media.Facts, error) {
	select {
	case m.verification <- struct{}{}:
		defer func() { <-m.verification }()
	case <-ctx.Done():
		return media.Facts{}, ctx.Err()
	}
	if !m.verifierReady() {
		return media.Facts{}, engine.ErrUnavailable
	}
	raw, err := m.inspection.Probe(ctx, f, true)
	if err != nil {
		return media.Facts{}, err
	}
	facts, err := media.ParseProbe(raw)
	if err != nil {
		return media.Facts{}, engine.ErrInvalidMedia
	}
	evidence, err := m.inspection.PacketEvidence(ctx, f)
	if err != nil {
		return media.Facts{}, err
	}
	if err := media.AttachPacketEvidence(&facts, evidence); err != nil {
		return media.Facts{}, engine.ErrInvalidMedia
	}
	if err := m.inspection.ValidateVideo(ctx, f, facts); err != nil {
		return media.Facts{}, err
	}
	facts.Bytes = size
	facts.Digest = digest
	return facts, nil
}

// Rebuild the selected arguments from the current typed profile and verified
// metadata. The queue snapshot alone is not authority to execute FFmpeg.
func (m *Monitor) revalidate(ctx context.Context, t store.Task, r config.Root, plan media.Plan, facts media.Facts) error {
	if t.TestProfile != nil {
		return m.revalidateTest(t, r, plan, facts)
	}
	settings, err := m.DB.Settings(ctx)
	if err != nil {
		return err
	}
	candidates, _ := match(settings.Profiles, path.Join(r.VirtualPath, t.Path), facts)
	for _, c := range candidates {
		if c.Plan.ProfileID != t.ProfileID {
			continue
		}
		if (!t.Fallback && media.SameSelection(c.Plan, plan, t.WorkerID)) || (t.Fallback && c.Fallback != nil && media.SameSelection(*c.Fallback, plan, t.WorkerID)) {
			return sameSource(r, t)
		}
	}
	if err := m.DB.Current(ctx, t); err != nil {
		return err
	}
	return engine.ErrInvalidPlan
}

func (m *Monitor) encode(ctx context.Context, t store.Task, plan media.Plan, digest string, limit int64, source *os.File) (remote.Output, error) {
	if !m.verifierReady() {
		return remote.Output{}, engine.ErrUnavailable
	}
	progress, stop := m.reporter(ctx, t)
	defer stop()
	if t.WorkerID != "local" {
		return m.pool.Encode(ctx, t.WorkerID, remote.Job{
			OnTransfer: func() { _ = m.DB.Stage(ctx, t, store.Transferring) },
			ID:         t.ID, Lease: t.Lease, Session: t.WorkerSession, RootID: t.RootID,
			RelativePath: t.Path, ExpectedSHA256: digest, Plan: plan, MaxBytes: limit,
		}, progress)
	}
	available, err := freeSpace(m.scratch)
	if err != nil {
		return remote.Output{}, remote.ErrStorage
	}
	if available < limit+freeReserve {
		return remote.Output{}, remote.ErrCapacity
	}
	// With no directory entry, a crash or cancellation cannot leave a named
	// orphan or race an unrelated replacement at a reused scratch path.
	fd, err := scratchFD(m.scratch)
	if err != nil {
		return remote.Output{}, remote.ErrStorage
	}
	scratch := os.NewFile(uintptr(fd), "scratch")
	defer scratch.Close()
	if err = m.DB.Authorize(ctx, t); err != nil {
		return remote.Output{}, err
	}
	if t.DeviceID != "" {
		m.markEncoding(t.Lease, true)
	}
	err = m.inspection.Encode(ctx, source, scratch, engine.Plan{DeviceID: plan.DeviceID, Flags: plan.Args, Format: plan.Format, MaxBytes: limit}, progress)
	if t.DeviceID != "" {
		m.markEncoding(t.Lease, false)
	}
	if err != nil {
		return remote.Output{}, err
	}
	reader, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		return remote.Output{}, err
	}
	out := remote.Output{File: reader, Close: reader.Close}
	info, err := reader.Stat()
	if err == nil {
		out.Bytes = info.Size()
		out.SHA256, err = publication.Digest(ctx, reader)
	}
	if err != nil {
		reader.Close()
		return remote.Output{}, err
	}
	return out, nil
}

// Some container overlays lack O_TMPFILE. On those filesystems open an
// exclusive random file inside the private directory, compare its inode to
// the held descriptor and unlink immediately, before any media is written.
func scratchFD(dir string) (int, error) {
	parent, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return -1, err
	}
	defer unix.Close(parent)
	flags := unix.O_WRONLY | unix.O_CLOEXEC | unix.O_EXCL
	fd, err := unix.Openat(parent, ".", flags|unix.O_TMPFILE, 0600)
	if err == nil || !errors.Is(err, unix.EOPNOTSUPP) {
		return fd, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(parent, &st); err != nil {
		return -1, err
	}
	if st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0 {
		return -1, unix.EACCES
	}
	name := ".squeezarr-" + store.ID()
	fd, err = unix.Openat(parent, name, flags|unix.O_CREAT|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return -1, err
	}
	var held, named unix.Stat_t
	if unix.Fstat(fd, &held) != nil || unix.Fstatat(parent, name, &named, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		held.Dev != named.Dev || held.Ino != named.Ino || held.Nlink != 1 {
		unix.Close(fd)
		return -1, unix.EIO
	}
	if err = unix.Unlinkat(parent, name, 0); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// Keep SQLite and slow clients off FFmpeg's progress pipe. Persist at most
// one sample per second, coalescing intermediate updates.
func (m *Monitor) reporter(ctx context.Context, t store.Task) (func(engine.Progress), func()) {
	samples := make(chan engine.Progress, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var last time.Time
		for sample := range samples {
			if time.Since(last) < time.Second {
				continue
			}
			last = time.Now()
			_ = m.DB.Progress(ctx, t, sample)
		}
	}()
	return func(p engine.Progress) {
		select {
		case samples <- p:
		default:
		}
	}, func() { close(samples); <-done }
}

// Keep a worker's writable inode out of both the decoder and the NAS transfer.
func (m *Monitor) privateCandidate(ctx context.Context, out remote.Output) (*os.File, error) {
	free, err := freeSpace(m.scratch)
	if err != nil || out.Bytes <= 0 || out.Bytes > free-freeReserve {
		return nil, remote.ErrCapacity
	}
	info, err := storage.Inspect(out.File)
	if err != nil || info.Bytes != out.Bytes {
		return nil, publishError(publication.ErrChanged)
	}
	fd, err := scratchFD(m.scratch)
	if err != nil {
		return nil, remote.ErrStorage
	}
	w := os.NewFile(uintptr(fd), "verification")
	defer w.Close()
	digest, err := publication.CopyAndHash(ctx, out.File, w)
	if err != nil {
		return nil, publishError(err)
	}
	if digest != out.SHA256 {
		return nil, publishError(publication.ErrChanged)
	}
	return os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
}
