package remote

import (
	"context"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

func (w *workLoop) encode(ctx context.Context, o offer, dir *os.File) completion {
	done := completion{dir: dir, result: result{Owner: o.Owner}}
	if err := w.execute(ctx, o, &done); err != nil {
		switch {
		case errors.Is(err, ErrCapacity):
			done.result.Failure = "capacity"
		case errors.Is(err, ErrSource):
			done.result.Failure = "source"
		case errors.Is(err, ErrStorage), errors.Is(err, engine.ErrStorage):
			done.result.Failure = "storage"
		case errors.Is(err, engine.ErrOutputLimit):
			done.result.Failure = "limit"
		case errors.Is(err, engine.ErrInvalidPlan):
			done.result.Failure = "plan"
		case errors.Is(err, engine.ErrEncode):
			done.result.Failure = "encode"
		default:
			done.result.Failure = "unavailable"
		}
	}
	return done
}

func (w *workLoop) execute(ctx context.Context, o offer, done *completion) error {
	// Hashing a large source can outlast an encode. Keep the liveness watchdog
	// informed without presenting hash throughput as encoding progress.
	var last time.Time
	var stageName string
	sample := func(stage string, v engine.Progress) {
		if ctx.Err() != nil || stage == stageName && time.Since(last) < time.Second {
			return
		}
		stageName, last = stage, time.Now()
		msg := progress{Owner: o.Owner, Stage: stage, Sample: v}
		if msg.valid() && w.send(w.ctx, "progress", msg) != nil {
			w.stop()
		}
	}

	root, ok := rootByID(w.cfg.Roots, o.RootID)
	if !ok {
		return ErrProtocol
	}
	volume, err := storage.Open(root)
	if err != nil {
		return ErrStorage
	}
	defer volume.Close()
	source, err := volume.Source(o.RelativePath, "")
	if err != nil {
		return ErrStorage
	}
	defer source.Close()
	flags, err := unix.FcntlInt(source.Fd(), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_RDONLY || !w.mountAllowed(source) {
		return ErrStorage
	}
	before, err := storage.Inspect(source)
	if err != nil {
		return ErrStorage
	}
	digest, _, err := hashFile(ctx, source, func(n int64) { sample("source", engine.Progress{Bytes: n}) })
	if err != nil {
		return err
	}
	if digest != o.ExpectedSHA256 {
		return ErrSource
	}
	// Recheck the descriptor immediately before launching the sandbox. An
	// externally edited file must not pass a digest for an earlier version.
	currentSource, err := storage.Inspect(source)
	if err != nil || currentSource.Identity != before.Identity {
		return ErrSource
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	done.file, err = createScratch(done.dir, o.Owner.Scratch)
	if err != nil {
		return err
	}
	if w.meter.recovery {
		marked, err := w.mark(done.file, o.Owner)
		if err != nil || !marked {
			return ErrStorage
		}
	}
	format, err := media.Muxer(o.Extension)
	if err != nil {
		return engine.ErrInvalidPlan
	}
	plan := engine.Plan{DeviceID: o.DeviceID, Flags: o.Args, Format: format, MaxBytes: o.MaxBytes}
	if o.DeviceID != "" {
		sample("encoding", engine.Progress{})
	}
	err = w.tools.Encode(ctx, source, done.file.writer, plan, func(v engine.Progress) { sample("encoding", v) })
	if err != nil {
		return err
	}
	if o.DeviceID != "" {
		stage := "digest"
		if w.cfg.HomeLAN {
			stage = "copying"
		}
		sample(stage, engine.Progress{})
	}
	if err := done.file.seal(); err != nil {
		return err
	}

	// Reopen the current enrolled path. A mount or path replacement while
	// FFmpeg was running must not be hidden by the original open handle.
	current, err := storage.Open(root)
	if err != nil {
		return ErrStorage
	}
	defer current.Close()
	checked, err := current.Source(o.RelativePath, before.Identity)
	if err != nil {
		return ErrSource
	}
	checked.Close()
	var sum string
	var n int64
	if w.cfg.HomeLAN {
		sum, n, err = copyRender(ctx, current, o, done.file.reader, func(n int64) { sample("copying", engine.Progress{Bytes: n}) })
	} else {
		sum, n, err = hashFile(ctx, done.file.reader, func(n int64) { sample("digest", engine.Progress{Bytes: n}) })
	}
	if err != nil {
		return err
	}
	if n >= o.MaxBytes {
		return engine.ErrOutputLimit
	}
	done.result.Bytes = n
	done.result.SHA256 = sum
	return nil
}
