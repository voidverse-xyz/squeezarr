import test from "node:test";
import assert from "node:assert/strict";
import { createProfile, formProfile } from "../src/lib/profiles.ts";
import { profile, settings } from "../src/api/contracts.ts";

function values(fields) {
    const data = new FormData();
    for (const [key, value] of Object.entries(fields)) data.set(key, value);
    return data;
}

test("new profiles and custom copies must be explicitly enabled", () => {
    const blank = createProfile();
    assert.equal(blank.enabled, false);
    assert.equal(blank.outputMode, "adjacent");
    const original = { ...blank, enabled: true, isDefault: true, outputMode: "overwrite", requireSdrH264: true };
    const copy = createProfile(original);
    assert.notEqual(copy.id, original.id);
    assert.equal(original.enabled, true);
    assert.equal(copy.enabled, false);
    assert.equal(copy.isDefault, false);
    assert.equal(copy.requireSdrH264, true);
    assert.equal(copy.outputMode, "overwrite");
});

test("profile editing preserves the ID and maps metadata rules with exact byte values", () => {
    const source = createProfile();
    const bytes = "9007199254740993";
    const edited = formProfile(
        source,
        values({
            name: "Movies",
            priority: "1",
            flags: source.flags,
            enabled: "on",
            fileExtensions: ".MKV, mp4",
            matchPattern: "^/media/",
            requireSdrH264: "on",
            minBytes: bytes,
            minSavingsBytes: "1024",
            outputMode: "overwrite",
            deleteOnReject: "on",
            "same-file": "on",
            minSavingsPercent: "9.25",
            bitDepths: "8,10",
            maxWidth: "1920",
            videoCodecs: "h264, H264",
            colors: "sdr",
            hasSubtitles: "false",
            forcedSubtitles: "",
            excludePattern: "/extra/",
            languages: "EN,es",
        }),
    );
    assert.equal(profile.parse(edited).id, source.id);
    assert.equal(edited.enabled, true);
    assert.equal(edited.requireSdrH264, true);
    assert.equal(edited.outputMode, "overwrite");
    assert.deepEqual(edited.filters, ["same-file"]);
    assert.equal(edited.deleteOnReject, true);
    assert.deepEqual(edited.fileExtensions, ["mkv", "mp4"]);
    assert.deepEqual(edited.rules.languages, ["en", "es"]);
    assert.deepEqual(edited.rules.videoCodecs, ["h264"]);
    assert.deepEqual(edited.rules.bitDepths, [8, 10]);
    assert.equal(edited.rules.maxWidth, 1920);
    assert.equal(edited.rules.minBytes, bytes);
    assert.equal(edited.rules.minSavingsBytes, "1024");
    assert.equal(edited.rules.minSavingsPercent, 9.25);
    assert.equal(edited.rules.hasSubtitles, false);
    assert.equal(edited.rules.forcedSubtitles, undefined);
    assert.equal(source.rules, undefined);
});

test("invalid limits and lists are rejected before preview or save", () => {
    for (const entry of [
        { bitDepths: "8,999" },
        { minBytes: "450", maxBytes: "400" },
        { maxHeight: "-10" },
        { minBytes: "9223372036854775808" },
        { maxBitrate: "9007199254740993" },
        { minSavingsBytes: "5x" },
    ]) {
        assert.throws(() => formProfile(createProfile(), values(entry)), /invalidRange/);
    }
    assert.throws(() => formProfile(createProfile(), values({ videoCodecs: "h264,,hevc" })), /invalidList/);
});

test("profile edits preserve literal whitespace in path expressions and output names", () => {
    const draft = formProfile(
        createProfile(),
        values({ matchPattern: "^/movies/Film ", excludePattern: " Trailer", prefix: "Preview ", suffix: " Small" }),
    );
    assert.equal(draft.matchPattern, "^/movies/Film ");
    assert.equal(draft.rules.excludePattern, " Trailer");
    assert.equal(draft.prefix, "Preview ");
    assert.equal(draft.suffix, " Small");
});

test("round-tripping settings preserves optional fields added by a newer monitor", () => {
    const config = {
        videoExtensions: ["mp4"],
        autoScanIntervalMinutes: 5,
        revision: 2,
        transcodeSettings: [{ ...createProfile(), rules: { futureAttribute: 4 } }],
        futureSetting: "value",
    };
    assert.deepEqual(settings.parse(config), config);
});
