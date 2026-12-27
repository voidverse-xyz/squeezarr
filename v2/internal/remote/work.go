package remote

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// A single event loop owns the worker's lease table, including heartbeat
// snapshots and cleanup acknowledgements. Only encoding runs concurrently.
type workLoop struct {
	*runner
	ctx           context.Context
	stop          context.CancelFunc
	jobs          map[string]*attempt
	finished      chan completion
	active        sync.WaitGroup
	failedCleanup atomic.Bool
	sent          int64
	renewed       int64
	deadline      time.Time
}

type attempt struct {
	offer    offer
	deadline time.Time
	cancel   context.CancelFunc
	ending   bool
	done     *completion
}

type completion struct {
	result result
	file   *scratch
	dir    *os.File
}

func (c completion) dispose() error {
	defer c.dir.Close()
	if c.file != nil {
		return c.file.remove()
	}
	return nil
}

func (s *runner) work(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	loop := &workLoop{
		runner: s, ctx: ctx, stop: cancel, jobs: make(map[string]*attempt),
		finished: make(chan completion), deadline: time.Now().Add(expiry),
	}
	if s.cfg.OnReady != nil {
		s.cfg.OnReady(true)
	}
	err := loop.serve()
	cancel()
	if s.cfg.OnReady != nil {
		s.cfg.OnReady(false)
	}
	// A disconnected session can no longer publish a result. Tear down its
	// processes before allowing this stable worker ID to reconnect.
	drained := make(chan error, 1)
	go func() {
		var cleanup error
		for _, j := range loop.jobs {
			if j.done != nil {
				cleanup = errors.Join(cleanup, j.done.dispose())
			}
		}
		loop.active.Wait()
		if loop.failedCleanup.Load() {
			cleanup = errors.Join(cleanup, ErrCleanup)
		}
		drained <- cleanup
	}()
	select {
	case cleanup := <-drained:
		return errors.Join(err, cleanup)
	case <-time.After(cleanupTimeout):
		return ErrCleanup
	}
}

func (w *workLoop) serve() error {
	inbound := make(chan frame)
	go func() {
		defer w.stop()
		for {
			msg, err := w.read(w.ctx)
			if err != nil {
				return
			}
			select {
			case inbound <- msg:
			case <-w.ctx.Done():
				return
			}
		}
	}()
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	timer := time.NewTimer(expiry)
	defer timer.Stop()
	for {
		deadline := w.deadline
		for _, j := range w.jobs {
			if j.deadline.Before(deadline) {
				deadline = j.deadline
			}
		}
		if !time.Now().Before(deadline) {
			return ErrUnavailable
		}
		timer.Reset(time.Until(deadline))
		select {
		case <-w.ctx.Done():
			return w.ctx.Err()
		case <-timer.C:
			return ErrUnavailable
		case <-tick.C:
			if err := w.pulse(); err != nil {
				return err
			}
		case msg := <-inbound:
			if !time.Now().Before(deadline) {
				return ErrUnavailable
			}
			if err := w.handle(msg); err != nil {
				return err
			}
		case done := <-w.finished:
			j := w.jobs[done.result.Owner.Lease]
			j.done = &done
			if !time.Now().Before(j.deadline) {
				return ErrUnavailable
			}
			if j.ending {
				if err := w.release(j); err != nil {
					return err
				}
			} else if err := w.send(w.ctx, "result", done.result); err != nil {
				return err
			}
		}
	}
}

func (w *workLoop) pulse() error {
	m, err := w.meter.sample(w.spool, w.hello.Capabilities.Devices)
	if err != nil {
		return err
	}
	w.sent++
	beat := pulse{Sequence: w.sent, Leases: make([]string, 0, len(w.jobs)), Metrics: m}
	for lease := range w.jobs {
		beat.Leases = append(beat.Leases, lease)
	}
	return w.send(w.ctx, "heartbeat", beat)
}

