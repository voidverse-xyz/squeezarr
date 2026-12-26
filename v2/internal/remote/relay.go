package remote

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"
)

// The monitor requests exactly one block at a time per lease. Job selection,
// traffic limits and backpressure stay with the monitor. No pathname or
// unbounded byte slice is accepted from either side.
const (
	chunkSize    = maxMessage - 1024 // leave room for the canonical frame header
	relayReserve = 64 << 20          // preserve free space on the monitor
)

type position struct {
	Owner  owner `json:"owner"`
	Offset int64 `json:"offset,string"`
}

type pull struct {
	at    position
	size  int
	reply chan []byte
}

// fetch runs in the lease event loop. A single bounded read from a sealed
// local file and one socket write can interleave with heartbeats and cancels.
func (w *workLoop) fetch(msg frame) error {
	at, err := decode[position](msg.Body)
	j := w.jobs[at.Owner.Lease]
	if err != nil || !w.cfg.Relay || j == nil || j.offer.Owner != at.Owner || j.done == nil ||
		j.ending || j.done.result.Failure != "" || j.done.file == nil || j.done.file.writer != nil ||
		j.sent != at.Offset || at.Offset < 0 || at.Offset >= j.done.result.Bytes {
		return ErrProtocol
	}
	header, err := w.header("chunk", at)
	if err != nil {
		return err
	}
	size := min(int64(chunkSize), j.done.result.Bytes-at.Offset)
	data := make([]byte, len(header)+1+int(size))
	copy(data, header)
	data[len(header)] = '\n'
	if _, err := j.done.file.reader.ReadAt(data[len(header)+1:], at.Offset); err != nil {
		return ErrStorage
	}
	if err := w.write(w.ctx, websocket.MessageBinary, data); err != nil {
		return err
	}
	j.sent += size
	return nil
}

// Pool.mu is held. Clear the request before delivering, so duplicate or
// unsolicited data cannot queue behind a slow disk or a cancelled consumer.
func (p *Pool) deliver(s *peer, msg frame) error {
	at, err := decode[position](msg.Body)
	a := s.jobs[at.Owner.Lease]
	if err != nil || !p.cfg.Relay || a == nil || a.owner != at.Owner || !a.acked || !a.completed ||
		a.released || a.pull == nil || a.pull.at != at || len(msg.payload) != a.pull.size {
		return ErrProtocol
	}
	req := a.pull
	a.pull = nil
	if !a.ending {
		req.reply <- msg.payload
	}
	return nil
}

func (p *Pool) nextChunk(ctx context.Context, s *peer, a *assignment, offset, total int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req := &pull{
		at:    position{Owner: a.owner, Offset: offset},
		size:  int(min(int64(chunkSize), total-offset)),
		reply: make(chan []byte, 1),
	}
	p.mu.Lock()
	if !s.live() || s.jobs[a.owner.Lease] != a || a.ending || a.pull != nil || !a.deadline.After(time.Now()) {
		p.mu.Unlock()
		return nil, ErrUnavailable
	}
	a.pull = req
	p.mu.Unlock()

	// A job cancellation must not interrupt another lease's socket writer.
	// The subsequent cancel is ordered after this request on the same socket.
	if err := s.send(s.ctx, "fetch", req.at); err != nil {
		return nil, err
	}
	timer := time.NewTimer(min(expiry, p.cfg.StallTimeout))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, ErrUnavailable
	case <-timer.C:
		return nil, ErrStalled
	case b := <-req.reply:
		return b, nil
	}
}

func privateDirectory(dir *os.File) bool {
	var st unix.Stat_t
	return unix.Fstat(int(dir.Fd()), &st) == nil && st.Uid == uint32(os.Geteuid()) && st.Mode&0022 == 0 && !readOnly(dir)
}

func (p *Pool) relayCapacity() int64 {
	dir, err := directory(p.cfg.SpoolDir)
	if err != nil {
		return 0
	}
	defer dir.Close()
	if !privateDirectory(dir) {
		return 0
	}
	free, err := available(dir)
	if err != nil {
		return 0
	}
	return max(0, free-relayReserve)
}

// Pool.mu is held. All runners share the monitor's scratch budget. Account
// for every live reservation, including results still awaiting a receipt.
func (p *Pool) canReceive(free, budget int64) bool {
	for _, s := range p.peers {
		for _, a := range s.jobs {
			if a.limit > free {
				return false
			}
			free -= a.limit
		}
	}
	return budget <= free
}

// Remove the private name before accepting a single byte. A disconnect,
// cancellation or process death cannot leave a partial encode on disk.
// Only the read-only descriptor survives a successful, verified transfer.
func (p *Pool) receiveFile(size int64, write func(*os.File) error) (*os.File, error) {
	dir, err := directory(p.cfg.SpoolDir)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if !privateDirectory(dir) {
		return nil, ErrStorage
	}
	free, err := available(dir)
	if err != nil || size > free-relayReserve {
		return nil, ErrCapacity
	}
	f, err := createScratch(dir, rand.Text())
	if err != nil {
		return nil, err
	}
	if err = f.unlink(); err == nil {
		err = write(f.writer)
	}
	if err == nil {
		err = f.seal()
	}
	if err != nil {
		if f.writer != nil {
			f.writer.Close()
		}
		f.reader.Close()
		if errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
			return nil, ErrCapacity
		}
		return nil, err
	}
	return f.reader, nil
}

func (p *Pool) testRelay(input, output []byte) error {
	f, err := p.receiveFile(int64(len(input)), func(w *os.File) error {
		_, err := w.Write(input)
		return err
	})
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.ReadFull(f, output)
	return err
}

func (p *Pool) receiveOutput(ctx context.Context, s *peer, a *assignment, r result) (*os.File, error) {
	return p.receiveFile(r.Bytes, func(w *os.File) error {
		sum := sha256.New()
		for offset := int64(0); offset < r.Bytes; {
			b, err := p.nextChunk(ctx, s, a, offset, r.Bytes)
			if err != nil {
				return err
			}
			if _, err := w.Write(b); err != nil {
				return errors.Join(ErrStorage, err)
			}
			sum.Write(b)
			offset += int64(len(b))
		}
		if hex.EncodeToString(sum.Sum(nil)) != r.SHA256 {
			return ErrProtocol
		}
		return ctx.Err()
	})
}
