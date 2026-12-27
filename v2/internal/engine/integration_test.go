package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/media"
)

func openSource(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func newScratch(t *testing.T) *os.File {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(t.TempDir(), "scratch"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// A lossless H.264 pattern with silence and a subtitle. Every input and output
// is disposable. No production fixtures, environment secrets or mounts.
func sampleMovie(t *testing.T, e Engine) *os.File {
	t.Helper()
	subtitle := filepath.Join(t.TempDir(), "caption.srt")
	err := os.WriteFile(subtitle, []byte("1\n00:00:00,200 --> 00:00:01,500\nscaling check\n\n"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	source := openSource(t, subtitle)
	output := newScratch(t)
	args := []string{
		"-nostdin", "-v", "error", "-xerror", "-f", "srt", "-i", sourceName,
		"-f", "lavfi", "-i", "testsrc2=size=256x144:rate=25:duration=3,setparams=color_trc=bt709:color_primaries=bt709:colorspace=bt709",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo:d=3",
		"-map", "1:v", "-map", "2:a", "-map", "0:s", "-c:v", "libx264", "-threads", "1",
		"-crf", "0", "-color_trc", "bt709", "-pix_fmt", "yuv420p",
		"-c:a", "flac", "-c:s", "copy", "-f", "matroska", "-y", scratchName,
	}
	if err := e.encodeCommand().run(t.Context(), []*os.File{source, output}, 4<<20, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
	return openSource(t, output.Name())
}

func decode(t *testing.T, e Engine, file *os.File) media.Facts {
	t.Helper()
	raw, err := e.Probe(t.Context(), file, true)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := media.ParseProbe(raw)
	if err != nil {
		t.Fatal(err)
	}
	packets, err := e.PacketEvidence(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	if err := media.AttachPacketEvidence(&facts, packets); err != nil {
		t.Fatal(err)
	}
	return facts
}

func TestStrictProfileRoundTrip(t *testing.T) {
	requireTools(t)
	e := Engine{}
	source := sampleMovie(t, e)
	original, err := os.ReadFile(source.Name())
	if err != nil {
		t.Fatal(err)
	}
	before := decode(t, e, source)
	if len(before.Streams) != 3 || before.Streams[0].Frames != 75 {
		t.Fatalf("unexpected source %+v", before)
	}
	plan, err := media.BuildPlan(media.ProductionProfiles()[0], "/data/movies/fixture.mkv", before)
	if err != nil {
		t.Fatal(err)
	}
	var last Progress
	scratch := newScratch(t)
	run := Plan{Flags: plan.Args, Format: plan.Format, MaxBytes: 4 << 20}
	if err := e.Encode(t.Context(), source, scratch, run, func(update Progress) { last = update }); err != nil {
		t.Fatal(err)
	}
	if err := scratch.Close(); err != nil {
		t.Fatal(err)
	}
	if last.Frame != 75 || last.Bytes <= 0 || last.OutTimeUS <= 0 {
		t.Fatalf("progress %+v", last)
	}
	after := decode(t, e, openSource(t, scratch.Name()))
	if err := media.Verify(plan, before, after); err != nil {
		t.Fatalf("%v before %+v after %+v", err, before, after)
	}
	if after.Codec != "hevc" || after.BitDepth != 10 || after.Bytes >= before.Bytes {
		t.Fatalf("unexpected output %+v", after)
	}
	same, err := os.ReadFile(source.Name())
	if err != nil || !bytes.Equal(same, original) {
		t.Fatal("source changed")
	}
}

func TestDescriptorSurvivesNameReplacement(t *testing.T) {
	requireTools(t)
	e := Engine{}
	selected := sampleMovie(t, e)
	if err := os.Rename(selected.Name(), selected.Name()+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selected.Name(), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Probe(t.Context(), selected, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Probe(t.Context(), openSource(t, selected.Name()), false); !errors.Is(err, ErrInvalidMedia) {
		t.Fatalf("invalid media result %v", err)
	}
}

func TestFastStartCanReopenOnlyTheSelectedScratch(t *testing.T) {
	requireTools(t)
	e := Engine{}
	source := sampleMovie(t, e)
	scratch := newScratch(t)
	plan := Plan{Flags: []string{"-map", "0:v", "-c", "copy", "-movflags", "+faststart"}, Format: "mp4", MaxBytes: 4 << 20}
	if err := e.Encode(t.Context(), source, scratch, plan, nil); err != nil {
		t.Fatal(err)
	}
	if err := scratch.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(scratch.Name())
	if err != nil {
		t.Fatal(err)
	}
	moov, mdat := bytes.Index(out, []byte("moov")), bytes.Index(out, []byte("mdat"))
	if moov < 0 || mdat < moov {
		t.Fatal("MP4 header was not relocated")
	}
}

func TestOutputSizeLimit(t *testing.T) {
	requireTools(t)
	e := Engine{}
	source := sampleMovie(t, e)
	scratch := newScratch(t)
	plan := Plan{Flags: []string{"-map", "0", "-c", "copy"}, Format: "matroska", MaxBytes: 1024}
	if err := e.Encode(t.Context(), source, scratch, plan, nil); !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("size error %v", err)
	}
	info, err := scratch.Stat()
	if err != nil || info.Size() > plan.MaxBytes {
		t.Fatal("output exceeded limit")
	}
}

func TestCancellationDuringExecution(t *testing.T) {
	requireTools(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Unbounded synthetic input. Stop after the initial progress event.
	lines := lineWriter{consume: func(line string) error {
		if line == "progress=continue" {
			cancel()
		}
		return nil
	}}
	err := (Engine{}).encodeCommand().run(ctx, nil, 0, []string{
		"-nostdin", "-hide_banner", "-progress", "pipe:1", "-f", "lavfi", "-i", "testsrc2=s=64x64", "-f", "null", "-",
	}, &lines)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel result %v", err)
	}
}

// Exercise backpressure and shutdown with a never-ending CPU producer.
// No GPU or large input is needed to fail either side of the real pipe.
func TestVideoPipeStopsBothChildren(t *testing.T) {
	requireTools(t)
	produce := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90", "-c:v", "rawvideo", "-threads", "1", "-f", "nut", "pipe:1"}
	consume := []string{"-nostdin", "-v", "error", "-progress", "pipe:1", "-protocol_whitelist", "pipe", "-f", "nut", "-i", "pipe:0", "-c", "copy", "-f", "nut", "-y", scratchName}
	for _, tc := range []struct {
		name       string
		video, mux []string
		want       error
	}{
		{"producer", []string{"-invalid"}, consume, ErrEncode},
		{"consumer", produce, []string{"-invalid"}, ErrEncode},
		{"early_close", produce, []string{"-version"}, ErrEncode},
		{"cancel", produce, consume, context.Canceled},
		{"limit", produce, consume, ErrOutputLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			limit := int64(1024)
			if tc.want == context.Canceled {
				tc.mux = append(append([]string{}, consume[:len(consume)-4]...), "-f", "null", "-")
			}
			lines := lineWriter{consume: func(line string) error {
				if tc.want == context.Canceled && line == "progress=continue" {
					cancel()
				}
				return nil
			}}
			src := openSource(t, newScratch(t).Name())
			out := newScratch(t)
			err := (Engine{}).encodeCommand().pipeVideo(ctx, src, out, limit, tc.video, tc.mux, &lines)
			if !errors.Is(err, tc.want) {
				t.Fatalf("expected %v, got %v", tc.want, err)
			}
			if info, err := out.Stat(); err != nil || info.Size() > limit {
				t.Fatal("scratch limit exceeded", err)
			}
		})
	}
}
