package media

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

const probeJSON = `{
  "format":{"format_name":"matroska,webm","size":"9007199254740993","duration":"10.000499","bit_rate":"4000000"},
  "chapters":[{"start_time":"0","end_time":"10","tags":{"title":"Intro"}}],
  "streams":[
    {"index":0,"codec_type":"video","codec_name":"h264","width":1920,"height":1080,
     "pix_fmt":"yuv420p","color_transfer":"bt709","avg_frame_rate":"24/1",
     "nb_read_frames":"240","nb_read_packets":"240","disposition":{"attached_pic":0}},
    {"index":2,"codec_type":"audio","codec_name":"aac","sample_rate":"48000","channels":2,"channel_layout":"stereo",
     "nb_read_frames":"469","nb_read_packets":469,"tags":{"language":"ENG"}},
    {"index":3,"codec_type":"subtitle","codec_name":"subrip","disposition":{"forced":1},
     "nb_read_packets":"3","tags":{"language":"spa"}}
  ]
}`

func testFacts(t *testing.T) Facts {
	t.Helper()
	f, err := ParseProbe([]byte(probeJSON))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestProbePreservesExactBytesAndTrackMetadata(t *testing.T) {
	f := testFacts(t)
	if f.Bytes != 9007199254740993 || f.DurationMS != 10000 || f.Bitrate != 4000000 || f.Container != "matroska" {
		t.Errorf("wrong format summary: %+v", f)
	}
	if f.Width != 1920 || f.Height != 1080 || f.Codec != "h264" || f.BitDepth != 8 || f.Color != "sdr" {
		t.Errorf("wrong video summary: %+v", f)
	}
	if StreamColor(f.Streams[0]) != "sdr" || StreamColor(f.Streams[1]) != "" {
		t.Error("invalid per-track color labels")
	}
	if len(f.Streams) != 3 || f.Streams[0].FrameRate != 24 || f.Streams[1].Language != "eng" ||
		f.Streams[1].Packets != 469 || f.Streams[1].SampleRate != 48000 ||
		f.Streams[2].Disposition["forced"] != 1 || f.Chapters[0].Title != "Intro" {
		t.Errorf("incomplete track metadata: %+v", f)
	}
	raw, err := json.Marshal(f)
	if err != nil || !strings.Contains(string(raw), `"bytes":"9007199254740993"`) {
		t.Errorf("unexpected bytes JSON: %s, %v", raw, err)
	}
}

func TestProbeRejectsInvalidReport(t *testing.T) {
	for _, raw := range []string{
		"", "null", "{}", probeJSON + "{}",
		strings.Replace(probeJSON, `"video"`, `"audio"`, 1),
		strings.Replace(probeJSON, `"attached_pic":0`, `"attached_pic":1`, 1),
		strings.Replace(probeJSON, `"index":3`, `"index":2`, 1),
		strings.Replace(probeJSON, `"10.000499"`, `"NaN"`, 1),
		strings.Replace(probeJSON, `"10.000499"`, `"1e308"`, 1),
		strings.Replace(probeJSON, `"9007199254740993"`, `"9223372036854775808"`, 1),
		strings.Replace(probeJSON, `"nb_read_packets":"3"`, `"nb_read_packets":"-1"`, 1),
		strings.Replace(probeJSON, `"width":1920`, `"width":-1`, 1),
	} {
		if _, err := ParseProbe([]byte(raw)); err == nil {
			t.Errorf("accepted invalid report %q", raw)
		}
	}
}

func TestProbeUnknownIsNotZeroDurationEvidence(t *testing.T) {
	f, err := ParseProbe([]byte(`{"format":{"duration":"N/A","bit_rate":"N/A"},"streams":[
        {"codec_type":"video","disposition":{"attached_pic":1},"codec_name":"mjpeg"},
        {"codec_type":"video","codec_name":"hevc","avg_frame_rate":"0/0","pix_fmt":"yuv420p10le"}
    ]}`))
	if err != nil {
		t.Fatal(err)
	}
	if f.Codec != "hevc" || f.Color != "unknown" || f.BitDepth != 10 || f.DurationMS != 0 || f.Streams[1].FrameRate != 0 {
		t.Fatalf("invalid primary stream or unknowns: %+v", f)
	}
}

func TestStrictSDRUsesRawStreamEvidence(t *testing.T) {
	p := ProductionProfiles()[0]
	p.Rules.AllowUnknown = true
	const name = "/data/movies/a.MKV"
	for _, tc := range []struct {
		metadata string
		color    string
		want     bool
	}{
		{`"color_transfer":"bt709"`, "sdr", true},
		{`"color_transfer":"bt709","color_primaries":"bt709","color_space":"bt709","side_data_list":[{"side_data_type":"Display Matrix"}]`, "sdr", true},
		{`"color_transfer":"bt709","bits_per_raw_sample":"10"`, "sdr", false},
		{`"color_transfer":"bt709","color_primaries":"bt2020"`, "conflict", false},
		{`"color_transfer":"bt709","color_space":"bt2020nc"`, "conflict", false},
		{`"color_transfer":"bt709","side_data_list":[{"side_data_type":"DOVI configuration record"}]`, "conflict", false},
		{`"color_transfer":"bt709","side_data_list":[{"side_data_type":"unclassified"}]`, "sdr", false},
		{`"color_transfer":"arib-std-b67"`, "hdr", false},
		{`"color_transfer":"smpte2084"`, "hdr", false},
		{`"side_data_list":[{"side_data_type":"Mastering display metadata"}]`, "hdr", false},
		{`"color_transfer":"unknown"`, "unknown", false},
		{`"unrelated":"bt709"`, "unknown", false},
	} {
		raw := strings.Replace(probeJSON, `"color_transfer":"bt709"`, tc.metadata, 1)
		f, err := ParseProbe([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if d := Match(p, name, f); d.Matched != tc.want || f.Color != tc.color {
			t.Errorf("metadata %s got color %q and %+v", tc.metadata, f.Color, d)
		}
	}
	for _, change := range []func(*Facts){
		func(f *Facts) { f.Streams[0].Codec = "hevc" },
		func(f *Facts) { f.Streams[0].Codec = "av1" },
		func(f *Facts) { f.Streams[0].PixelFormat = "yuv420p10le" },
		func(f *Facts) { f.Streams[0].Disposition["attached_pic"] = 1 },
		func(f *Facts) { f.Streams = append(f.Streams, f.Streams[0]) },
		func(f *Facts) { f.Streams = nil },
	} {
		f := testFacts(t)
		change(&f)
		if Match(p, name, f).Matched {
			t.Errorf("accepted unsafe stream data: %+v", f.Streams)
		}
	}
}

func testEvidence() map[int]PacketEvidence {
	return map[int]PacketEvidence{
		0: {Hash: "video", Packets: 240, TimingKnown: true, LastPTS: 9.958, LastEnd: 10, MaxGap: 0.042},
		2: {Hash: "audio", Packets: 469, TimingKnown: true, LastPTS: 9.99, LastEnd: 10, MaxGap: 0.022},
		3: {Hash: "captions", Packets: 3, TimingKnown: true, LastPTS: 8, LastEnd: 9, MaxGap: 4},
	}
}

func TestPacketEvidenceRequiresCompleteIndependentReport(t *testing.T) {
	f := testFacts(t)
	evidence := testEvidence()
	if err := AttachPacketEvidence(&f, evidence); err != nil {
		t.Fatal(err)
	}
	if f.Streams[1].Evidence.Hash != "audio" || f.Streams[2].Evidence.Hash != "captions" {
		t.Fatal("incorrect stream association")
	}
	initial := f.Streams[0].Evidence
	evidence[0] = PacketEvidence{Hash: "changed", Packets: 240}
	evidence[2] = PacketEvidence{Hash: "audio", Packets: 468}
	if AttachPacketEvidence(&f, evidence) == nil || f.Streams[0].Evidence != initial {
		t.Fatal("incomplete report partially applied")
	}
	evidence = testEvidence()
	delete(evidence, 0)
	if AttachPacketEvidence(&f, evidence) == nil {
		t.Fatal("missing stream accepted")
	}
	evidence = testEvidence()
	evidence[1] = PacketEvidence{Hash: "extra", Packets: 2}
	if AttachPacketEvidence(&f, evidence) == nil {
		t.Fatal("untracked packets accepted")
	}
	evidence = testEvidence()
	evidence[2] = PacketEvidence{Hash: "audio", Packets: 469, TimingKnown: true, LastPTS: math.NaN()}
	if AttachPacketEvidence(&f, evidence) == nil {
		t.Fatal("invalid timestamp accepted")
	}
}

func FuzzParseProbe(f *testing.F) {
	f.Add([]byte(probeJSON))
	f.Add([]byte(`{"streams":[{"codec_type":"video"}]}`))
	f.Add([]byte(`{"format":{"duration":"N/A"},"streams":null}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		facts, err := ParseProbe(raw)
		if err != nil {
			return
		}
		if _, err := json.Marshal(facts); err != nil {
			t.Errorf("facts cannot be persisted: %v", err)
		}
		Preview(ProductionProfiles(), "/data/movies/test.mkv", facts)
	})
}
