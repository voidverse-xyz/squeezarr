package media

import (
	"math"
	"strconv"
)

func RejectReason(code string) error { return rejection(code) }

type EncoderQuality struct {
	VAAPIQP    *int `json:"vaapiQp,omitempty"`
	NVENCCQ    *int `json:"nvencCq,omitempty"`
	QSVQuality *int `json:"qsvQuality,omitempty"`
	X264CRF    *int `json:"x264Crf,omitempty"`
	X265CRF    *int `json:"x265Crf,omitempty"`
}

type Verification struct {
	MinSSIM       float64 `json:"minSSIM"`
	MinSampleSSIM float64 `json:"minSampleSSIM"`
}

type QualityReport struct {
	MeanSSIM  float64         `json:"meanSSIM"`
	WorstSSIM float64         `json:"worstSSIM"`
	Samples   []QualitySample `json:"samples"`
	Reason    string          `json:"reason,omitempty"`
}

type QualitySample struct {
	StreamIndex int     `json:"streamIndex"`
	TimeMS      int64   `json:"timeMs"`
	SSIM        float64 `json:"ssim"`
	Frames      int     `json:"frames"`
}

func (v Verification) valid() bool {
	return v.MinSSIM >= 0 && v.MinSSIM <= 1 && v.MinSampleSSIM >= 0 && v.MinSampleSSIM <= 1
}

func (a Acceleration) validQuality() bool {
	q := a.Quality
	if q == nil {
		return true
	}
	allowed := func(backend string) bool {
		if backend == "cpu" {
			return oneOf(a.Mode, "auto", "preferred", "cpu")
		}
		return a.Mode != "cpu" && (a.Mode != "backend" || a.Backend == backend) && Codec(a.Codec+"_"+backend) != ""
	}
	for _, param := range []struct {
		value   *int
		backend string
		codecOK bool
	}{
		{q.VAAPIQP, "vaapi", oneOf(a.Codec, "h264", "hevc")},
		{q.QSVQuality, "qsv", true},
		{q.NVENCCQ, "nvenc", true},
		{q.X264CRF, "cpu", a.Codec == "h264"},
		{q.X265CRF, "cpu", a.Codec == "hevc"},
	} {
		if param.value == nil {
			continue
		}
		n := *param.value
		if n < 0 || n > 51 || n == 0 && param.backend != "cpu" || !param.codecOK || !allowed(param.backend) {
			return false
		}
	}
	return true
}

func qualityValue(value *int, fallback int) string {
	if value != nil {
		return strconv.Itoa(*value)
	}
	return strconv.Itoa(fallback)
}

// Report the actual validated arguments, including older custom profiles.
func (p Plan) QualitySetting() (string, float64) {
	opts, err := parseArgs(p.Args)
	if err != nil {
		return "", 0
	}
	for _, opt := range opts {
		switch opt.name {
		case "-qp", "-crf", "-cq", "-global_quality":
			n, err := strconv.ParseFloat(opt.value, 64)
			if err == nil && !math.IsInf(n, 0) && !math.IsNaN(n) {
				return opt.name[1:], n
			}
		}
	}
	return "", 0
}

func confirmedBT709(streams []Stream) bool {
	found := false
	for _, s := range streams {
		if s.Type != "video" || s.Disposition["attached_pic"] != 0 {
			continue
		}
		if s.Transfer != "bt709" || s.Primaries != "bt709" || s.Space != "bt709" || classifyColor(s) != "sdr" {
			return false
		}
		found = true
	}
	return found
}

// VideoPairs follows explicit stream mappings, including reordered streams.
// Copied tracks have already passed packet-by-packet authentication.
func VideoPairs(p Plan, source, output Facts) ([][2]Stream, error) {
	tracks, err := expectedTracks(p.Args, source.Streams)
	if err != nil || len(tracks) != len(output.Streams) {
		return nil, rejection("quality_unavailable")
	}
	var pairs [][2]Stream
	for i, t := range tracks {
		if t.input.Type == "video" && t.encoder != "copy" {
			if output.Streams[i].Width != t.input.Width || output.Streams[i].Height != t.input.Height {
				return nil, rejection("frame_geometry")
			}
			pairs = append(pairs, [2]Stream{t.input, output.Streams[i]})
		}
	}
	if len(pairs) > 8 || len(pairs) == 0 && p.Verification != nil {
		return nil, rejection("quality_unavailable")
	}
	return pairs, nil
}

func (r QualityReport) Check(v *Verification) error {
	if r.Reason != "" {
		return rejection(r.Reason)
	}
	if v == nil {
		return nil
	}
	worst := 1.0
	for _, sample := range r.Samples {
		if sample.Frames <= 0 || sample.TimeMS < 0 || !(sample.SSIM >= -1 && sample.SSIM <= 1) {
			return rejection("quality_unavailable")
		}
		worst = min(worst, sample.SSIM)
	}
	if len(r.Samples) == 0 || !(r.MeanSSIM >= -1 && r.MeanSSIM <= 1) || r.WorstSSIM != worst || !v.valid() {
		return rejection("quality_unavailable")
	}
	if v.MinSampleSSIM > 0 && r.WorstSSIM < v.MinSampleSSIM {
		return rejection("quality_worst")
	}
	if v.MinSSIM > 0 && r.MeanSSIM < v.MinSSIM {
		return rejection("quality_mean")
	}
	return nil
}
