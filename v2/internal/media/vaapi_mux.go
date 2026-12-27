package media

import (
	"errors"
	"strconv"
	"strings"
)

// SplitAMDHEVC routes only the selected HEVC tracks through the video pipe.
// The final muxer gets other tracks from the original, in the profile's order.
// Neither numeric input references nor pipe options come from the wire.
func SplitAMDHEVC(args []string, streams []Stream) (video, mux []string, err error) {
	opts, err := parseArgs(args)
	if err != nil || HardwareEncoder(args) != "hevc_vaapi" {
		return nil, nil, errors.New("invalid_vaapi_plan")
	}
	tracks, err := resolveTracks(opts, streams)
	if err != nil {
		return nil, nil, err
	}
	ordinal := 0
	var target string
	for _, track := range tracks {
		if track.input.Index < 0 {
			return nil, nil, errors.New("invalid_mapping")
		}
		original := "0:" + strconv.Itoa(track.input.Index)
		if track.encoder == "hevc_vaapi" {
			video = append(video, "-map", original)
			mux = append(mux, "-map", "1:v:"+strconv.Itoa(ordinal))
			ordinal++
		} else {
			mux = append(mux, "-map", original)
		}
	}
	if ordinal == 0 {
		return nil, nil, errors.New("missing_video")
	}
	for _, o := range opts {
		if o.name == "-c" && o.value == "hevc_vaapi" {
			target = o.selector
		}
	}
	var timing, convertRate, base bool
	var settings []string
	for _, o := range opts {
		if o.name == "-map" {
			continue
		}
		flag := o.name + o.selector
		// Audio encoders, data, subtitles, and container options belong
		// exclusively to the final muxer. Preserve all audio ordinals.
		if (o.selector != "" && !strings.HasPrefix(o.selector, ":v")) || oneOf(o.name, "-movflags", "-shortest", "-ac", "-ar", "-channel_layout") {
			mux = append(mux, flag)
			if o.value != "" {
				mux = append(mux, o.value)
			}
			continue
		}
		if o.name == "-c" && o.value == "copy" {
			mux = append(mux, flag, o.value)
			continue
		}
		if o.selector == "" && oneOf(o.name, "-threads", "-b", "-q") {
			mux = append(mux, o.name+":a", o.value)
		}
		// When a single video was targeted it is the only NUT output.
		if target != ":v" && strings.HasPrefix(o.selector, ":v:") {
			if o.selector != target {
				return nil, nil, errors.New("unmatched_stream_selector")
			}
			flag = o.name + ":v:0"
		}
		if oneOf(o.name, "-fps_mode", "-r", "-vsync") {
			timing = true
			convertRate = convertRate || o.name == "-r" || !oneOf(o.value, "passthrough", "0")
		}
		base = base || o.name == "-enc_time_base"
		settings = append(settings, flag, o.value)
	}
	flags, _, err := EncoderArgs(settings)
	if err != nil {
		return nil, nil, err
	}
	video = append(video, flags...)
	if !timing {
		video = append(video, "-fps_mode:v", "passthrough")
	}
	if !base && !convertRate {
		video = append(video, "-enc_time_base:v", "demux")
	}
	// Reframe the extracted Annex B configuration through FFmpeg's HEVC
	// parser without requesting metadata edits. Otherwise the last hvcC
	// PPS can include a trailing zero from the next start code.
	mux = append(mux, "-bsf"+target, "hevc_metadata")
	return video, mux, nil
}
