package remote

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"slices"
	"sync"
	"time"

	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

type assignment struct {
	onTransfer func()
	encoding   bool
	device     string
	owner      owner
	limit      int64
	deadline   time.Time
	acked      bool
	completed  bool
	ending     bool
	released   bool

	// A slow scheduler callback may skip intermediate samples. Control messages
	// are delivered once per state transition and never wait for a consumer.
	samples      chan progress
	acknowledged chan struct{}
	result       chan result
	cleaned      chan bool
}

func (p *Pool) reserve(ctx context.Context, workerID string, j Job, o offer) (*peer, *assignment, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	s := p.peers[workerID]
	if !s.live() || (j.Session != "" && j.Session != s.session) {
		return nil, nil, ErrUnavailable
	}
	if s.worker.AvailableBytes <= 0 {
		return nil, nil, ErrCapacity
	}
	if !s.eligible(j.RootID, j.Plan) {
		return nil, nil, ErrUnavailable
	}
	remaining := s.worker.AvailableBytes
	for _, a := range s.jobs {
		if a.owner.Lease == j.Lease || a.owner.ID == j.ID {
			return nil, nil, ErrProtocol
		}
		remaining -= a.limit
	}
	if remaining < j.MaxBytes {
		return nil, nil, ErrCapacity
	}
	a := &assignment{onTransfer: j.OnTransfer, device: o.DeviceID, owner: o.Owner, limit: j.MaxBytes, deadline: time.Now().Add(ackTimeout),
		samples: make(chan progress, 1), acknowledged: make(chan struct{}), result: make(chan result, 1), cleaned: make(chan bool, 1)}
	s.jobs[j.Lease] = a
	s.worker.Busy = len(s.jobs)
	return s, a, nil
}

func (p *Pool) Encode(ctx context.Context, workerID string, j Job, notify func(engine.Progress)) (Output, error) {
	o := offer{
		Owner: owner{ID: j.ID, Lease: j.Lease, Scratch: rand.Text()}, RootID: j.RootID,
		RelativePath: j.RelativePath, ExpectedSHA256: j.ExpectedSHA256,
		DeviceID: j.Plan.DeviceID, Args: slices.Clone(j.Plan.Args), Extension: j.Plan.Extension, MaxBytes: j.MaxBytes,
	}
	if p.cfg.HomeLAN {
		o.Stage = storage.RenderPath(o.RelativePath, o.Owner.Lease)
	}
	if err := o.validate(); err != nil {
		return Output{}, err
	}
	if format, _ := media.Muxer(o.Extension); format != j.Plan.Format {
		return Output{}, engine.ErrInvalidPlan
	}
	s, a, err := p.reserve(ctx, workerID, j, o)
	if err != nil {
		return Output{}, err
	}
	// Reservation checked the job context. Once the shared socket write
	// starts, finish it under the bounded session deadline. A concurrent
	// cancellation is delivered to this lease by await/release below.
	if err := s.send(s.ctx, "offer", o); err != nil {
		s.cancel()
		return Output{}, err
	}
	r, err := p.await(ctx, s, a, notify)
	if err != nil {
		return Output{}, errors.Join(err, p.release(s, a, true))
	}
	if r.Failure != "" {
		err = failures[r.Failure]
		releaseErr := p.release(s, a, false)
		switch r.Failure {
		case "storage", "source", "unavailable":
			s.cancel()
		}
		return Output{}, errors.Join(err, releaseErr)
	}

	var f *os.File
	if !p.cfg.HomeLAN {
		f, err = p.openOutput(workerID, a.owner.Scratch, r.Bytes)
	}
	if err != nil {
		releaseErr := p.release(s, a, false)
		s.cancel()
		return Output{}, errors.Join(err, releaseErr)
	}
	closeOutput := sync.OnceValue(func() error {
		var closeErr error
		if f != nil {
			closeErr = f.Close()
		}
		return errors.Join(closeErr, p.release(s, a, false))
	})
	if ctx.Err() != nil || s.ctx.Err() != nil {
		return Output{}, errors.Join(ErrUnavailable, ctx.Err(), closeOutput())
	}
	return Output{File: f, Bytes: r.Bytes, SHA256: r.SHA256, Close: closeOutput}, nil
}

func (p *Pool) await(ctx context.Context, s *peer, a *assignment, notify func(engine.Progress)) (result, error) {
	select {
	case <-a.acknowledged:
	case <-ctx.Done():
		return result{}, ctx.Err()
	case <-s.ctx.Done():
		return result{}, ErrUnavailable
	case <-time.After(ackTimeout):
		s.cancel()
		return result{}, ErrUnavailable
	}
	watchdog := time.NewTimer(p.cfg.StallTimeout)
	defer watchdog.Stop()
	var previous progress
	for {
		select {
		case <-ctx.Done():
			return result{}, ctx.Err()
		case <-s.ctx.Done():
			return result{}, ErrUnavailable
		case <-watchdog.C:
			return result{}, ErrStalled
		case r := <-a.result:
			if err := ctx.Err(); err != nil {
				return result{}, err
			}
			return r, nil
		case sample := <-a.samples:
			if previous.advance(sample) {
				watchdog.Reset(p.cfg.StallTimeout)
				if sample.Stage == "copying" && a.onTransfer != nil {
					a.onTransfer()
					a.onTransfer = nil
				}
				if sample.Stage == "encoding" && notify != nil {
					notify(sample.Sample)
				}
			}
		}
	}
}

// Stages may be skipped when sampling a quick operation. Never count a
// return to an earlier stage, or alternating high and low counters, as work.
func (last *progress) advance(next progress) bool {
	if next.Stage != last.Stage {
		if next.order() <= last.order() {
			return false
		}
		*last = next
		return true
	}
	v := next.Sample
	if v.Bytes <= last.Sample.Bytes && v.Frame <= last.Sample.Frame && v.OutTimeUS <= last.Sample.OutTimeUS {
		return false
	}
	last.Sample.Bytes = max(last.Sample.Bytes, v.Bytes)
	last.Sample.Frame = max(last.Sample.Frame, v.Frame)
	last.Sample.OutTimeUS = max(last.Sample.OutTimeUS, v.OutTimeUS)
	return true
}

// A slot stays reserved through handoff. A receipt or cancellation
// is complete only after the runner confirms its process stopped and it removed
// its own scratch file. Loss of that proof invalidates this whole session.
func (p *Pool) release(s *peer, a *assignment, cancelled bool) error {
	if s.ctx.Err() != nil {
		return ErrCleanup
	}
	p.mu.Lock()
	a.ending = true
	p.mu.Unlock()
	kind := "receipt"
	if cancelled {
		kind = "cancel"
	}
	ctx, cancel := context.WithTimeout(s.ctx, cleanupTimeout)
	defer cancel()
	if err := s.send(ctx, kind, a.owner); err == nil {
		select {
		case clean := <-a.cleaned:
			if clean {
				p.mu.Lock()
				delete(s.jobs, a.owner.Lease)
				s.worker.Busy = len(s.jobs)
				p.mu.Unlock()
				return nil
			}
		case <-ctx.Done():
		}
	}
	s.cancel()
	return ErrCleanup
}
