import test from "node:test";
import assert from "node:assert/strict";
import {
    fileName,
    formatBytes,
    formatDeviceFailure,
    formatColor,
    formatDate,
    formatDuration,
    formatReduction,
} from "../src/lib/format.ts";
import { link, pages, route } from "../src/lib/routes.ts";
import { read, write } from "../src/lib/storage.ts";
import { en } from "../src/locales/en.ts";
import { es } from "../src/locales/es.ts";

test("historical reduction uses the signed change and original size", () => {
    assert.equal(formatReduction("60", "250", "en"), "24%");
    assert.equal(formatReduction("-5", "20", "en"), "-25%");
    assert.equal(formatReduction("0", "0", "es"), "—");
    assert.equal(formatReduction("0", "5", "en"), "0%");
});

test("storage holds, recovery advice and missing color tags are localized", () => {
    for (const code of [
        "insufficient_space",
        "read_only_storage",
        "output_deleted",
        "removal_recovery",
        "operation_error",
        "retention_active",
        "recovery_mode_required",
        "worker_capacity",
    ]) {
        assert.ok(en.errors[code] && es.errors[code]);
        assert.notEqual(en.errors[code], es.errors[code]);
    }
    for (const t of [en, es]) {
        assert.equal(formatColor("", t), t.unknown);
        assert.equal(formatColor("unknown", t), t.unknown);
        assert.equal(formatColor("conflict", t), t.colorConflict);
        assert.equal(formatColor("sdr", t), "SDR");
        assert.equal(formatColor("hdr", t), "HDR");
        assert.ok(t.profile.previewExpired && t.profile.restartPreview);
    }
});

test("binary thresholds cover bytes to petabytes with the existing precision", () => {
    assert.equal(formatBytes("0"), "0 B");
    assert.equal(formatBytes("1023"), "1023 B");
    assert.equal(formatBytes("1536"), "2 KB");
    assert.equal(formatBytes(String(1024n ** 2n)), "1.0 MB");
    assert.equal(formatBytes(String(1024n ** 3n)), "1.00 GB");
    assert.equal(formatBytes(String(1024n ** 4n)), "1.00 TB");
    assert.equal(formatBytes(String(1024n ** 5n)), "1.00 PB");
    assert.equal(formatBytes(String(1024n ** 6n)), "1024.00 PB");
    assert.equal(formatBytes(String((-3n * 1024n ** 4n) / 2n), "es"), "−1,50 TB");
});

test("large byte strings retain precision on either side of a rounding boundary", () => {
    const a = 1024n ** 5n;
    const before = (a * 200001n) / 200n;
    assert.equal(formatBytes(String(before)), "1000.00 PB");
    assert.equal(formatBytes(String(before + 1n)), "1000.01 PB");
    assert.equal(formatBytes(null), "—");
    assert.equal(formatBytes("nan"), "—");
});

test("file, duration and timestamp labels distinguish absent values", () => {
    assert.equal(fileName("/media/series/A<&>.mkv"), "A<&>.mkv");
    assert.equal(fileName(""), "");
    assert.equal(formatDuration(0), "—");
    assert.equal(formatDuration(61_999), "01:01");
    assert.equal(formatDuration(11700_000), "3:15:00");
    assert.equal(formatDate(0, "es"), "—");
});

test("preserve the dashboard tabs and filters in direct links", () => {
    const getRoute = (path) => route(new URL(path, "https://example.invalid"));
    for (const page of pages) assert.equal(getRoute(link(page)).page, page);
    assert.deepEqual(getRoute("/dashboard?tab=files&filter=failed"), { page: "files", filter: "failed" });
    assert.equal(getRoute("/settings/?tab=files").page, "settings");
    assert.equal(getRoute("/dashbaord?tab=logs").page, "logs");
    assert.equal(getRoute("/dashboard?tab=__proto__").page, "overview");
    assert.equal(getRoute(link("files", "a&tab=jobs")).filter, "a&tab=jobs");
});

test("both languages have identical non-empty interface keys", () => {
    function inspect(a, b) {
        assert.deepEqual(Object.keys(a).sort(), Object.keys(b).sort());
        for (const [key, value] of Object.entries(a)) {
            if (typeof value === "string") {
                assert.ok(value.trim() && b[key].trim());
            } else inspect(value, b[key]);
        }
    }
    inspect(en, es);
    for (const page of pages) assert.ok(en.pages[page]);
});

test("storage access is optional", () => {
    assert.equal(read("sessionStorage", "key"), null);
    assert.doesNotThrow(() => write("localStorage", "lang", "es"));
});

test("hardware failures show the trial and localized reason without arbitrary messages", () => {
    for (const t of [en, es]) {
        const prefix = "hevc_vaapi · " + t.profile.bits["10"] + " · ";
        for (const code of ["hevc_sps_conflict", "hevc_sps_invalid", "frame_geometry", "frame_format"]) {
            assert.equal(formatDeviceFailure("hevc_vaapi:10:" + code, t), prefix + t.errors[code]);
        }
        for (const [code, detail] of Object.entries(t.gpuReasons)) {
            assert.equal(formatDeviceFailure("hevc_vaapi:10:" + code, t), prefix + detail);
        }
        assert.equal(formatDeviceFailure("device_access_blocked", t), t.gpuReasons.device_access_blocked);
        assert.equal(formatDeviceFailure("hevc_vaapi:10:/private", t), t.preflightFailed);
        assert.equal(formatDeviceFailure("constructor", t), t.preflightFailed);
    }
});
