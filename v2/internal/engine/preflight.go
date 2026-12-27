package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"squeezarr/v2/internal/media"
)

type sample struct {
	encoder string
	codec   string
	audio   bool
	depth   int
	device  hardware
}

var encoderTests = []sample{
	{encoder: "libx265", codec: "hevc", depth: 8},
	{encoder: "libx264", codec: "h264", depth: 8},
	{encoder: "libsvtav1", codec: "av1", depth: 8},
	{encoder: "libaom-av1", codec: "av1", depth: 8},
	{encoder: "libvpx-vp9", codec: "vp9", depth: 8},
	{encoder: "libvpx", codec: "vp8"},
	{encoder: "mpeg4", codec: "mpeg4"},
	{encoder: "mpeg2video", codec: "mpeg2video"},
	{encoder: "aac", codec: "aac", audio: true},
	{encoder: "libopus", codec: "opus", audio: true},
	{encoder: "flac", codec: "flac", audio: true},
	{encoder: "libmp3lame", codec: "mp3", audio: true},
	{encoder: "ac3", codec: "ac3", audio: true},
	{encoder: "eac3", codec: "eac3", audio: true},
	{encoder: "libvorbis", codec: "vorbis", audio: true},
	{encoder: "alac", codec: "alac", audio: true},
}

func sampleFor(encoder string) (sample, bool) {
	if media.Backend(encoder) != "cpu" {
		return sample{encoder: encoder, codec: media.Codec(encoder), depth: 8}, true
	}
	for _, test := range encoderTests {
		if test.encoder == encoder {
			return test, true
		}
	}
	return sample{}, false
}

func (test sample) depths() []int {
	if test.depth == 0 || test.codec == "h264" {
		return []int{test.depth}
	}
	return []int{8, 10}
}

// Preflight verifies the actual restricted binaries and performs small local
// encode/decode round trips. A compiled-in codec that fails to initialize is
// never advertised. GPU checks are optional and use the same launcher as jobs.
func (e Engine) Preflight(ctx context.Context) (Capabilities, error) {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	caps := Capabilities{Encoders: []string{}, HardwareStatus: HardwareBlocked}
	if err := ctx.Err(); err != nil {
		return caps, err
	}
	if os.Geteuid() == 0 {
		return caps, fmt.Errorf("%w: running as root", ErrIsolation)
	}
	abi, err := landlockVersion()
	caps.LandlockABI = abi
	if err != nil {
		return caps, fmt.Errorf("%w: %v", ErrIsolation, err)
	}
	if caps.FFprobeVersion, err = e.probeCommand().version(ctx); err != nil {
		return caps, fmt.Errorf("ffprobe: %w", err)
	}
	if caps.FFmpegVersion, err = e.encodeCommand().version(ctx); err != nil {
		return caps, fmt.Errorf("ffmpeg: %w", err)
	}
	for _, test := range encoderTests {
		for _, depth := range test.depths() {
			test.depth = depth
			var format media.Format
			err := e.testEncoder(ctx, test, &format)
			if err != nil {
				if _, rejected := media.RejectedBy(err); rejected || errors.Is(err, ErrEncode) || errors.Is(err, ErrInvalidMedia) {
					continue
				}
				return caps, err
			}
			if depth != 0 {
				caps.Software = append(caps.Software, format)
			}
			caps.advertise(test.encoder)
		}
	}
	if err := ctx.Err(); err != nil {
		return caps, err
	}
	gpuCtx, stop := context.WithTimeout(ctx, 25*time.Second)
	defer stop()
	caps.checkHardware(gpuCtx, discover(), e.testEncoder)
	if err := parent.Err(); err != nil {
		return caps, err
	}
	if !caps.ValidEncoders() {
		return caps, fmt.Errorf("%w: no verified video encoder", ErrUnavailable)
	}
	return caps, nil
}

