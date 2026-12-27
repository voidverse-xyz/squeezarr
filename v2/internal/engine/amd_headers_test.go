package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"squeezarr/v2/internal/media"
)

func fileDigest(t *testing.T, f *os.File) [32]byte {
	t.Helper()
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, 1<<62)); err != nil {
		t.Fatal(err)
	}
	return [32]byte(h.Sum(nil))
}

// These independent checks operate exclusively on small synthetic fixtures.
// Read hvcC and the length-prefixed packets separately. A conversion to
// Annex B can inject initialization data and conceal missing packet headers.
func syntheticTool(t *testing.T, binary string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/usr/bin/"+binary, append([]string{"-v", "error"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil || stderr.Len() != 0 {
		t.Fatal(err, stderr.String())
	}
	return data
}

type parameterSets [3][]byte

func readHeaders(t *testing.T, f *os.File, video media.Stream, original bool) parameterSets {
	t.Helper()
	dump := syntheticTool(t, "ffprobe", "-select_streams", "v:0", "-show_entries", "stream=extradata", "-show_data", "-of", "default=nw=1:nk=1", f.Name())
	var config []byte
	for line := range strings.Lines(string(dump)) {
		_, row, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		raw, _, _ := strings.Cut(row, "  ")
		b, err := hex.DecodeString(strings.ReplaceAll(raw, " ", ""))
		if err != nil {
			t.Fatal(err)
		}
		config = append(config, b...)
	}
	if len(config) < 23 || config[0] != 1 || config[21]&3 != 3 {
		t.Fatal("unexpected hvcC")
	}
	var sets parameterSets
	take := func(buf *[]byte, n int) []byte {
		if n <= 0 || n > len(*buf) {
			t.Fatal("truncated HEVC")
		}
		b := (*buf)[:n]
		*buf = (*buf)[n:]
		return b
	}
	rest := config[23:]
	for range int(config[22]) {
		kind := take(&rest, 1)[0] & 63
		for range int(binary.BigEndian.Uint16(take(&rest, 2))) {
			nal := take(&rest, int(binary.BigEndian.Uint16(take(&rest, 2))))
			if len(nal) < 3 || nal[0]>>1 != kind {
				t.Fatal("bad hvcC array")
			}
			if kind >= 32 && kind <= 34 {
				if sets[kind-32] != nil {
					t.Fatal("duplicate configuration")
				}
				sets[kind-32] = nal
			}
		}
	}
	if len(rest) != 0 || sets[0] == nil || sets[1] == nil || sets[2] == nil {
		t.Fatal("missing VPS/SPS/PPS")
	}
	g, id, ok := parseSPS(sets[1])
	pps := spsBits{data: sets[2][2:]}
	if !ok || id != 0 || sets[0][2]>>4 != 0 || sets[1][2]>>4 != 0 || pps.ue() != 0 || pps.ue() != id || pps.invalid {
		t.Fatal("inconsistent parameter set IDs")
	}
	if g.width-g.left-g.right != video.Width || g.height-g.top-g.bottom != video.Height || g.depth != video.BitDepth || g.chroma != 1 {
		t.Fatal(g)
	}
	if video.Height == 1080 && (g.height != 1088 || g.bottom != 8) {
		t.Fatal("incorrect 1080 crop", g)
	}
	data := syntheticTool(t, "ffmpeg", "-xerror", "-i", f.Name(), "-map", "0:v:0", "-c", "copy", "-f", "data", "pipe:1")
	var counts [3]int
	slices := 0
	for len(data) > 0 {
		nal := take(&data, int(binary.BigEndian.Uint32(take(&data, 4))))
		kind := nal[0] >> 1
		if kind < 32 {
			if len(nal) < 3 || original && (counts[0] == 0 || counts[1] == 0 || counts[2] == 0) {
				t.Fatal("missing slice headers")
			}
			bits := spsBits{data: nal[2:]}
			bits.skip(1)
			if kind >= 16 && kind <= 23 {
				bits.skip(1)
			}
			if bits.ue() != 0 || bits.invalid {
				t.Fatal("unknown slice PPS")
			}
			slices++
		}
		if kind >= 32 && kind <= 34 {
			if !bytes.Equal(sets[kind-32], nal) {
				t.Fatalf("inconsistent NAL %d", kind)
			}
			counts[kind-32]++
		}
	}
	if slices == 0 || !original && counts != [3]int{} {
		t.Fatal("unexpected hvc1 headers or missing slices", counts)
	}
	t.Logf("coded %dx%d right/bottom crop %d/%d pixels, in-band VPS/SPS/PPS %v", g.width, g.height, g.right, g.bottom, counts)
	return sets
}

func checkAMDRemuxes(t *testing.T, e Engine, src *os.File, original media.Facts) {
	t.Helper()
	video := original.Streams[0]
	headers := readHeaders(t, src, video, true)
	pixels := func(f *os.File) []byte {
		return syntheticTool(t, "ffmpeg", "-xerror", "-i", f.Name(), "-map", "0:v:0", "-fps_mode", "passthrough", "-c:v", "rawvideo", "-threads", "1", "-f", "hash", "-hash", "sha256", "pipe:1")
	}
	digest := pixels(src)
	mp4 := newScratch(t)
	if err := mp4.Close(); err != nil {
		t.Fatal(err)
	}
	syntheticTool(t, "ffmpeg", "-xerror", "-i", src.Name(), "-map", "0:v:0", "-c", "copy", "-bsf:v", "hevc_mp4toannexb", "-tag:v", "hvc1", "-f", "mp4", "-y", mp4.Name())
	for _, f := range []*os.File{openSource(t, mp4.Name()), hlsMedia(t, src)} {
		facts := decode(t, e, f)
		if err := e.ValidateVideo(t.Context(), f, facts); err != nil {
			t.Fatal(err)
		}
		got := facts.Streams[0]
		tag := syntheticTool(t, "ffprobe", "-select_streams", "v:0", "-show_entries", "stream=codec_tag_string", "-of", "default=nw=1:nk=1", f.Name())
		if strings.TrimSpace(string(tag)) != "hvc1" || video.Transfer != got.Transfer || video.Primaries != got.Primaries || video.Space != got.Space || video.ColorRange != got.ColorRange {
			t.Fatal("remux tag or color changed", string(tag), video, got)
		}
		if video.Frames != got.Frames || video.TimelineHash != got.TimelineHash || video.Profile != got.Profile || video.PixelFormat != got.PixelFormat || !bytes.Equal(pixels(f), digest) {
			t.Fatalf("remux changed decoded frames %+v %+v", video, got)
		}
		after := readHeaders(t, f, video, false)
		for i, nal := range headers {
			if !bytes.Equal(after[i], nal) {
				t.Fatalf("remux changed NAL %d", i+32)
			}
		}
	}
	t.Logf("verified %d frames, %d-bit", video.Frames, video.BitDepth)
}
