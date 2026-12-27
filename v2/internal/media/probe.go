package media

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// FFprobe emits some numeric fields as JSON strings and some as numbers.
// Preserve int64 byte counts exactly, and reject malformed numbers.
type probeNumber string

func (n *probeNumber) UnmarshalJSON(raw []byte) error {
	token := string(raw)
	if token[0] == '"' {
		if err := json.Unmarshal(raw, &token); err != nil {
			return err
		}
	}
	if token == "N/A" || token == "null" {
		token = ""
	}
	*n = probeNumber(token)
	return nil
}

func (n probeNumber) integer() (int64, error) {
	if n == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil || v < 0 {
		return 0, errors.New("invalid_probe_integer")
	}
	return v, nil
}

func (n probeNumber) milliseconds() (int64, error) {
	if n == "" {
		return 0, nil
	}
	seconds, err := strconv.ParseFloat(string(n), 64)
	if err != nil || seconds < 0 || math.IsNaN(seconds) || seconds*1000 >= math.MaxInt64 {
		return 0, errors.New("invalid_probe_time")
	}
	return int64(math.Round(seconds * 1000)), nil
}

type probeReport struct {
	Timelines map[int]string `json:"decoded_timelines"`
	Format    struct {
		Name     string      `json:"format_name"`
		Size     probeNumber `json:"size"`
		Duration probeNumber `json:"duration"`
		Bitrate  probeNumber `json:"bit_rate"`
	} `json:"format"`
	Streams  []probeStream `json:"streams"`
	Chapters []struct {
		Start probeNumber `json:"start_time"`
		End   probeNumber `json:"end_time"`
		Tags  struct {
			Title string `json:"title"`
		} `json:"tags"`
	} `json:"chapters"`
}

type probeStream struct {
	Profile       string         `json:"profile"`
	Index         *int           `json:"index"`
	Type          string         `json:"codec_type"`
	Codec         string         `json:"codec_name"`
	Width         int            `json:"width"`
	Height        int            `json:"height"`
	RawDepth      probeNumber    `json:"bits_per_raw_sample"`
	PixelFormat   string         `json:"pix_fmt"`
	Transfer      string         `json:"color_transfer"`
	Primaries     string         `json:"color_primaries"`
	Space         string         `json:"color_space"`
	ColorRange    string         `json:"color_range"`
	SampleAspect  string         `json:"sample_aspect_ratio"`
	Channels      int            `json:"channels"`
	ChannelLayout string         `json:"channel_layout"`
	SampleRate    probeNumber    `json:"sample_rate"`
	Duration      probeNumber    `json:"duration"`
	Rate          string         `json:"avg_frame_rate"`
	Frames        probeNumber    `json:"nb_read_frames"`
	Packets       probeNumber    `json:"nb_read_packets"`
	DataHash      string         `json:"extradata_hash"`
	Disposition   map[string]int `json:"disposition"`
	Tags          struct {
		Language string `json:"language"`
		Title    string `json:"title"`
		Filename string `json:"filename"`
		MIMEType string `json:"mimetype"`
	} `json:"tags"`
	SideData []map[string]json.RawMessage `json:"side_data_list"`
}

// ParseProbe consumes -show_streams -show_format -show_chapters -of json.
// For verification also request -count_frames -count_packets -show_data_hash sha256.
// Treat any decoder error on stderr as a separate failure before parsing.
func ParseProbe(raw []byte) (Facts, error) {
	var report probeReport
	if len(raw) > 8<<20 || json.Unmarshal(raw, &report) != nil {
		return Facts{}, errors.New("invalid_probe_json")
	}
	if len(report.Streams) == 0 || len(report.Streams) > 1024 {
		return Facts{}, errors.New("invalid_stream_count")
	}

	f := Facts{Container: containerFamily(report.Format.Name), Color: "unknown"}
	var err error
	if f.Bytes, err = report.Format.Size.integer(); err != nil {
		return Facts{}, err
	}
	if f.DurationMS, err = report.Format.Duration.milliseconds(); err != nil {
		return Facts{}, err
	}
	if f.Bitrate, err = report.Format.Bitrate.integer(); err != nil {
		return Facts{}, err
	}

	seen := make(map[int]bool)
	primary := false
	for index, rawStream := range report.Streams {
		s, err := rawStream.stream(index)
		if err != nil {
			return Facts{}, err
		}
		if seen[s.Index] {
			return Facts{}, errors.New("duplicate_stream_index")
		}
		seen[s.Index] = true
		s.TimelineHash = report.Timelines[s.Index]
		f.Streams = append(f.Streams, s)
		if !primary && s.Type == "video" && s.Disposition["attached_pic"] == 0 {
			f.Width, f.Height, f.BitDepth = s.Width, s.Height, s.BitDepth
			f.Codec, f.Color = s.Codec, classifyColor(s)
			primary = true
		}
	}
	if !primary {
		return Facts{}, errors.New("no_video")
	}
	for _, c := range report.Chapters {
		start, err := c.Start.milliseconds()
		if err != nil {
			return Facts{}, err
		}
		end, err := c.End.milliseconds()
		if err != nil || end < start {
			return Facts{}, errors.New("invalid_chapter")
		}
		f.Chapters = append(f.Chapters, Chapter{StartMS: start, EndMS: end, Title: c.Tags.Title})
	}
	return f, nil
}

