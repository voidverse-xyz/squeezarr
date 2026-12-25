package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"os"
	"slices"
	"strconv"
	"strings"

	"squeezarr/v2/internal/media"
)

// PacketEvidence reduces a streaming FFprobe report to a bounded summary per
// track. Payload hashes follow decoder order for copy verification, while the
// separate timestamp summary accounts for B-frame presentation order.
func (e Engine) PacketEvidence(ctx context.Context, source *os.File) (map[int]media.PacketEvidence, error) {
	ctx, cancel := context.WithTimeout(ctx, verificationTimeout)
	defer cancel()
	args := []string{
		"-v", "error", "-protocol_whitelist", "file", "-show_packets",
		"-show_data_hash", "sha256",
		"-show_entries", "packet=stream_index,data_hash,pts_time,duration_time:packet_side_data=",
		"-of", "default", sourceName,
	}
	parser := packetParser{streams: make(map[int]*packetStream)}
	output := lineWriter{consume: parser.accept}
	err := e.probeCommand().run(ctx, []*os.File{source}, 0, args, &output)
	if err != nil {
		return nil, err
	}
	if len(output.partial) > 0 || parser.inPacket || len(parser.streams) == 0 {
		return nil, ErrInvalidMedia
	}

	result := make(map[int]media.PacketEvidence, len(parser.streams))
	for index, stream := range parser.streams {
		for len(stream.pending) > 0 {
			stream.emit()
		}
		stream.evidence.Hash = hex.EncodeToString(stream.digest.Sum(nil))
		result[index] = stream.evidence
	}
	return result, nil
}

type packetParser struct {
	streams  map[int]*packetStream
	inPacket bool
	index    int
	pts      float64
	hasPTS   bool
	duration float64
	dataHash []byte
}

func (p *packetParser) accept(line string) error {
	switch line {
	case "[PACKET]":
		if p.inPacket {
			return ErrInvalidMedia
		}
		*p = packetParser{streams: p.streams, inPacket: true, index: -1}
		return nil
	case "[/PACKET]":
		if !p.inPacket || p.index < 0 || len(p.dataHash) != sha256.Size {
			return ErrInvalidMedia
		}
		p.inPacket = false
		stream := p.streams[p.index]
		if stream == nil {
			stream = &packetStream{digest: sha256.New(), evidence: media.PacketEvidence{TimingKnown: true}}
			p.streams[p.index] = stream
		}
		stream.add(p)
		return nil
	}
	if !p.inPacket {
		return ErrInvalidMedia
	}
	key, value, _ := strings.Cut(line, "=")
	switch key {
	case "stream_index":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 || n >= 1024 {
			return ErrInvalidMedia
		}
		p.index = n
	case "data_hash":
		raw, ok := strings.CutPrefix(value, "SHA256:")
		if !ok || len(raw) != 2*sha256.Size {
			return ErrInvalidMedia
		}
		p.dataHash, _ = hex.DecodeString(raw)
	case "pts_time":
		p.pts, p.hasPTS = number(value)
	case "duration_time":
		p.duration, _ = number(value)
	}
	return nil
}

type timestamp struct {
	pts      float64
	duration float64
}

type packetStream struct {
	digest   hash.Hash
	evidence media.PacketEvidence
	pending  []timestamp
	started  bool
}

func (s *packetStream) add(packet *packetParser) {
	s.digest.Write(packet.dataHash)
	s.evidence.Packets++
	if !packet.hasPTS {
		s.evidence.TimingKnown = false
		return
	}
	// Hold only a small presentation window. A track with deeper reordering
	// cannot provide trustworthy gap evidence and is flagged below.
	const reorderWindow = 64
	current := timestamp{pts: packet.pts, duration: max(packet.duration, 0)}
	pos := len(s.pending)
	for pos > 0 && s.pending[pos-1].pts > current.pts {
		pos--
	}
	s.pending = slices.Insert(s.pending, pos, current)
	if len(s.pending) > reorderWindow {
		s.emit()
	}
}

func (s *packetStream) emit() {
	frame := s.pending[0]
	s.pending = slices.Delete(s.pending, 0, 1)
	if !s.started {
		s.evidence.FirstPTS = frame.pts
		s.started = true
	} else if frame.pts < s.evidence.LastPTS {
		s.evidence.TimingKnown = false
	} else {
		s.evidence.MaxGap = max(s.evidence.MaxGap, frame.pts-s.evidence.LastPTS)
	}
	s.evidence.LastPTS = frame.pts
	s.evidence.LastEnd = frame.pts + frame.duration
}
