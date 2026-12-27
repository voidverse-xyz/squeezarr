import test from "node:test";
import assert from "node:assert/strict";
import { acceleration, attempts, profile, worker } from "../src/api/contracts.ts";
import { createProfile, deviceChoices, formProfile } from "../src/lib/profiles.ts";

function edit(profile, fields) {
    const form = new FormData();
    for (const [key, value] of Object.entries(fields)) form.set(key, value);
    return formProfile(profile, form);
}

test("universal modes preserve codec and depth without storing stale FFmpeg options", () => {
    for (const mode of ["cpu", "hardware", "preferred", "auto", "backend", "device"]) {
        const result = edit(createProfile(), {
            acceleration: mode,
            codec: "hevc",
            bitDepth: "10",
            device: "render-one/drm-0000:03:00.0",
            backend: "qsv",
            flags: "-c:v libx264",
            fallbackFlags: "-c:v h264_nvenc",
        });
        const expected = { mode, codec: "hevc", bitDepth: 10 };
        if (mode === "device") Object.assign(expected, { workerId: "render-one", deviceId: "drm-0000:03:00.0" });
        if (mode === "backend") expected.backend = "qsv";
        assert.deepEqual(profile.parse(result).acceleration, expected);
        assert.equal(result.flags, "");
        assert.equal(result.fallbackFlags, "");
        const custom = edit(result, {
            acceleration: "custom",
            flags: "-c:v hevc_vaapi",
            fallbackFlags: "-c:v libx265",
        });
        assert.equal(custom.acceleration, undefined);
        assert.equal(custom.flags, "-c:v hevc_vaapi");
        assert.equal(custom.fallbackFlags, "-c:v libx265");
    }
});

test("invalid output depths, backend combinations and device paths cannot be submitted", () => {
    for (const fields of [
        { codec: "h264" },
        { bitDepth: "12" },
        { acceleration: "backend", backend: "nvenc", codec: "vp9" },
        { acceleration: "backend", backend: "custom" },
        { acceleration: "device", device: "render-one" },
        { acceleration: "device", device: "worker//dev/dri/renderD128" },
        { acceleration: "device", device: "worker/../card1" },
    ]) {
        assert.throws(
            () => edit(createProfile(), { acceleration: "auto", codec: "hevc", bitDepth: "10", ...fields }),
            /invalid_acceleration/,
        );
    }
    assert.equal(acceleration.safeParse({ mode: "cpu", codec: "hevc", bitDepth: 10, backend: "qsv" }).success, false);
});

test("simulated device choices match verified tuples and distinguish identical device IDs across workers", () => {
    const gpu = (id, vendor, backend, depth) => ({
        id,
        vendor,
        limit: 1,
        formats: [
            {
                backend,
                encoder: "hevc_" + backend,
                bitDepth: depth,
                pixelFormat: depth === 8 ? "yuv420p" : "yuv420p10le",
            },
            { backend, encoder: "av1_" + backend, bitDepth: 10, pixelFormat: "yuv420p10le" },
        ],
    });
    const node = (id, devices, slots = 1) =>
        worker.parse({
            id,
            name: "Server",
            version: "test",
            lastSeen: 1,
            paused: false,
            status: "idle",
            slots,
            capabilities: {
                landlockAbi: 5,
                ffmpegVersion: "test",
                ffprobeVersion: "test",
                hardwareStatus: devices.length ? "verified" : "device_access_blocked",
                devices,
            },
        });
    const pool = [
        node("monitor", [gpu("a", "AMD", "vaapi", 10)], 0),
        node("render1", [gpu("a", "AMD", "vaapi", 8), gpu("b", "Intel", "qsv", 10)]),
        node("render2", [gpu("b", "NVIDIA", "nvenc", 10)]),
        node("cpu", []),
    ];
    const options = deviceChoices(pool, "hevc", 10);
    assert.deepEqual(
        options.map((option) => option.value),
        ["render1/b", "render2/b"],
    );
    assert.equal(deviceChoices(pool, "hevc", 8)[0].value, "render1/a");
    assert.equal(deviceChoices(pool, "av1", 10).length, 3);
    assert.deepEqual(deviceChoices(pool, "vp9", 10), []);
});

test("GPU telemetry distinguishes measured zero from unavailable and history retains assignments", () => {
    const sample = worker.parse({
        id: "local",
        name: "local",
        version: "test",
        lastSeen: 1,
        paused: false,
        status: "idle",
        sessions: { a: 0, b: 1 },
        telemetry: [
            { id: "a", gpuPercent: 0, memoryBytes: "0" },
            { id: "b", videoPercent: 32.1 },
        ],
    });
    assert.equal(sample.sessions.a, 0);
    assert.equal(sample.telemetry[0].gpuPercent, 0);
    assert.equal(sample.telemetry[0].memoryBytes, "0");
    assert.equal(sample.telemetry[1].gpuPercent, undefined);
    assert.equal(sample.telemetry[1].videoPercent, 32.1);
    const prior = {
        id: "1",
        jobId: "sample",
        workerId: "local",
        startedAt: 1,
        finishedAt: 2,
        outcome: "succeeded",
        reason: "",
        fallback: false,
    };
    const items = [
        prior,
        { ...prior, id: "2", gpuId: "a", encoder: "hevc_vaapi", backend: "vaapi" },
        { ...prior, id: "3", encoder: "libx265", backend: "cpu", fallback: true },
    ];
    assert.deepEqual(attempts.parse({ items, total: 3 }).items, items);
});