func (c *Capabilities) advertise(encoder string) {
	if !slices.Contains(c.Encoders, encoder) {
		c.Encoders = append(c.Encoders, encoder)
	}
}

func (c *Capabilities) checkHardware(ctx context.Context, devices []gpu, probe func(context.Context, sample, *media.Format) error) {
	limit, err := strconv.Atoi(os.Getenv("SQUEEZARR_GPU_SLOTS"))
	if err != nil || limit < 1 || limit > maxGPUSlots {
		limit = 1
	}
	for _, g := range devices {
		d := g.device
		d.Model = g.model()
		d.Limit = limit
		d.Formats = []media.Format{}
		switch {
		case c.LandlockABI < 5:
			d.Errors = []string{"isolation_unavailable"}
		case !g.accessible:
			d.Errors = []string{HardwareBlocked}
		default:
			if c.HardwareStatus == HardwareBlocked {
				c.HardwareStatus = HardwareFailed
			}
			for _, name := range media.HardwareEncoders() {
				backend := media.Backend(name)
				if !g.supports(backend) {
					continue
				}
				test, _ := sampleFor(name)
				test.device = hardware{d.ID, backend}
				for _, depth := range test.depths() {
					if ctx.Err() != nil {
						break
					}
					test.depth = depth
					var format media.Format
					trial, cancel := context.WithTimeout(ctx, 4*time.Second)
					err := probe(trial, test, &format)
					cancel()
					if err != nil {
						d.Errors = append(d.Errors, fmt.Sprintf("%s:%d:%s", name, depth, trialFailure(err)))
						continue
					}
					c.advertise(name)
					d.Formats = append(d.Formats, format)
					c.HardwareStatus = HardwareVerified
				}
			}
			if ctx.Err() != nil {
				d.Errors = append(d.Errors, "probe_timeout")
			}
		}
		c.Devices = append(c.Devices, d)
	}
}

func trialReason(code string) bool {
	switch code {
	case "hevc_sps_conflict", "hevc_sps_invalid", "wrong_hevc_profile", "frame_geometry", "frame_format", "frame_color", "frame_timing", "frame_verification",
		"hardware_init", "device_access_blocked", "isolation_unavailable", "encoder_timeout", "decoder_failed", "encoder_failed", "storage_failed", "tool_unavailable", "output_limit":
		return true
	}
	return false
}

func trialFailure(err error) string {
	if code, ok := media.RejectedBy(err); ok && trialReason(code) {
		return code
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "encoder_timeout"
	case errors.Is(err, ErrIsolation):
		return "isolation_unavailable"
	case errors.Is(err, errDevicePermission):
		return HardwareBlocked
	case errors.Is(err, errHardwareInit):
		return "hardware_init"
	case errors.Is(err, ErrUnavailable):
		return "tool_unavailable"
	case errors.Is(err, ErrStorage):
		return "storage_failed"
	case errors.Is(err, ErrOutputLimit):
		return "output_limit"
	case errors.Is(err, ErrInvalidMedia):
		return "decoder_failed"
	default:
		return "encoder_failed"
	}
}

func (c command) version(ctx context.Context) (string, error) {
	output := &boundedBuffer{remaining: 64 << 10}
	if err := c.run(ctx, nil, 0, []string{"-version"}, output); err != nil {
		return "", err
	}
	prefix := "ffmpeg version "
	if c.probe {
		prefix = "ffprobe version "
	}
	rest, ok := strings.CutPrefix(output.buf.String(), prefix)
	version, _, _ := strings.Cut(rest, " ")
	if !ok || len(version) < 1 || len(version) > 120 || strings.ContainsAny(version, "\r\n") {
		return "", ErrUnavailable
	}
	return version, nil
}

