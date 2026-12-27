package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"math"
	"os"

	"squeezarr/v2/internal/media"
)

// Count frames and inspect them during the same decode. Only the reduced
// stream report, never the unbounded array of frames, reaches the catalog.
func (e Engine) probeDecoded(ctx context.Context, source *os.File, args []string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, verificationTimeout)
	defer cancel()
	args = append(args, "-count_frames", "-count_packets", "-show_frames", "-show_entries",
		"frame=media_type,stream_index,best_effort_timestamp_time,width,height,pix_fmt,color_space,color_transfer,color_primaries,color_range,sample_aspect_ratio:frame_side_data=side_data_type", sourceName)
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := e.probeCommand().run(ctx, []*os.File{source}, 0, args, w)
		w.Close()
		done <- err
	}()
	raw, parseErr := reduceFrames(r)
	r.Close()
	err := <-done
	if err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return nil, err
	}
	return raw, parseErr
}

func reduceFrames(r io.Reader) (json.RawMessage, error) {
	const frameLimit = 128 << 10
	invalid := media.RejectReason("frame_verification")
	input := &io.LimitedReader{R: r, N: frameLimit}
	dec := json.NewDecoder(input)
	next := func(expect any) bool { got, err := dec.Token(); return err == nil && got == expect }
	if !next(json.Delim('{')) || !next("frames") || !next(json.Delim('[')) {
		return nil, invalid
	}
	videos := map[int]*decodedTrack{}
	for dec.More() {
		input.N = frameLimit
		var f decodedFrame
		if dec.Decode(&f) != nil {
			return nil, invalid
		}
		if f.Kind != "video" {
			continue
		}
		if f.Index == nil || *f.Index < 0 || *f.Index >= 1024 {
			return nil, invalid
		}
		t := videos[*f.Index]
		if t == nil {
			t = &decodedTrack{digest: sha256.New()}
			videos[*f.Index] = t
		}
		if err := t.observe(f); err != nil {
			return nil, err
		}
	}
	input.N = probeLimit
	if !next(json.Delim(']')) {
		return nil, invalid
	}
	report := map[string]json.RawMessage{}
	for dec.More() {
		k, err := dec.Token()
		name, ok := k.(string)
		if err != nil || !ok || name == "frames" || report[name] != nil || len(report) >= 16 {
			return nil, invalid
		}
		var section json.RawMessage
		if dec.Decode(&section) != nil {
			return nil, invalid
		}
		report[name] = section
	}
	if !next(json.Delim('}')) || dec.Decode(new(any)) != io.EOF || input.N == 0 {
		return nil, invalid
	}
	timelines := map[int]string{}
	for index, track := range videos {
		timelines[index] = hex.EncodeToString(track.digest.Sum(nil))
	}
	report["decoded_timelines"], _ = json.Marshal(timelines)
	raw, err := json.Marshal(report)
	if err != nil || len(raw) > probeLimit {
		return nil, invalid
	}
	if len(videos) == 0 {
		// Audio-only startup probes have no primary video.
		var tracks []struct {
			Kind string `json:"codec_type"`
		}
		if json.Unmarshal(report["streams"], &tracks) != nil || len(tracks) != 1 || tracks[0].Kind != "audio" {
			return nil, invalid
		}
		return raw, nil
	}
	facts, err := media.ParseProbe(raw)
	if err != nil {
		return nil, invalid
	}
	for _, s := range facts.Streams {
		if s.Type != "video" {
			continue
		}
		track := videos[s.Index]
		delete(videos, s.Index)
		if s.Disposition["attached_pic"] != 0 {
			continue
		}
		if track == nil || track.count != s.Frames {
			return nil, invalid
		}
		if err := track.check(s); err != nil {
			return nil, err
		}
	}
	if len(videos) != 0 {
		return nil, invalid
	}
	return raw, nil
}

type decodedFrame struct {
	Index     *int   `json:"stream_index"`
	Kind      string `json:"media_type"`
	Time      string `json:"best_effort_timestamp_time"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Format    string `json:"pix_fmt"`
	Aspect    string `json:"sample_aspect_ratio"`
	Transfer  string `json:"color_transfer"`
	Primaries string `json:"color_primaries"`
	Space     string `json:"color_space"`
	Range     string `json:"color_range"`
	SideData  []struct {
		Kind string `json:"side_data_type"`
	} `json:"side_data_list"`
}

type decodedTrack struct {
	first  decodedFrame
	start  int64
	digest hash.Hash
	count  int64
	last   float64
	hdr    bool
	err    error
}

func (t *decodedTrack) observe(f decodedFrame) error {
	// Defer a timing failure until we know if this is just attached artwork.
	pts, ok := number(f.Time)
	if !ok || math.Abs(pts) > 1e12 || t.count > 0 && pts <= t.last {
		t.err = media.RejectReason("frame_timing")
	}
	// Matroska normally represents PTS in milliseconds. Compare ordered
	// presentation times relative to the first frame, preserving VFR gaps.
	us := int64(math.Round(pts * 1e6))
	if t.count == 0 {
		t.start = us
	}
	var elapsed [8]byte
	binary.BigEndian.PutUint64(elapsed[:], uint64((us-t.start+500)/1000))
	t.digest.Write(elapsed[:])
	t.last = pts
	for _, side := range f.SideData {
		if media.StreamColor(media.Stream{Type: "video", SideData: []string{side.Kind}}) == "hdr" {
			t.hdr = true
		}
	}
	f.SideData = nil
	if t.count == 0 {
		t.first = f
	}
	t.count++
	return t.matches(f)
}

func (t *decodedTrack) matches(f decodedFrame) error {
	a := t.first
	if f.Width <= 0 || f.Height <= 0 || f.Width != a.Width || f.Height != a.Height || f.Aspect != a.Aspect {
		return media.RejectReason("frame_geometry")
	}
	if f.Format == "" || f.Format != a.Format {
		return media.RejectReason("frame_format")
	}
	if f.Transfer != a.Transfer || f.Primaries != a.Primaries || f.Space != a.Space || f.Range != a.Range {
		return media.RejectReason("frame_color")
	}
	return nil
}

func (t *decodedTrack) check(s media.Stream) error {
	if t.err != nil {
		return t.err
	}
	if s.BitDepth <= 0 {
		return media.RejectReason("frame_format")
	}
	if t.hdr && media.StreamColor(s) != "hdr" {
		return media.RejectReason("frame_color")
	}
	// Unspecified container SAR is rendered as square by some decoders.
	if (s.SampleAspect == "" || s.SampleAspect == "N/A") && t.first.Aspect == "1:1" {
		s.SampleAspect = "1:1"
	}
	return t.matches(decodedFrame{Width: s.Width, Height: s.Height, Format: s.PixelFormat, Aspect: s.SampleAspect, Transfer: s.Transfer, Primaries: s.Primaries, Space: s.Space, Range: s.ColorRange})
}
