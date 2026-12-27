package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/media"
)

// CompareVideo runs only after structural verification. Both inputs are
// read-only. Never scale or crop the images used to compute SSIM.
func (e Engine) CompareVideo(ctx context.Context, source, candidate *os.File, plan media.Plan, before, after media.Facts) (media.QualityReport, error) {
	report := media.QualityReport{Samples: []media.QualitySample{}}
	pairs, err := media.VideoPairs(plan, before, after)
	if err != nil {
		return report, err
	}
	ctx, cancel := context.WithTimeout(ctx, verificationTimeout)
	defer cancel()
	totalFrames := 0
	for _, pair := range pairs {
		scores, err := e.compareTrack(ctx, source, candidate, pair, plan.Verification != nil)
		samples := scores.samples()
		report.MeanSSIM += scores.total
		totalFrames += scores.frames
		for i := range samples {
			samples[i].StreamIndex = pair[1].Index
		}
		report.Samples = append(report.Samples, samples...)
		if err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			if errors.Is(err, ErrStorage) || errors.Is(err, ErrIsolation) || errors.Is(err, ErrUnavailable) {
				return report, err
			}
			reason, ok := media.RejectedBy(err)
			if !ok {
				reason = "quality_unavailable"
			}
			report.Reason = reason
			break
		}
	}
	if totalFrames > 0 {
		report.WorstSSIM = 1
		for _, s := range report.Samples {
			report.WorstSSIM = min(report.WorstSSIM, s.SSIM)
		}
		report.MeanSSIM /= float64(totalFrames)
	}
	err = report.Check(plan.Verification)
	report.Reason, _ = media.RejectedBy(err)
	return report, err
}

func validateComparison(files []*os.File) error {
	for _, input := range files[:2] {
		if err := validateHandles([]*os.File{input}); err != nil {
			return err
		}
	}
	src, err := files[0].Stat()
	if err != nil {
		return ErrStorage
	}
	dst, err := files[1].Stat()
	if err != nil {
		return ErrStorage
	}
	if os.SameFile(src, dst) {
		return ErrInvalidPlan
	}
	pipe := files[2]
	if pipe == nil {
		return ErrInvalidPlan
	}
	flags, err := unix.FcntlInt(pipe.Fd(), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_WRONLY {
		return ErrInvalidPlan
	}
	var st unix.Stat_t
	if unix.Fstat(int(pipe.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO {
		return ErrInvalidPlan
	}
	return nil
}

const thumbWidth, thumbHeight, thumbRate = 64, 36, 4

func comparisonGraph(pair [2]media.Stream, score bool) string {
	var graph strings.Builder
	for i, track := range pair {
		fmt.Fprintf(&graph, "[%d:%d]settb=AVTB,setpts=PTS-STARTPTS,", i, track.Index)
		if score {
			fmt.Fprintf(&graph, "split=2[full%d][small%d];[small%d]", i, i, i)
		}
		fmt.Fprintf(&graph, "fps=%d:eof_action=pass,scale=%d:%d:flags=area,format=gray[t%d];", thumbRate, thumbWidth, thumbHeight, i)
	}
	if score {
		format := "yuv420p"
		if pair[0].BitDepth > 8 || pair[1].BitDepth > 8 {
			format = "yuv420p10le"
		}
		fmt.Fprintf(&graph, "[full0]format=%s[ref];[full1]format=%s[enc];", format, format)
		graph.WriteString(`[enc][ref]ssim=shortest=1:repeatlast=0:ts_sync_mode=nearest,metadata=mode=print:key=lavfi.ssim.All:file=pipe\\:5,nullsink;`)
	}
	graph.WriteString("[t0][t1]hstack=inputs=2:shortest=1[out]")
	return graph.String()
}

func (e Engine) compareTrack(ctx context.Context, source, candidate *os.File, pair [2]media.Stream, score bool) (scoreParser, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return scoreParser{}, ErrUnavailable
	}
	defer r.Close()
	defer w.Close()
	duration := 0.0
	if ev := pair[1].Evidence; ev != nil {
		duration = ev.LastPTS - ev.FirstPTS
	}
	scores := scoreParser{duration: duration}
	done := make(chan error, 1)
	go func() {
		lines := lineWriter{consume: scores.line}
		_, err := io.Copy(&lines, r)
		if err == nil && (len(lines.partial) > 0 || scores.pending) {
			err = ErrInvalidMedia
		}
		r.Close()
		done <- err
	}()
	args := []string{"-nostdin", "-v", "error", "-xerror", "-filter_complex_threads", "1"}
	for _, name := range []string{sourceName, scratchName} {
		args = append(args, "-noautorotate", "-threads", "2", "-protocol_whitelist", "file", "-i", name)
	}
	args = append(args, "-filter_complex", comparisonGraph(pair, score), "-map", "[out]", "-c:v", "rawvideo", "-threads", "1", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
	var check visualCheck
	cmd := e.encodeCommand()
	cmd.probe = true
	err = cmd.run(ctx, []*os.File{source, candidate, w}, 0, args, &check)
	w.Close()
	parseErr := <-done
	if err != nil {
		return scoreParser{}, err
	}
	if parseErr != nil || check.used != 0 || check.frames == 0 || float64(check.frames+1) < duration*thumbRate {
		return scoreParser{}, ErrInvalidMedia
	}
	if score && (scores.frames == 0 || int64(scores.frames) != pair[1].Frames) {
		return scoreParser{}, ErrInvalidMedia
	}
	return scores, check.result()
}

// Keep the weakest short sample in each of 20 timeline sections.
// The mean is weighted by frame count. A poor window can fail independently.
type scoreParser struct {
	duration, last, total float64
	current               media.QualitySample
	window                int64
	frames                int
	pending               bool
	bins                  [20]media.QualitySample
}

func (p *scoreParser) line(line string) error {
	if !p.pending {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "frame:"+strconv.Itoa(p.frames) || !strings.HasPrefix(fields[2], "pts_time:") {
			return ErrInvalidMedia
		}
		pts, ok := number(strings.TrimPrefix(fields[2], "pts_time:"))
		if !ok || pts > 1e10 || pts < 0 || p.frames > 0 && pts < p.last {
			return ErrInvalidMedia
		}
		p.pending = true
		p.last = pts
		return nil
	}
	value, found := strings.CutPrefix(line, "lavfi.ssim.All=")
	s, ok := number(value)
	if !found || !ok || s < -1 || s > 1.00001 {
		return ErrInvalidMedia
	}
	length := 1.0
	if p.duration >= 40 {
		length = 2
	}
	window := int64(p.last / length)
	if window != p.window {
		p.flush()
		p.window = window
	}
	if p.current.Frames == 0 {
		p.current.TimeMS = int64(math.Round(p.last * 1000))
	}
	p.current.Frames++
	p.current.SSIM += min(1, s)
	p.total += min(1, s)
	p.frames++
	p.pending = false
	return nil
}

func (p *scoreParser) flush() {
	b := p.current
	if b.Frames == 0 {
		return
	}
	b.SSIM /= float64(b.Frames)
	i := int(min(19.0, float64(b.TimeMS)/max(1000, p.duration*50)))
	if p.bins[i].Frames == 0 || p.bins[i].SSIM > b.SSIM {
		p.bins[i] = b
	}
	p.current = media.QualitySample{}
}

func (p *scoreParser) samples() []media.QualitySample {
	p.flush()
	var samples []media.QualitySample
	for _, b := range p.bins {
		if b.Frames > 0 {
			samples = append(samples, b)
		}
	}
	return samples
}
