// Package media interprets probe data, selects profiles and verifies encodes.
// Filesystem operations, process execution and publication belong to the caller.
package media

import (
	"errors"
	"math"
)

// Facts combines the primary video summary used by the catalog with per-track
// evidence used by verification. Zero for a positive measurement means unknown.
type Facts struct {
	Bytes      int64     `json:"bytes,string"`
	DurationMS int64     `json:"durationMs"`
	Bitrate    int64     `json:"bitrate"`
	Container  string    `json:"container"`
	Codec      string    `json:"codec"`
	Width      int       `json:"width"`
	Height     int       `json:"height"`
	BitDepth   int       `json:"bitDepth"`
	Color      string    `json:"color"`
	Streams    []Stream  `json:"streams"`
	Chapters   []Chapter `json:"chapters,omitempty"`
	Digest     string    `json:"digest,omitempty"`
}

type Stream struct {
	TimelineHash   string          `json:"timelineHash,omitempty"`
	Profile        string          `json:"profile,omitempty"`
	Index          int             `json:"index"`
	Type           string          `json:"type"`
	Codec          string          `json:"codec"`
	Language       string          `json:"language,omitempty"`
	Title          string          `json:"title,omitempty"`
	AttachmentName string          `json:"attachmentName,omitempty"`
	MIMEType       string          `json:"mimeType,omitempty"`
	Width          int             `json:"width,omitempty"`
	Height         int             `json:"height,omitempty"`
	BitDepth       int             `json:"bitDepth,omitempty"`
	PixelFormat    string          `json:"pixelFormat,omitempty"`
	Transfer       string          `json:"transfer,omitempty"`
	Primaries      string          `json:"primaries,omitempty"`
	Space          string          `json:"space,omitempty"`
	ColorRange     string          `json:"colorRange,omitempty"`
	SampleAspect   string          `json:"sampleAspect,omitempty"`
	SideData       []string        `json:"sideData,omitempty"`
	SideDataHash   string          `json:"sideDataHash,omitempty"`
	Disposition    map[string]int  `json:"disposition,omitempty"`
	Channels       int             `json:"channels,omitempty"`
	ChannelLayout  string          `json:"channelLayout,omitempty"`
	SampleRate     int64           `json:"sampleRate,omitempty"`
	FrameRate      float64         `json:"frameRate,omitempty"`
	DurationMS     int64           `json:"durationMs,omitempty"`
	Frames         int64           `json:"frames,omitempty"`
	Packets        int64           `json:"packets,omitempty"`
	DataHash       string          `json:"dataHash,omitempty"`
	Evidence       *PacketEvidence `json:"evidence,omitempty"`
}

type Chapter struct {
	StartMS int64  `json:"startMs"`
	EndMS   int64  `json:"endMs"`
	Title   string `json:"title,omitempty"`
}

// PacketEvidence is collected separately from the bounded JSON report.
// Timestamps are in presentation order, in seconds, including any start offset.
type PacketEvidence struct {
	Hash        string  `json:"hash"`
	FirstPTS    float64 `json:"firstPts"`
	LastPTS     float64 `json:"lastPts"`
	LastEnd     float64 `json:"lastEnd"`
	MaxGap      float64 `json:"maxGap"`
	Packets     int64   `json:"packets"`
	TimingKnown bool    `json:"timingKnown"`
}

func (e PacketEvidence) valid() bool {
	if e.Packets <= 0 || e.Hash == "" {
		return false
	}
	if !e.TimingKnown {
		return true
	}
	for _, t := range []float64{e.FirstPTS, e.LastPTS, e.LastEnd, e.MaxGap} {
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return false
		}
	}
	return e.FirstPTS <= e.LastPTS && e.LastPTS <= e.LastEnd && e.MaxGap >= 0
}

// AttachPacketEvidence joins by the stream index reported by FFprobe. A missing
// track or disagreeing packet count can indicate a partial read or source edit.
func AttachPacketEvidence(facts *Facts, evidence map[int]PacketEvidence) error {
	if facts == nil || len(facts.Streams) == 0 {
		return errors.New("missing_streams")
	}
	matched := 0
	for _, s := range facts.Streams {
		e, ok := evidence[s.Index]
		if !ok && s.Packets == 0 && s.Type != "audio" && s.Type != "video" {
			continue
		}
		if !ok || !e.valid() || (s.Packets != 0 && s.Packets != e.Packets) {
			return errors.New("packet_evidence_mismatch")
		}
		matched++
	}
	if matched != len(evidence) {
		return errors.New("unexpected_packet_stream")
	}
	for i := range facts.Streams {
		s := &facts.Streams[i]
		s.Evidence = nil
		if e, ok := evidence[s.Index]; ok {
			s.Evidence = &e
		}
	}
	return nil
}
