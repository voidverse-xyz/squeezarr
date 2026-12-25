package engine

import (
	"bytes"
	"math"
	"strconv"
	"strings"
)

// Progress is a sample of FFmpeg's machine-readable progress stream. A zero
// rate indicates a measurement which has not become available yet.
type Progress struct {
	Frame     int64   `json:"frame"`
	OutTimeUS int64   `json:"outTimeUs"`
	Bytes     int64   `json:"bytes,string"`
	FPS       float64 `json:"fps"`
	Speed     float64 `json:"speed"`
}

type progressParser struct {
	current Progress
	ended   bool
	notify  func(Progress)
}

func (p *progressParser) accept(line string) error {
	key, value, _ := strings.Cut(line, "=")
	value = strings.TrimSpace(value)
	switch key {
	case "frame":
		p.current.Frame, _ = strconv.ParseInt(value, 10, 64)
	case "out_time_us":
		p.current.OutTimeUS, _ = strconv.ParseInt(value, 10, 64)
	case "total_size":
		p.current.Bytes, _ = strconv.ParseInt(value, 10, 64)
	case "fps":
		p.current.FPS, _ = number(value)
	case "speed":
		p.current.Speed, _ = number(strings.TrimSuffix(value, "x"))
	case "progress":
		p.ended = value == "end"
		if p.notify != nil {
			p.notify(p.current)
		}
		p.current = Progress{}
	}
	return nil
}

func number(value string) (float64, bool) {
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}

// lineWriter splits process output without buffering the entire recording.
// A malformed tool cannot force unbounded accumulation before a newline.
type lineWriter struct {
	partial []byte
	consume func(string) error
}

func (w *lineWriter) Write(p []byte) (int, error) {
	const maxLine = 4096
	consumed := 0
	for len(p) > 0 {
		line, rest, complete := bytes.Cut(p, []byte{'\n'})
		if len(w.partial)+len(line) > maxLine {
			return consumed, ErrOutputLimit
		}
		w.partial = append(w.partial, line...)
		consumed += len(line)
		if complete {
			if err := w.consume(string(w.partial)); err != nil {
				return consumed, err
			}
			w.partial = w.partial[:0]
			consumed++
		}
		p = rest
	}
	return consumed, nil
}
