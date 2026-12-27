package media

import (
	"errors"
	"math"
	"math/big"
	"slices"
	"strconv"
)

// A rejected output failed a configured policy. All other errors mean the
// monitor could not verify the media. Neither outcome authorizes replacement.
type rejection string

func (r rejection) Error() string { return string(r) }

func RejectedBy(err error) (string, bool) {
	var reason rejection
	if errors.As(err, &reason) {
		return string(reason), true
	}
	return "", false
}

// CheckSavings runs before a costly full decode. The caller supplies independent
// byte lengths plus whole-file SHA-256 digests for equal-length same-file checks.
func CheckSavings(plan Plan, source, output Facts) error {
	if source.Bytes <= 0 || output.Bytes <= 0 {
		return errors.New("invalid_media_size")
	}
	for _, filter := range plan.Filters {
		switch filter {
		case AcceptMinimalSize:
			if output.Bytes >= source.Bytes {
				return rejection(filter)
			}
		case SameFile:
			if source.Bytes == output.Bytes {
				if source.Digest == "" || output.Digest == "" {
					return errors.New("missing_digest")
				}
				if source.Digest == output.Digest {
					return rejection(filter)
				}
			}
		default:
			return errors.New("invalid_filters")
		}
	}

	saved := source.Bytes - output.Bytes
	if plan.MinSavingsBytes > 0 && saved < plan.MinSavingsBytes {
		return rejection("min_savings")
	}
	if plan.MinSavingsPercent > 0 {
		// Compare fractions directly. Multiplying a large library size by 100
		// or converting it to float64 can overflow or lose individual bytes.
		threshold, ok := new(big.Rat).SetString(strconv.FormatFloat(plan.MinSavingsPercent, 'f', -1, 64))
		if !ok {
			return errors.New("invalid_savings")
		}
		threshold.Quo(threshold, big.NewRat(100, 1))
		if big.NewRat(saved, source.Bytes).Cmp(threshold) < 0 {
			return rejection("min_savings")
		}
	}
	return nil
}

// Verify compares full, independently decoded reports and packet evidence.
// The caller must separately verify process success, ownership, storage health
// and stable file identities immediately before any publication.
func Verify(plan Plan, source, output Facts) error {
	if err := CheckSavings(plan, source, output); err != nil {
		return err
	}
	format, err := Muxer(plan.Extension)
	if err != nil || format != plan.Format || containerFamilyForMuxer(format) != output.Container {
		return errors.New("wrong_container")
	}
	if plan.RequireBT709 && (!confirmedBT709(source.Streams) || !confirmedBT709(output.Streams)) {
		return rejection("not_bt709")
	}
	if plan.RequireSDRH264 && !strictSDRH264(source.Streams) {
		return errors.New("strict_sdr_h264")
	}
	if source.DurationMS <= 0 || output.DurationMS <= 0 || !withinDuration(source.DurationMS, output.DurationMS) {
		return errors.New("duration_mismatch")
	}
	if !slices.Equal(source.Chapters, output.Chapters) {
		return errors.New("chapters_changed")
	}
	if len(source.Streams) == 0 || len(source.Streams) != len(output.Streams) {
		return errors.New("stream_count_mismatch")
	}
	tracks, err := expectedTracks(plan.Args, source.Streams)
	if err != nil {
		return err
	}
	video := false
	for i, t := range tracks {
		encoded := output.Streams[i]
		if t.input.Type == "video" && t.input.Disposition["attached_pic"] == 0 {
			if a := plan.Acceleration; a != nil && a.Codec == "hevc" && (a.BitDepth == 8 && encoded.Profile != "Main" || a.BitDepth == 10 && encoded.Profile != "Main 10") {
				return rejection("wrong_hevc_profile")
			}
			if plan.RequireBT709 && t.frameRate == 0 && (t.input.TimelineHash == "" ||
				t.input.TimelineHash != encoded.TimelineHash || t.input.Frames != encoded.Frames ||
				math.Abs(t.input.FrameRate-encoded.FrameRate) > 0.01) {
				return rejection("frame_timing")
			}
			video = true
		}
		if err := verifyTrack(t, encoded); err != nil {
			return err
		}
	}
	if !video {
		return errors.New("missing_video")
	}
	return nil
}

func containerFamilyForMuxer(format string) string {
	switch format {
	case "webm":
		return "matroska"
	case "mp4":
		return "mov"
	}
	return format
}

func withinDuration(source, output int64) bool {
	tolerance := max(int64(500), source/200)
	return source-output <= tolerance && output-source <= tolerance
}

