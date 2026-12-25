import { test } from "node:test";
import assert from "node:assert/strict";
import { getMatchingSettings, isSdrH264 } from "../services/probe.js";

const video = { codec_type: "video", codec_name: "h264", color_transfer: "bt709", pix_fmt: "yuv420p" };
const media = { streams: [video, { codec_type: "audio" }, { codec_type: "subtitle" }] };

test("SDR selection requires explicit matching metadata and one video stream", () => {
    assert.equal(isSdrH264(media), true);
    for (const invalid of [undefined, {}, { streams: [] }, { streams: [video, video] }])
        assert.equal(isSdrH264(invalid), false);
    for (const override of [
        { codec_name: "hevc" },
        { codec_name: "av1" },
        { pix_fmt: "yuv420p10le" },
        { color_transfer: undefined },
        { color_transfer: "smpte2084" },
        { color_transfer: "arib-std-b67" },
        { color_primaries: "bt2020" },
        { color_space: "bt2020nc" },
        { disposition: { attached_pic: 1 } },
        { side_data_list: [{ side_data_type: "DOVI configuration record" }] },
    ]) {
        assert.equal(isSdrH264({ streams: [{ ...video, ...override }] }), false);
    }
});

test("metadata, extension and path filters all apply, while legacy profiles still match", async () => {
    const safe = { requireSdrH264: true, fileExtensions: ["mkv"], matchPattern: "^/data/tv/" };
    const legacy = {};
    for (const [path, probe] of [
        ["/data/tv/a.mkv", null],
        ["/data/tv/a.mp4", media],
        ["/data/movies/a.mkv", media],
    ]) {
        assert.deepEqual(await getMatchingSettings([safe, legacy], path, probe), [legacy]);
    }
    assert.deepEqual(await getMatchingSettings([safe], "/data/tv/a.mkv", media), [safe]);
});