func (p probeStream) stream(ordinal int) (Stream, error) {
	s := Stream{Profile: p.Profile, Index: ordinal, Type: p.Type, Codec: p.Codec, Width: p.Width, Height: p.Height,
		PixelFormat: p.PixelFormat, Transfer: p.Transfer, Primaries: p.Primaries, Space: p.Space,
		ColorRange: p.ColorRange, SampleAspect: p.SampleAspect, Title: p.Tags.Title, AttachmentName: p.Tags.Filename, MIMEType: p.Tags.MIMEType,
		Channels: p.Channels, ChannelLayout: p.ChannelLayout, Disposition: p.Disposition,
		FrameRate: frameRate(p.Rate), Language: strings.ToLower(p.Tags.Language), DataHash: p.DataHash}
	if p.Index != nil {
		s.Index = *p.Index
	}
	if s.Index < 0 || s.Type == "" || s.Width < 0 || s.Height < 0 || s.Channels < 0 {
		return Stream{}, errors.New("invalid_stream")
	}
	var err error
	if s.DurationMS, err = p.Duration.milliseconds(); err != nil {
		return Stream{}, err
	}
	if s.Frames, err = p.Frames.integer(); err != nil {
		return Stream{}, err
	}
	if s.Packets, err = p.Packets.integer(); err != nil {
		return Stream{}, err
	}
	if s.SampleRate, err = p.SampleRate.integer(); err != nil {
		return Stream{}, err
	}
	if s.Type == "video" {
		raw, err := p.RawDepth.integer()
		if err != nil || raw > 64 {
			return Stream{}, errors.New("invalid_video_depth")
		}
		s.BitDepth = pixelDepth(s.PixelFormat)
		if raw > 0 {
			if s.BitDepth != 0 && s.BitDepth != int(raw) {
				// Keep contradictory metadata visible but ineligible for strict rules.
				s.BitDepth = 0
			} else {
				s.BitDepth = int(raw)
			}
		}
	}
	if len(p.SideData) > 0 {
		// Keep the labels for profile matching, but verify the values as
		// well. A rotation angle or mastering luminance can change in place.
		for _, sd := range p.SideData {
			var kind string
			if json.Unmarshal(sd["side_data_type"], &kind) != nil || kind == "" {
				return Stream{}, errors.New("invalid_side_data")
			}
			s.SideData = append(s.SideData, kind)
		}
		sorted, err := json.Marshal(p.SideData)
		if err != nil {
			return Stream{}, errors.New("invalid_side_data")
		}
		sum := sha256.Sum256(sorted)
		s.SideDataHash = hex.EncodeToString(sum[:])
	}
	return s, nil
}

func containerFamily(name string) string {
	// FFprobe reports demuxer families such as "matroska,webm". The caller
	// checks the filename extension separately from the probed container.
	first, _, _ := strings.Cut(name, ",")
	return first
}

var planarDepth = regexp.MustCompile(`^(?:yuva?(?:420|422|444)p|gbrap?|gbrp|gray)(9|10|12|14|16)(?:le|be)$`)

func pixelDepth(format string) int {
	switch format {
	case "yuv420p", "yuv422p", "yuv444p", "yuvj420p", "yuvj422p", "yuvj444p", "yuva420p", "gbrp", "gray", "nv12", "nv21", "rgb24", "bgr24", "rgba", "bgra":
		return 8
	case "p010le", "p010be":
		return 10
	case "p016le", "p016be":
		return 16
	}
	if groups := planarDepth.FindStringSubmatch(format); groups != nil {
		depth, _ := strconv.Atoi(groups[1])
		return depth
	}
	return 0
}

func frameRate(value string) float64 {
	numerator, denominator, ok := strings.Cut(value, "/")
	if !ok {
		return 0
	}
	n, errN := strconv.ParseUint(numerator, 10, 32)
	d, errD := strconv.ParseUint(denominator, 10, 32)
	if errN != nil || errD != nil || d == 0 {
		return 0
	}
	return float64(n) / float64(d)
}

// StreamColor describes a video track independently of the primary summary.
func StreamColor(s Stream) string {
	if s.Type != "video" {
		return ""
	}
	return classifyColor(s)
}

func classifyColor(s Stream) string {
	hdr := s.Transfer == "smpte2084" || s.Transfer == "arib-std-b67"
	sdr := s.Transfer == "bt709" || s.Transfer == "smpte170m" || s.Transfer == "iec61966-2-1"
	for _, kind := range s.SideData {
		t := strings.ToLower(kind)
		if strings.Contains(t, "hdr") || strings.Contains(t, "dovi") || strings.Contains(t, "dolby vision") ||
			strings.Contains(t, "mastering display") || strings.Contains(t, "content light") {
			hdr = true
		}
	}
	if sdr && (hdr || (s.Transfer == "bt709" && ((s.Primaries != "" && s.Primaries != "bt709") || (s.Space != "" && s.Space != "bt709")))) {
		return "conflict"
	}
	if hdr {
		return "hdr"
	}
	if sdr {
		return "sdr"
	}
	return "unknown"
}
