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
	"strings"
	"time"
)

// HardwareBlocked describes the sandbox policy. Even if FFmpeg was built
// with QSV or NVENC, media children have no device access and no ioctl.
const HardwareBlocked = "device_access_blocked"

type Capabilities struct {
	LandlockABI    int      `json:"landlockAbi"`
	FFmpegVersion  string   `json:"ffmpegVersion"`
	FFprobeVersion string   `json:"ffprobeVersion"`
	Encoders       []string `json:"encoders"`
	HardwareStatus string   `json:"hardwareStatus"`
}

type sample struct {
	encoder string
	codec   string
	audio   bool
	flags   []string
}

var encoderTests = []sample{
	{encoder: "libx265", codec: "hevc", flags: []string{"-pix_fmt", "yuv420p10le", "-x265-params", "pools=none:frame-threads=1"}},
	{encoder: "libx264", codec: "h264"},
	{encoder: "libsvtav1", codec: "av1", flags: []string{"-svtav1-params", "lp=1", "-preset", "12"}},
	{encoder: "libaom-av1", codec: "av1", flags: []string{"-cpu-used", "8"}},
	{encoder: "libvpx-vp9", codec: "vp9"},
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
	for _, test := range encoderTests {
		if test.encoder == encoder {
			return test, true
		}
	}
	return sample{}, false
}

// ValidEncoders rejects claims outside the restricted preflight set, even
// from authenticated peers. A usable worker needs at least one video encoder.
func (c Capabilities) ValidEncoders() bool {
	if c.HardwareStatus != HardwareBlocked || len(c.Encoders) > len(encoderTests) {
		return false
	}
	video := false
	for i, name := range c.Encoders {
		test, ok := sampleFor(name)
		if !ok || slices.Contains(c.Encoders[:i], name) {
			return false
		}
		video = video || !test.audio
	}
	return video
}

// Preflight verifies the actual restricted binaries and performs small local
// encode/decode round trips. A compiled-in codec that fails to initialize is
// never advertised. Device access is deliberately absent from this sandbox.
func (e Engine) Preflight(ctx context.Context) (Capabilities, error) {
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
		err := e.testEncoder(ctx, test)
		if err != nil {
			if errors.Is(err, ErrEncode) || errors.Is(err, ErrInvalidMedia) {
				continue
			}
			return caps, err
		}
		caps.Encoders = append(caps.Encoders, test.encoder)
	}
	if !caps.ValidEncoders() {
		return caps, fmt.Errorf("%w: no verified video encoder", ErrUnavailable)
	}
	return caps, nil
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

func (e Engine) testEncoder(ctx context.Context, test sample) error {
	dir, err := os.MkdirTemp("", "squeezarr-check-")
	if err != nil {
		return ErrStorage
	}
	defer os.RemoveAll(dir)
	input := filepath.Join(dir, "input")
	// A few silent PCM samples or two black YUV420 frames.
	raw := make([]byte, 2*64*64*3/2)
	format := []string{"-f", "rawvideo", "-pixel_format", "yuv420p", "-video_size", "64x64"}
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
	args := append([]string{"-nostdin", "-v", "error", "-xerror", "-filter_threads", "1"}, format...)
	args = append(args, "-i", sourceName, "-c", test.encoder, "-threads", "1")
	args = append(args, test.flags...)
	args = append(args, "-f", "matroska", "-y", scratchName)
	err = e.encodeCommand().run(ctx, []*os.File{source, scratch}, 4<<20, args, io.Discard)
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
			PixelFormat string `json:"pix_fmt"`
			Frames      int    `json:"nb_read_frames,string"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(rawReport, &report); err != nil || len(report.Streams) != 1 {
		return ErrInvalidMedia
	}
	track := report.Streams[0]
	if track.Codec != test.codec || track.Frames < 1 || (test.encoder == "libx265" && track.PixelFormat != "yuv420p10le") {
		return ErrInvalidMedia
	}
	return nil
}
