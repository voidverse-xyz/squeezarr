import test from "node:test";
import assert from "node:assert/strict";
import { attempts, profile, quality } from "../src/api/contracts.ts";
import { createProfile, formProfile } from "../src/lib/profiles.ts";
import { qualityKeys } from "../src/lib/quality.ts";
import { canTest, testRequest, testTargets } from "../src/lib/filetest.ts";
import { en } from "../src/locales/en.ts";
import { es } from "../src/locales/es.ts";

function values(fields) {
    const data = new FormData();
    for (const [key, value] of Object.entries(fields)) data.set(key, value);
    return data;
}

const fields = {
    acceleration: "hardware",
    codec: "hevc",
    bitDepth: "8",
    vaapiQp: "26",
    requireBT709: "on",
    requireSdrH264: "on",
    ssim: "on",
    minSSIM: "0.94",
    minSampleSSIM: "0.88",
    minSavingsPercent: "25",
};
const balanced = formProfile(createProfile(), values(fields));

test("balanced quality settings survive editing while legacy profiles keep implicit defaults", () => {
    const edited = profile.parse(balanced);
    assert.deepEqual(edited.acceleration.quality, { vaapiQp: 26 });
    assert.equal(edited.requireBT709, true);
    assert.equal(edited.requireSdrH264, true);
    assert.equal(edited.rules.minSavingsPercent, 25);
    assert.deepEqual(edited.verification, { minSSIM: 0.94, minSampleSSIM: 0.88 });
    const legacy = formProfile(edited, values({ acceleration: "cpu", codec: "hevc", bitDepth: "8" }));
    assert.equal(legacy.acceleration.quality, undefined);
    assert.equal(legacy.verification, undefined);
    const record = formProfile(edited, values({ ...fields, minSSIM: "0", minSampleSSIM: "0" }));
    assert.deepEqual(record.verification, { minSSIM: 0, minSampleSSIM: 0 });
    for (const minSSIM of ["", "-1", "1.5", "bad"])
        assert.throws(() => formProfile(edited, values({ ...fields, minSSIM })), /invalid_verification/);
});

test("quality inputs follow backend, codec and numeric policy", () => {
    assert.deepEqual(qualityKeys("backend", "hevc", "vaapi"), ["vaapiQp"]);
    assert.deepEqual(qualityKeys("backend", "av1", "vaapi"), []);
    assert.deepEqual(qualityKeys("backend", "vp9", "qsv"), ["qsvQuality"]);
    assert.deepEqual(qualityKeys("cpu", "h264"), ["x264Crf"]);
    assert.deepEqual(qualityKeys("preferred", "hevc"), ["vaapiQp", "nvencCq", "qsvQuality", "x265Crf"]);
    for (const key of ["vaapiQp", "nvencCq", "qsvQuality", "x264Crf", "x265Crf"]) {
        assert.equal(quality.safeParse({ [key]: 0 }).success, key.startsWith("x"));
        assert.equal(quality.safeParse({ [key]: 51 }).success, true);
        for (const value of [-1, 52, 5.5]) assert.equal(quality.safeParse({ [key]: value }).success, false);
    }
    assert.throws(() => formProfile(balanced, values({ ...fields, vaapiQp: "0" })), /invalid_quality/);
    assert.throws(
        () => formProfile(balanced, values({ ...fields, acceleration: "backend", backend: "qsv" })),
        /invalid_quality/,
    );
});

const details = { file: { revision: 18, rootId: "movies", status: "queued", retentionUntil: 0 }, unsettled: false };
const gpu = {
    id: "gpu1",
    vendor: "AMD",
    model: "Radeon",
    formats: [{ encoder: "hevc_vaapi", backend: "vaapi", bitDepth: 8 }],
};
const worker = { id: "node", name: "Test", status: "idle", slots: 1, capabilities: { devices: [gpu] } };
const system = {
    paused: true,
    reviewOnly: false,
    publication: "adjacent",
    activeJobs: 250,
    workers: [worker],
    roots: [{ id: "movies", status: "healthy" }],
};

test("a paused backlog can test one exact GPU with an isolated QP override", () => {
    const request = testRequest(system, details, balanced, true, "node/gpu1", values({ vaapiQp: 27 }));
    assert.deepEqual(request, {
        revision: 18,
        body: { workerId: "node", deviceId: "gpu1", profileId: balanced.id, template: true, quality: { vaapiQp: 27 } },
    });
    assert.equal(balanced.acceleration.quality.vaapiQp, 26);
    assert.equal(testRequest(system, details, balanced, true, "node/gpu1", values({ nvencCq: 27 })), null);
    assert.equal(testRequest(system, details, balanced, true, "node/", values({})), null);
    assert.equal(testRequest(system, details, balanced, true, "node/gpu2", values({})), null);
    for (const change of [
        { paused: false },
        { reviewOnly: true },
        { publication: "disabled" },
        { roots: [] },
        { workers: [{ ...worker, busy: 1 }] },
    ])
        assert.equal(canTest({ ...system, ...change }, details), false);
    assert.equal(canTest(system, { ...details, unsettled: true }), false);
    const pinned = {
        ...balanced,
        acceleration: { ...balanced.acceleration, mode: "device", workerId: "other", deviceId: "gpu1" },
    };
    assert.deepEqual(testTargets(system, pinned), []);
    const ten = { ...balanced, acceleration: { ...balanced.acceleration, bitDepth: 10 } };
    assert.deepEqual(testTargets(system, ten), []);
});

test("attempt history retains zero quality, sample details and localized failure reasons", () => {
    const attempt = {
        id: "1",
        jobId: "job",
        workerId: "local",
        startedAt: 1,
        finishedAt: 2,
        outcome: "rejected",
        reason: "quality_worst",
        fallback: false,
        qualityControl: "crf",
        qualityValue: 0,
        verification: {
            meanSSIM: 0.95,
            worstSSIM: 0.8,
            samples: [{ streamIndex: 0, timeMs: 1200, frames: 48, ssim: 0.8 }],
            reason: "quality_worst",
        },
    };
    assert.deepEqual(attempts.parse({ items: [attempt], total: 1 }).items[0], attempt);
    for (const key of [
        "hevc_sps_conflict",
        "frame_geometry",
        "quality_worst",
        "unexpected_black",
        "unexpected_freeze",
        "test_unavailable",
    ]) {
        assert.ok(en.errors[key] && es.errors[key]);
        assert.notEqual(en.errors[key], es.errors[key]);
    }
});
