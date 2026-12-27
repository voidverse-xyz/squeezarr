package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"strconv"

	"squeezarr/v2/internal/media"
)

// ValidateVideo follows Probe(true), which checked every decoded frame.
// Export initialization data as well as in-band SPS NAL units. A decoder
// alone may silently replace one definition with the other.
func (e Engine) ValidateVideo(ctx context.Context, source *os.File, facts media.Facts) error {
	ctx, cancel := context.WithTimeout(ctx, verificationTimeout)
	defer cancel()
	for _, s := range facts.Streams {
		if s.Type != "video" || s.Disposition["attached_pic"] != 0 || s.Codec != "hevc" {
			continue
		}
		args := []string{"-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file", "-i", sourceName,
			"-map", "0:" + strconv.Itoa(s.Index), "-c", "copy", "-bsf:v", "hevc_mp4toannexb,dump_extra,filter_units=pass_types=33", "-f", "hevc", "pipe:1"}
		parser := spsStream{track: s}
		cmd := e.encodeCommand()
		cmd.probe = true
		if err := cmd.run(ctx, []*os.File{source}, 0, args, &parser); err != nil {
			if errors.Is(err, ErrInvalidMedia) {
				return media.RejectReason("hevc_sps_invalid")
			}
			return err
		}
		if err := parser.finish(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Annex B can split start codes at any pipe boundary. Retain one bounded
// SPS at a time and only the first definition of its geometry.
type spsStream struct {
	track       media.Stream
	started     bool
	zeros       int
	unit        []byte
	first       *hevcGeometry
	definitions [16]*[sha256.Size]byte
}

func (p *spsStream) Write(data []byte) (int, error) {
	for i, b := range data {
		if b == 0 {
			p.zeros++
			if p.zeros > 65536 {
				return i, media.RejectReason("hevc_sps_invalid")
			}
			continue
		}
		if b == 1 && p.zeros >= 2 {
			if p.started {
				if err := p.consume(); err != nil {
					return i, err
				}
			}
			p.started = true
			p.zeros = 0
			p.unit = p.unit[:0]
			continue
		}
		if !p.started || len(p.unit)+p.zeros >= 65536 {
			return i, media.RejectReason("hevc_sps_invalid")
		}
		for p.zeros > 0 {
			p.unit = append(p.unit, 0)
			p.zeros--
		}
		p.unit = append(p.unit, b)
	}
	return len(data), nil
}

func (p *spsStream) consume() error {
	g, id, ok := parseSPS(p.unit)
	if !ok {
		return media.RejectReason("hevc_sps_invalid")
	}
	// Redefining the same ID can change profile or VUI without altering
	// the displayed dimensions. A remuxer may retain either definition.
	hash := sha256.Sum256(p.unit)
	if previous := p.definitions[id]; previous != nil && hash != *previous {
		return media.RejectReason("hevc_sps_conflict")
	}
	p.definitions[id] = &hash
	if p.first != nil && g != *p.first {
		return media.RejectReason("hevc_sps_conflict")
	}
	if g.width-g.left-g.right != p.track.Width || g.height-g.top-g.bottom != p.track.Height || g.depth != p.track.BitDepth {
		return media.RejectReason("hevc_sps_conflict")
	}
	p.first = &g
	return nil
}

func (p *spsStream) finish() error {
	if !p.started {
		return media.RejectReason("hevc_sps_invalid")
	}
	return p.consume()
}
