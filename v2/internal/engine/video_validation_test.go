package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"squeezarr/v2/internal/media"
)

func TestDecodedFrames(t *testing.T) {
	src := `{"media_type":"video","stream_index":0,"best_effort_timestamp_time":"0.000000","width":1920,"height":1080,"pix_fmt":"yuv420p","color_space":"bt709","sample_aspect_ratio":"1:1"}`
	report := func(frame string) string {
		return `{"frames":[` + src + `,` + frame + `],"streams":[{"codec_type":"video","codec_name":"hevc","index":0,"width":1920,"height":1080,"pix_fmt":"yuv420p","color_space":"bt709","sample_aspect_ratio":"1:1","nb_read_frames":"2"}]}`
	}
	next := strings.Replace(src, "0.000000", "0.041708", 1)
	for _, tc := range []struct{ old, new, reason string }{
		{"1080", "1088", "frame_geometry"}, {"1:1", "4:3", "frame_geometry"}, {"yuv420p", "yuv420p10le", "frame_format"}, {"bt709", "bt2020nc", "frame_color"}, {"0.041708", "0.000000", "frame_timing"},
	} {
		_, err := reduceFrames(strings.NewReader(report(strings.Replace(next, tc.old, tc.new, 1))))
		if code, _ := media.RejectedBy(err); code != tc.reason {
			t.Fatal(tc, err)
		}
	}
	raw, err := reduceFrames(strings.NewReader(report(next)))
	if err != nil || !json.Valid(raw) || bytes.Contains(raw, []byte(`"frames"`)) {
		t.Fatal(err)
	}
	for _, bad := range []string{report(next) + "[]", report(next)[:40], report(strings.Repeat(" ", 200000) + next), report(next) + strings.Repeat(" ", probeLimit+1)} {
		if _, err := reduceFrames(strings.NewReader(bad)); err == nil {
			t.Fatal("incomplete or oversized report")
		}
	}
}

func TestHEVCGeometry(t *testing.T) {
	requireTools(t)
	e := Engine{}
	for _, tc := range []struct{ width, height, depth int }{
		{1280, 720, 8}, {1920, 1080, 8}, {1920, 1080, 10}, {2560, 1440, 10}, {3840, 2160, 8}, {854, 478, 10},
	} {
		t.Run(fmt.Sprintf("%dx%d_%d", tc.width, tc.height, tc.depth), func(t *testing.T) {
			input := openSource(t, newScratch(t).Name())
			out := newScratch(t)
			pix := "yuv420p"
			if tc.depth == 10 {
				pix = "yuv420p10le"
			}
			args := []string{"-nostdin", "-v", "error", "-xerror", "-f", "lavfi", "-i", fmt.Sprintf("color=size=%dx%d:rate=24000/1001", tc.width, tc.height),
				"-frames:v", "4", "-vf", "setpts=PTS+gte(N\\,2)", "-fps_mode", "passthrough", "-c:v", "libx265", "-pix_fmt", pix, "-preset", "ultrafast", "-x265-params", "frame-threads=1:pools=none", "-f", "matroska", "-y", scratchName}
			if err := e.encodeCommand().run(t.Context(), []*os.File{input, out}, 8<<20, args, io.Discard); err != nil {
				t.Fatal(err)
			}
			if err := out.Close(); err != nil {
				t.Fatal(err)
			}
			src := openSource(t, out.Name())
			validate := func(f *os.File) {
				raw, err := e.Probe(t.Context(), f, true)
				if err != nil {
					t.Fatal(err)
				}
				facts, err := media.ParseProbe(raw)
				if err != nil || facts.Width != tc.width || facts.Height != tc.height || facts.BitDepth != tc.depth || facts.Streams[0].Frames != 4 {
					t.Fatal(err, facts)
				}
				if err := e.ValidateVideo(t.Context(), f, facts); err != nil {
					t.Fatal(err)
				}
			}
			validate(src)
			if tc.height == 1080 {
				validate(remuxHVC1(t, e, src))
				validate(hlsMedia(t, src))
			}
		})
	}
}

