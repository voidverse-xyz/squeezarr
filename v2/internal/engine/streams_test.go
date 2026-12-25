package engine

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestProgressAcrossChunks(t *testing.T) {
	var got []Progress
	p := progressParser{notify: func(sample Progress) { got = append(got, sample) }}
	w := lineWriter{consume: p.accept}
	report := "frame= 12\nout_time_us=1234\nfps=0.5\nspeed= 1.2x\ntotal_size=99\nprogress=continue\n" +
		"frame=13\nfps=NaN\nspeed=+Infx\ntotal_size=N/A\nprogress=end\n"
	for _, b := range []byte(report) {
		if _, err := w.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	want := []Progress{{Frame: 12, OutTimeUS: 1234, Bytes: 99, FPS: 0.5, Speed: 1.2}, {Frame: 13}}
	if !p.ended || !slices.Equal(got, want) {
		t.Fatalf("unexpected progress %+v", got)
	}
}

func TestOutputBounds(t *testing.T) {
	b := boundedBuffer{remaining: 5}
	if _, err := io.WriteString(&b, "abc"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(&b, "def"); !errors.Is(err, ErrOutputLimit) || b.buf.String() != "abc" {
		t.Fatal("oversized report accepted")
	}
	w := lineWriter{consume: func(string) error { return nil }}
	_, err := io.WriteString(&w, strings.Repeat("x", 4097))
	if !errors.Is(err, ErrOutputLimit) {
		t.Fatal(err)
	}
	var diagnostic stderrSummary
	private := "untrusted metadata"
	_, err = io.WriteString(&diagnostic, "No space left on device "+strings.Repeat(private, 999))
	if err != nil || diagnostic.n != len(diagnostic.data) {
		t.Fatal("stderr did not saturate")
	}
	if diagnostic.classify(false, 0) != ErrStorage || strings.Contains(diagnostic.classify(true, 0).Error(), private) {
		t.Fatal("storage failure misclassified or disclosed")
	}
}

func TestUnexpectedSignalIsToolFailure(t *testing.T) {
	var diagnostic stderrSummary
	for _, probe := range []bool{true, false} {
		for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGSEGV, syscall.SIGABRT} {
			if err := diagnostic.classify(probe, syscall.WaitStatus(sig)); err != ErrUnavailable {
				t.Errorf("signal %v, probe=%v: %v", sig, probe, err)
			}
		}
		if err := diagnostic.classify(probe, syscall.WaitStatus(syscall.SIGXFSZ)); err != ErrOutputLimit {
			t.Errorf("lost output limit: %v", err)
		}
	}
	if err := diagnostic.classify(true, syscall.WaitStatus(1<<8)); err != ErrInvalidMedia {
		t.Errorf("ordinary probe rejection: %v", err)
	}
}

func TestPacketOrderAndCoverage(t *testing.T) {
	p := packetParser{streams: make(map[int]*packetStream)}
	lines := lineWriter{consume: p.accept}
	// Packet payload hashes follow decode order. Only the presentation
	// summary should reorder B-frames and recognize the largest gap.
	expected := sha256.New()
	for _, pts := range []int{1, 4, 2, 3, 6} {
		hash := sha256.Sum256([]byte{byte(pts)})
		expected.Write(hash[:])
		_, err := fmt.Fprintf(&lines, "[PACKET]\nstream_index=3\npts_time=%d\nduration_time=0.5\ndata_hash=SHA256:%x\n[/PACKET]\n", pts, hash)
		if err != nil {
			t.Fatal(err)
		}
	}
	track := p.streams[3]
	for len(track.pending) > 0 {
		track.emit()
	}
	got := track.evidence
	if !slices.Equal(track.digest.Sum(nil), expected.Sum(nil)) || got.Packets != 5 || !got.TimingKnown ||
		got.FirstPTS != 1 || got.LastPTS != 6 || got.LastEnd != 6.5 || got.MaxGap != 2 {
		t.Fatalf("evidence %+v", got)
	}

	for i := 7; i < 100; i++ {
		track.add(&packetParser{pts: float64(i), hasPTS: true})
	}
	if len(track.pending) > 64 {
		t.Fatal("unbounded timestamp history")
	}
	track.add(&packetParser{pts: 0, hasPTS: true})
	if track.evidence.TimingKnown {
		t.Fatal("trusted timestamps beyond the reorder window")
	}
}

func TestBadPacketReport(t *testing.T) {
	for _, report := range []string{
		"stream_index=0\n",
		"[PACKET]\n[PACKET]\n",
		"[PACKET]\nstream_index=1024\n",
		"[PACKET]\nstream_index=0\n[/PACKET]\n",
		"[PACKET]\nstream_index=0\ndata_hash=SHA256:not-hex\n[/PACKET]\n",
	} {
		p := packetParser{streams: make(map[int]*packetStream)}
		w := lineWriter{consume: p.accept}
		if _, err := io.WriteString(&w, report); !errors.Is(err, ErrInvalidMedia) {
			t.Fatalf("accepted %q", report)
		}
	}
}

func TestMissingToolIsUnavailable(t *testing.T) {
	e := Engine{FFprobe: t.TempDir() + "/absent"}
	source := openSource(t, newScratch(t).Name())
	if _, err := e.Probe(t.Context(), source, false); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}
