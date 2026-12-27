package media

import (
	"strings"
	"testing"
)

func TestSplitAMDHEVC(t *testing.T) {
	streams := []Stream{
		{Index: 0, Type: "video", Codec: "mjpeg", Disposition: map[string]int{"attached_pic": 1}},
		{Index: 1, Type: "subtitle", Codec: "subrip"},
		{Index: 2, Type: "video", Codec: "h264", PixelFormat: "yuv420p"},
		{Index: 3, Type: "attachment", Codec: "ttf"},
		{Index: 4, Type: "audio", Codec: "eac3"},
	}
	args := "-map 0:a -map 0:v -map 0:s -map 0:t -c copy -c:v:1 hevc_vaapi -pix_fmt:v:1 p010le -qp 26 -threads:v 2 -threads:v:1 1 -c:a:0 aac -b:a:0 128k -fps_mode:v passthrough"
	video, mux, err := SplitAMDHEVC(strings.Fields(args), streams)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(video, " ") != "-map 0:2 -c:v:0 hevc_vaapi -qp 26 -threads:v 2 -threads:v:0 1 -fps_mode:v passthrough -filter:v:0 format=p010le,hwupload -enc_time_base:v demux" ||
		strings.Join(mux, " ") != "-map 0:4 -map 0:0 -map 1:v:0 -map 0:1 -map 0:3 -c copy -c:a:0 aac -b:a:0 128k -bsf:v:1 hevc_metadata" {
		t.Fatal(video, mux)
	}
	for _, bad := range []string{args + " -i pipe:1", args + " -bsf:v hevc_metadata", args + " -filter:v hwupload", strings.Replace(args, "hevc_vaapi", "hevc_qsv", 1), strings.Replace(args, ":v:1", ":v:0", 1), strings.Replace(args, "0:a", "1:a", 1)} {
		if _, _, err := SplitAMDHEVC(strings.Fields(bad), streams); err == nil {
			t.Fatal(bad)
		}
	}
	streams[0] = Stream{Index: 0, Type: "video", Codec: "h264", PixelFormat: "yuv420p"}
	video, mux, err = SplitAMDHEVC(strings.Fields("-map 0 -c copy -c:v hevc_vaapi -r:v 25"), streams)
	if err != nil || !strings.HasPrefix(strings.Join(video, " "), "-map 0:0 -map 0:2 ") || strings.Contains(strings.Join(video, " "), "demux") || !strings.Contains(strings.Join(mux, " "), "-map 1:v:0 -map 0:1 -map 1:v:1 ") {
		t.Fatal(video, mux, err)
	}
}