// Encoded from black x265 fixtures with 1080 and 1088 visible lines.
// Both define SPS 0. Splitting each unit into bytes also exercises start
// codes split across pipe reads.
func TestConflictingSPS(t *testing.T) {
	sps := func(size string) []byte {
		b, err := hex.DecodeString("00000001420101016000000300900000030000030078a003c080" + size + "96566924caf01680800001f480002ee004")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	track := media.Stream{Width: 1920, Height: 1080, BitDepth: 8}
	a, b := sps("10e5"), sps("1105")
	c := bytes.Clone(a)
	c[21]++ // Different general_level_idc under the same SPS ID.
	for _, tc := range []struct {
		data   []byte
		reject bool
	}{{a, false}, {append(bytes.Clone(a), a...), false}, {append(bytes.Clone(a), b...), true}, {append(bytes.Clone(a), c...), true}, {a[:13], true}, {nil, true}} {
		p := spsStream{track: track}
		var err error
		for i := range tc.data {
			if _, err = p.Write(tc.data[i : i+1]); err != nil {
				break
			}
		}
		if err == nil {
			err = p.finish()
		}
		if (err != nil) != tc.reject {
			t.Fatal(err)
		}
	}
}

func TestTimeline(t *testing.T) {
	digest := func(times ...string) string {
		track := decodedTrack{digest: sha256.New()}
		for _, pts := range times {
			if err := track.observe(decodedFrame{Time: pts, Width: 1280, Height: 720, Format: "yuv420p"}); err != nil {
				t.Fatal(err)
			}
		}
		return string(track.digest.Sum(nil))
	}
	a := digest("0", "0.041708", "0.125125", "0.166833")
	if a != digest("1", "1.042", "1.125", "1.167") || a == digest("0", "0.083", "0.125", "0.167") {
		t.Fatal("VFR timing not preserved")
	}
}

// Put the 1080-line configuration in front of a 1088-line encode without
// changing any video slice. The SPS checks must reject BOTH interpretations
// of the declared size, even when one agrees with all decoded frames.
func TestConflictingMKVHeaders(t *testing.T) {
	requireTools(t)
	e := Engine{}
	fixture := func(height int) ([]byte, []byte) {
		t.Helper()
		input := openSource(t, newScratch(t).Name())
		out := newScratch(t)
		args := []string{"-nostdin", "-v", "error", "-xerror", "-f", "lavfi", "-i", fmt.Sprintf("color=size=1920x%d:rate=24000/1001", height),
			"-frames:v", "3", "-c:v", "libx265", "-pix_fmt", "yuv420p10le", "-x265-params", "pools=none:frame-threads=1:repeat-headers=1", "-f", "matroska", "-y", scratchName}
		if err := e.encodeCommand().run(t.Context(), []*os.File{input, out}, 8<<20, args, io.Discard); err != nil {
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
		src := openSource(t, out.Name())
		var sps bytes.Buffer
		if err := e.encodeCommand().run(t.Context(), []*os.File{src}, 0, []string{"-nostdin", "-v", "error", "-i", sourceName, "-c", "copy", "-bsf:v", "hevc_mp4toannexb,filter_units=pass_types=33", "-f", "hevc", "pipe:1"}, &sps); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(out.Name())
		if err != nil {
			t.Fatal(err)
		}
		nal, _, _ := bytes.Cut(bytes.TrimPrefix(sps.Bytes(), []byte{0, 0, 0, 1}), []byte{0, 0, 0, 1})
		if len(nal) == 0 || bytes.Count(data, nal) != 2 {
			t.Fatalf("expected header and in-band SPS, got %d", bytes.Count(data, nal))
		}
		return data, nal
	}
	_, init := fixture(1080)
	data, inband := fixture(1088)
	if len(init) != len(inband) || bytes.Equal(init, inband) {
		t.Fatal("unexpected test SPS layout")
	}
	bad := bytes.Replace(data, inband, init, 1)
	file := newScratch(t)
	if _, err := file.Write(bad); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	src := openSource(t, file.Name())
	check := func(src *os.File) {
		t.Helper()
		for _, height := range []int{1080, 1088} {
			facts := media.Facts{Streams: []media.Stream{{Type: "video", Codec: "hevc", Width: 1920, Height: height, BitDepth: 10}}}
			if code, _ := media.RejectedBy(e.ValidateVideo(t.Context(), src, facts)); code != "hevc_sps_conflict" {
				t.Fatal(height, code)
			}
		}
	}
	check(src)
	remux := remuxHVC1(t, e, src)
	muxed, err := os.ReadFile(remux.Name())
	if err != nil {
		t.Fatal(err)
	}
	// Some FFmpeg builds strip in-band parameter sets for hvc1.
	if !bytes.Contains(muxed, init) {
		t.Fatal("missing initialization SPS")
	}
	if bytes.Contains(muxed, inband) {
		check(remux)
	} else {
		t.Log("hvc1 muxer removed the in-band SPS. The original MKV still failed both checks.")
	}
}

func remuxHVC1(t *testing.T, e Engine, src *os.File) *os.File {
	t.Helper()
	remux := newScratch(t)
	args := []string{"-nostdin", "-v", "error", "-xerror", "-i", sourceName, "-c", "copy", "-tag:v", "hvc1", "-bsf:v", "hevc_mp4toannexb", "-movflags", "+frag_keyframe+empty_moov+default_base_moof", "-f", "mp4", "-y", scratchName}
	if err := e.encodeCommand().run(t.Context(), []*os.File{src, remux}, 8<<20, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := remux.Close(); err != nil {
		t.Fatal(err)
	}
	return openSource(t, remux.Name())
}

// Only synthetic fixtures use the unrestricted HLS muxer. Production
// verification never creates playlists or follows playlist URLs.
func hlsMedia(t *testing.T, src *os.File) *os.File {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "/usr/bin/ffmpeg", "-nostdin", "-v", "error", "-xerror", "-i", src.Name(), "-map", "0:v:0", "-c", "copy", "-bsf:v", "hevc_mp4toannexb", "-tag:v", "hvc1", "-hls_segment_type", "fmp4", "-hls_time", "1", "-hls_list_size", "0", "-f", "hls", "video.m3u8")
	cmd.Dir = dir
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(data))
	}
	out := newScratch(t)
	for n := -1; ; n++ {
		part := fmt.Sprintf("video%d.m4s", n)
		if n < 0 {
			part = "init.mp4"
		}
		data, err := os.ReadFile(filepath.Join(dir, part))
		if n > 0 && os.IsNotExist(err) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if part == "init.mp4" && !bytes.Contains(data, []byte("hvc1")) {
			t.Fatal("missing hvc1")
		}
		if _, err = out.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return openSource(t, out.Name())
}

// Original AMD preflight. Same ID, geometry and depth, but the driver's
// transform hierarchy limits and VUI differ from FFmpeg's global header.
func TestConflictingTransformHierarchy(t *testing.T) {
	for depth, fixture := range map[int]string{
		8:  "AAAAAUIBAQFgAAADALAAAAMAAAMAeKADwIARB8uJLkk2iaAgAAADACAAAAMDOvhAIIAAAAABQgEBAWAAAAMAsAAAAwAAAwB4oAPAgBEHy4kuSQpWiaAgAAADACAAAAMDOIA=",
		10: "AAAAAUIBAQIgAAADALAAAAMAAAMAeKADwIARB8rYkuSTaJoCAAADAAIAAAMAM6+EAggAAAABQgEBAiAAAAMAsAAAAwAAAwB4oAPAgBEHytiS5JClaJoCAAADAAIAAAMAM4g=",
	} {
		data, err := base64.StdEncoding.DecodeString(fixture)
		if err != nil {
			t.Fatal(err)
		}
		nal1, nal2, found := bytes.Cut(data[4:], []byte{0, 0, 0, 1})
		a, id, valid := parseSPS(nal1)
		b, other, ok := parseSPS(nal2)
		if !found || !ok || !valid || a != b || id != other || a.height != 1088 || a.bottom != 8 || a.depth != depth {
			t.Fatal("bad fixture", a, b)
		}
		for _, tc := range []struct {
			bytes []byte
			bits  int
			want  string
		}{
			{data, depth, "hevc_sps_conflict"}, {data[:4+len(nal1)], depth, ""}, {data[:4+len(nal1)], 18 - depth, "hevc_sps_conflict"},
			{data[:16], depth, "hevc_sps_invalid"}, {nil, depth, "hevc_sps_invalid"},
		} {
			parser := spsStream{track: media.Stream{Width: 1920, Height: 1080, BitDepth: tc.bits}}
			_, err := parser.Write(tc.bytes)
			if err == nil {
				err = parser.finish()
			}
			if code, _ := media.RejectedBy(err); code != tc.want || (tc.want == "") != (err == nil) {
				t.Fatal(tc.want, err)
			}
		}
	}
}