func (w *workLoop) handle(msg frame) error {
	switch msg.Type {
	case "offer":
		o, err := decode[offer](msg.Body)
		if err != nil {
			return err
		}
		return w.start(o)
	case "renew":
		r, err := decode[renewal](msg.Body)
		if err != nil || r.Sequence != w.renewed+1 || r.Sequence > w.sent || len(r.Leases) > w.hello.Slots {
			return ErrProtocol
		}
		now := time.Now()
		if !now.Before(w.deadline) {
			return ErrUnavailable
		}
		w.renewed = r.Sequence
		w.deadline = now.Add(expiry)
		for i, lease := range r.Leases {
			if !randomID.MatchString(lease) || slices.Contains(r.Leases[:i], lease) {
				return ErrProtocol
			}
			// Renewal can cross a receipt in transit. A missing or retiring lease
			// must never be recreated by that late reply.
			if j := w.jobs[lease]; j != nil && !j.ending {
				if !now.Before(j.deadline) {
					return ErrUnavailable
				}
				j.deadline = w.deadline
			}
		}
		return nil
	case "cancel", "receipt":
		o, err := decode[owner](msg.Body)
		j := w.jobs[o.Lease]
		if err != nil || j == nil || o != j.offer.Owner || j.ending || (msg.Type == "receipt" && j.done == nil) {
			return ErrProtocol
		}
		j.ending = true
		j.cancel()
		if j.done != nil {
			return w.release(j)
		}
		return nil
	default:
		return ErrProtocol
	}
}

func (w *workLoop) start(o offer) error {
	if err := o.validate(); err != nil {
		return err
	}
	if w.cfg.HomeLAN != (o.Stage != "") {
		return ErrProtocol
	}
	busy := 0
	for _, job := range w.jobs {
		if job.offer.DeviceID == o.DeviceID {
			busy++
		}
	}
	if len(w.jobs) >= w.hello.Slots || !slices.Contains(w.roots, o.RootID) || !supports(w.hello.Capabilities, o.Args, o.DeviceID, busy) {
		return ErrProtocol
	}
	free, err := available(w.spool)
	if err != nil {
		return err
	}
	for _, j := range w.jobs {
		a := j.offer.Owner
		if a.ID == o.Owner.ID || a.Lease == o.Owner.Lease || a.Scratch == o.Owner.Scratch {
			return ErrProtocol
		}
		free -= j.offer.MaxBytes
	}
	// Each attempt holds an independent descriptor to the challenged directory.
	fd, err := unix.FcntlInt(w.spool.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return ErrStorage
	}
	dir := os.NewFile(uintptr(fd), w.spool.Name())
	if err := w.send(w.ctx, "ack", o.Owner); err != nil {
		dir.Close()
		return err
	}
	ctx, cancel := context.WithCancel(w.ctx)
	j := &attempt{offer: o, deadline: time.Now().Add(expiry), cancel: cancel}
	w.jobs[o.Owner.Lease] = j
	if o.MaxBytes > free {
		// Free space can shrink between a heartbeat and this offer. Refuse
		// only this lease, using the same receipt protocol without starting
		// a subprocess or creating a scratch file.
		j.done = &completion{dir: dir, result: result{Owner: o.Owner, Failure: "capacity"}}
		return w.send(w.ctx, "result", j.done.result)
	}
	w.active.Go(func() {
		done := w.encode(ctx, o, dir)
		select {
		case w.finished <- done:
		case <-w.ctx.Done():
			if done.dispose() != nil {
				w.failedCleanup.Store(true)
			}
		}
	})
	return nil
}

func (w *workLoop) release(j *attempt) error {
	err := j.done.dispose()
	delete(w.jobs, j.offer.Owner.Lease)
	reply := released{Owner: j.offer.Owner, Clean: err == nil}
	return errors.Join(err, w.send(w.ctx, "released", reply))
}