func verifyTrack(t trackPlan, out Stream) error {
	in := t.input
	for _, s := range []Stream{in, out} {
		if s.Evidence != nil && s.Packets != 0 && s.Evidence.Packets != s.Packets {
			return errors.New("packet_evidence_mismatch")
		}
	}
	if in.Type != out.Type || in.Language != out.Language || !sameDisposition(in, out) ||
		in.Title != out.Title || in.AttachmentName != out.AttachmentName || in.MIMEType != out.MIMEType {
		return errors.New("stream_metadata_changed")
	}
	// Some muxers, including Matroska, may omit duration on individual
	// streams. Independent packet coverage can supply the missing value.
	duration := out.DurationMS
	if duration == 0 && out.Evidence != nil && out.Evidence.TimingKnown && out.Evidence.valid() {
		duration = int64(math.Round((out.Evidence.LastEnd - out.Evidence.FirstPTS) * 1000))
	}
	if in.DurationMS > 0 && (duration <= 0 || !withinDuration(in.DurationMS, duration)) {
		return errors.New("stream_duration_mismatch")
	}
	if t.encoder == "copy" {
		if in.Codec != out.Codec || in.DataHash != out.DataHash {
			return errors.New("copy_codec_changed")
		}
		if err := verifyCopy(in, out); err != nil {
			return err
		}
	} else if in.Type == "video" {
		if videoEncoders[t.encoder] != out.Codec {
			return errors.New("wrong_video_codec")
		}
	} else if in.Type == "audio" {
		if audioEncoders[t.encoder] != out.Codec {
			return errors.New("wrong_audio_codec")
		}
	}

	switch in.Type {
	case "video":
		if in.Disposition["attached_pic"] == 0 {
			return verifyVideo(t, out)
		}
	case "audio":
		if in.Frames <= 0 || out.Frames <= 0 {
			return errors.New("audio_decode_failed")
		}
		channels, layout, rate := in.Channels, in.ChannelLayout, in.SampleRate
		if t.channels != 0 {
			channels = t.channels
			layout = ""
		}
		if t.layout != "" {
			layout = t.layout
		}
		if t.sampleRate != 0 {
			rate = t.sampleRate
		}
		if channels <= 0 || out.Channels != channels || (layout != "" && out.ChannelLayout != layout) || rate <= 0 || out.SampleRate != rate {
			return errors.New("audio_layout_changed")
		}
		return verifyTiming(in, out, 0.1)
	}
	return nil
}

func sameDisposition(a, b Stream) bool {
	for key, value := range a.Disposition {
		if b.Disposition[key] != value {
			return false
		}
	}
	for key, value := range b.Disposition {
		if a.Disposition[key] != value {
			return false
		}
	}
	return true
}

func verifyCopy(in, out Stream) error {
	if in.Type == "attachment" {
		if in.DataHash == "" {
			return errors.New("missing_attachment_hash")
		}
		return nil
	}
	if in.Packets == 0 && out.Packets == 0 && in.Evidence == nil && out.Evidence == nil && in.Type == "subtitle" {
		// Both reports must prove an empty subtitle track independently.
		return errors.New("missing_subtitle_evidence")
	}
	if in.Evidence == nil || out.Evidence == nil || !in.Evidence.valid() || !out.Evidence.valid() {
		return errors.New("missing_packet_evidence")
	}
	if in.Evidence.Hash != out.Evidence.Hash || in.Evidence.Packets != out.Evidence.Packets {
		return errors.New("copy_payload_changed")
	}
	if in.Type == "subtitle" {
		return verifyTiming(in, out, 0.05)
	}
	return nil
}

func verifyVideo(t trackPlan, out Stream) error {
	in := t.input
	if in.Width <= 0 || in.Height <= 0 || in.Width != out.Width || in.Height != out.Height {
		return errors.New("video_dimensions_changed")
	}
	if in.SampleAspect != "" && in.SampleAspect != "N/A" && in.SampleAspect != out.SampleAspect {
		return errors.New("video_aspect_changed")
	}
	format := t.pixelFormat
	if format == "" {
		format = in.PixelFormat
		if in.BitDepth <= 0 || in.BitDepth != out.BitDepth {
			return errors.New("video_depth_changed")
		}
	}
	if format == "" || out.BitDepth <= 0 || decodedFormat(out.PixelFormat) != decodedFormat(format) || out.BitDepth != pixelDepth(format) {
		return errors.New("wrong_pixel_format")
	}
	if t.encoder == "copy" && (out.PixelFormat != in.PixelFormat || out.BitDepth != in.BitDepth) {
		return errors.New("copy_video_changed")
	}
	if in.Transfer != out.Transfer || in.Primaries != out.Primaries || in.Space != out.Space ||
		(in.ColorRange != "" && in.ColorRange != out.ColorRange) ||
		classifyColor(in) != classifyColor(out) || !slices.Equal(in.SideData, out.SideData) ||
		in.SideDataHash != out.SideDataHash || (len(in.SideData) != 0 && in.SideDataHash == "") {
		return errors.New("video_color_changed")
	}
	if in.Frames <= 0 || out.Frames <= 0 {
		return errors.New("video_decode_failed")
	}
	rate := in.FrameRate
	expected := float64(in.Frames)
	if t.frameRate > 0 {
		rate = t.frameRate
		if math.Abs(out.FrameRate-rate) > 0.01 {
			return errors.New("wrong_frame_rate")
		}
		expected = math.Round(float64(in.DurationMS) * rate / 1000)
		if in.DurationMS == 0 && in.Evidence != nil {
			expected = math.Round((in.Evidence.LastEnd - in.Evidence.FirstPTS) * rate)
		}
	}
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) || math.Abs(expected-float64(out.Frames)) > 1 {
		return errors.New("frame_count_mismatch")
	}
	return verifyTiming(in, out, 1/rate+0.005)
}

// Hardware encoders accept interleaved chroma planes. FFprobe normally
// describes the equivalent planar format after software decoding.
func decodedFormat(format string) string {
	switch format {
	case "nv12":
		return "yuv420p"
	case "p010le":
		return "yuv420p10le"
	}
	return format
}

// Comparable start and end timestamps plus the largest gap catch truncation
// and internal discontinuities even when the container reports a full duration.
func verifyTiming(in, out Stream, tolerance float64) error {
	a, b := in.Evidence, out.Evidence
	if a == nil || b == nil || !a.valid() || !b.valid() || !a.TimingKnown || !b.TimingKnown {
		return errors.New("missing_timing_evidence")
	}
	if math.Abs(a.FirstPTS-b.FirstPTS) > tolerance || math.Abs(a.LastPTS-b.LastPTS) > tolerance ||
		math.Abs(a.LastEnd-b.LastEnd) > tolerance || b.MaxGap > a.MaxGap+tolerance {
		return errors.New("timing_mismatch")
	}
	return nil
}
