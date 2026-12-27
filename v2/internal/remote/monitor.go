package remote

import (
	"context"
	"slices"
	"time"
)

func (p *Pool) receive(s *peer) {
	for {
		// The heartbeat deadline is independent of progress and control traffic.
		// An unacknowledged job cannot extend its deadline by sending heartbeats.
		p.mu.Lock()
		deadline := s.lastBeat.Add(expiry)
		for _, a := range s.jobs {
			if !a.ending && a.deadline.Before(deadline) {
				deadline = a.deadline
			}
		}
		p.mu.Unlock()
		ctx, cancel := context.WithDeadline(s.ctx, deadline)
		msg, err := s.read(ctx)
		cancel()
		if err != nil {
			return
		}

		reply, err := p.accept(s, msg)
		if err != nil {
			return
		}
		if reply != nil && s.send(s.ctx, "renew", reply) != nil {
			return
		}
	}
}

func (p *Pool) accept(s *peer, msg frame) (*renewal, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !s.live() {
		return nil, ErrUnavailable
	}
	now := time.Now()
	for _, a := range s.jobs {
		if !a.ending && !a.deadline.After(now) {
			return nil, ErrUnavailable
		}
	}
	switch msg.Type {
	case "heartbeat":
		beat, err := decode[pulse](msg.Body)
		if err != nil || beat.Sequence != s.sequence+1 || len(beat.Leases) > s.worker.Slots || !beat.Metrics.valid() || !beat.Metrics.validTelemetry(s.worker.Capabilities.Devices) {
			return nil, ErrProtocol
		}
		reply := &renewal{Sequence: beat.Sequence, Leases: []string{}}
		for i, lease := range beat.Leases {
			a := s.jobs[lease]
			if a == nil || !a.acked || slices.Contains(beat.Leases[:i], lease) {
				return nil, ErrProtocol
			}
			if !a.ending {
				a.deadline = now.Add(expiry)
				reply.Leases = append(reply.Leases, lease)
			}
		}
		s.sequence = beat.Sequence
		s.lastBeat = now
		s.worker.update(beat.Metrics, now)
		return reply, nil
	case "ack":
		o, err := decode[owner](msg.Body)
		a := s.jobs[o.Lease]
		if err != nil || a == nil || a.owner != o || a.acked {
			return nil, ErrProtocol
		}
		a.acked = true
		close(a.acknowledged)
		a.deadline = now.Add(expiry)
	case "progress":
		v, err := decode[progress](msg.Body)
		a := s.jobs[v.Owner.Lease]
		if err != nil || a == nil || a.owner != v.Owner || !a.acked || a.completed || !v.valid() {
			return nil, ErrProtocol
		}
		if !a.ending {
			a.encoding = v.Stage == "encoding"
			select {
			case a.samples <- v:
			default:
			}
		}
	case "result":
		r, err := decode[result](msg.Body)
		a := s.jobs[r.Owner.Lease]
		if err != nil || a == nil || a.owner != r.Owner || !a.acked || a.completed || !r.valid(a.limit) {
			return nil, ErrProtocol
		}
		a.completed = true
		if r.Failure == "capacity" {
			// Wait for fresh free-space evidence before offering another job.
			s.worker.AvailableBytes = 0
		}
		a.result <- r
	case "released":
		v, err := decode[released](msg.Body)
		a := s.jobs[v.Owner.Lease]
		if err != nil || a == nil || a.owner != v.Owner || !a.ending || a.released {
			return nil, ErrProtocol
		}
		a.released = true
		a.cleaned <- v.Clean
	default:
		return nil, ErrProtocol
	}
	return nil, nil
}