func (e Engine) testEncoder(ctx context.Context, test sample, observed *media.Format) error {
	dir, err := os.MkdirTemp("", "squeezarr-check-")
	if err != nil {
		return ErrStorage
	}
	defer os.RemoveAll(dir)
	input := filepath.Join(dir, "input")
	// A few silent PCM samples or two black YUV420 frames.
	gpu := test.device.id != ""
	width, height := 64, 64
	if gpu {
		width, height = 256, 144
		// Trigger hardware surface alignment while retaining a 1080-line
		// display window. Small aligned samples cannot expose this fault.
		if test.codec == "hevc" {
			width, height = 1920, 1080
		}
	}
	raw := make([]byte, 2*width*height*3/2)
	format := []string{"-f", "rawvideo", "-pixel_format", "yuv420p", "-video_size", fmt.Sprintf("%dx%d", width, height)}
	if test.audio {
		format = []string{"-f", "s16le", "-ar", "48000", "-ac", "2"}
	}
	if err := os.WriteFile(input, raw, 0600); err != nil {
		return ErrStorage
	}
	source, err := os.Open(input)
	if err != nil {
		return ErrStorage
	}
	defer source.Close()

	out := filepath.Join(dir, "output")
	scratch, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return ErrStorage
	}
	const limit = 4 << 20
	if gpu {
		typed := append([]string{"-map", "0", "-c", "copy"}, media.VideoFlags(test.encoder, test.depth)...)
		plan := Plan{DeviceID: test.device.id, Flags: typed, MaxBytes: limit, Format: "matroska"}
		flags, hardware, parseErr := media.EncoderArgs(typed)
		if parseErr != nil || !hardware {
			scratch.Close()
			return ErrInvalidPlan
		}
		err = e.encodeVideo(ctx, source, scratch, plan, test.device, flags, format, io.Discard)
	} else {
		args := append([]string{"-nostdin", "-v", "error", "-xerror", "-filter_threads", "1"}, format...)
		args = append(args, "-i", sourceName)
		if test.depth > 0 {
			args = append(args, media.VideoFlags(test.encoder, test.depth)...)
		} else {
			args = append(args, "-c", test.encoder)
		}
		args = append(args, "-threads", "1", "-f", "matroska", "-y", scratchName)
		err = e.encodeCommand().run(ctx, []*os.File{source, scratch}, limit, args, io.Discard)
	}
	closeErr := scratch.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return ErrStorage
	}

	encoded, err := os.Open(out)
	if err != nil {
		return ErrStorage
	}
	defer encoded.Close()
	rawReport, err := e.Probe(ctx, encoded, true)
	if err != nil {
		return err
	}
	var report struct {
		Streams []struct {
			Codec       string `json:"codec_name"`
			Profile     string `json:"profile"`
			PixelFormat string `json:"pix_fmt"`
			Frames      int    `json:"nb_read_frames,string"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(rawReport, &report); err != nil || len(report.Streams) != 1 {
		return ErrInvalidMedia
	}
	track := report.Streams[0]
	if track.Codec != test.codec || track.Frames < 1 {
		return ErrInvalidMedia
	}
	if test.depth != 0 {
		facts, err := media.ParseProbe(rawReport)
		if err != nil {
			return ErrInvalidMedia
		}
		if facts.Width != width || facts.Height != height {
			return media.RejectReason("frame_geometry")
		}
		if err := e.ValidateVideo(ctx, encoded, facts); err != nil {
			return err
		}
		*observed = media.Format{Encoder: test.encoder, Backend: media.Backend(test.encoder), BitDepth: test.depth, PixelFormat: track.PixelFormat, Profile: track.Profile}
		if track.Frames != 2 {
			return media.RejectReason("frame_verification")
		}
		if facts.BitDepth != test.depth || (test.depth == 8 && track.PixelFormat != "yuv420p") || (test.depth == 10 && track.PixelFormat != "yuv420p10le") {
			return media.RejectReason("frame_format")
		}
		if !media.ValidFormat(*observed) {
			if test.codec == "hevc" {
				return media.RejectReason("wrong_hevc_profile")
			}
			return ErrInvalidMedia
		}
	}
	return nil
}
