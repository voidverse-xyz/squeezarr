import { test } from "node:test";
import assert from "node:assert/strict";
import { createClient } from "../src/api/client.ts";
import * as contracts from "../src/api/contracts.ts";

function response(data = null, status = 200, output = "ok") {
    return Response.json({ success: status < 400, output, data }, { status });
}

test("discover passwordless mode using a same-origin read with no credentials", async (t) => {
    const payload = { authenticated: true, passwordless: true };
    const client = createClient("", () => assert.fail("unexpected session expiry"));
    const fetch = t.mock.method(globalThis, "fetch", async () => response(payload));
    assert.deepEqual(await client.request("auth/session", contracts.session), payload);
    const [url, { method, headers, cache, redirect }] = fetch.mock.calls[0].arguments;
    assert.equal(url, "/api/v2/auth/session");
    assert.equal(method, "GET");
    assert.equal(cache, "no-store");
    assert.equal(redirect, "error");
    assert.equal(headers.has("Authorization"), false);
    assert.equal(headers.has("Idempotency-Key"), false);
});

test("writes include the active session, a new idempotency key and quoted revision", async (t) => {
    const client = createClient("example", () => {});
    const fetch = t.mock.method(globalThis, "fetch", async () => response());
    await client.write("settings", { method: "PUT", body: { revision: 8 }, revision: 8 });
    await client.write("files/media/stop", { revision: 42 });
    const [put, post] = fetch.mock.calls.map((call) => call.arguments[1]);
    assert.equal(put.method, "PUT");
    assert.equal(put.headers.get("Authorization"), "Bearer example");
    assert.equal(put.headers.get("If-Match"), '"8"');
    assert.equal(put.headers.get("Content-Type"), "application/json");
    assert.deepEqual(JSON.parse(put.body), { revision: 8 });
    assert.equal(post.method, "POST");
    assert.equal(post.body, "{}");
    assert.equal(post.headers.get("If-Match"), '"42"');
    assert.match(put.headers.get("Idempotency-Key"), /^[a-f0-9]{32}$/);
    assert.notEqual(put.headers.get("Idempotency-Key"), post.headers.get("Idempotency-Key"));
});

test("401 on a protected route expires the session, wrong login does not", async (t) => {
    const expired = t.mock.fn();
    const client = createClient("", expired);
    t.mock.method(globalThis, "fetch", async (url) =>
        response(null, 401, url.endsWith("login") ? "invalid_password" : "unauthorized"),
    );
    await assert.rejects(client.request("auth/login", contracts.login, { method: "POST" }), {
        message: "invalid_password",
        ambiguous: false,
    });
    assert.equal(expired.mock.callCount(), 0);
    await assert.rejects(client.request("system", contracts.system), { message: "unauthorized" });
    assert.equal(expired.mock.callCount(), 1);
});

test("never replay a write when its outcome is uncertain", async (t) => {
    const client = createClient("", () => {});
    const fetch = t.mock.method(globalThis, "fetch", async () => {
        throw new Error("interrupted");
    });
    await assert.rejects(client.write("scans"), { message: "connection_failed", ambiguous: true });
    fetch.mock.mockImplementation(async () => response(null, 503, "request_timeout"));
    await assert.rejects(client.write("scans"), { message: "request_timeout", ambiguous: true });
    fetch.mock.mockImplementation(async () => response(null, 409, "settings_conflict"));
    await assert.rejects(client.write("settings"), { message: "settings_conflict", ambiguous: false });
    assert.equal(fetch.mock.callCount(), 3);
});

test("reject malformed payloads before showing controls", async (t) => {
    const client = createClient("", () => {});
    const fetch = t.mock.method(globalThis, "fetch", async () => response({ paused: true }));
    await assert.rejects(client.request("system", contracts.system), { message: "invalid_response" });
    fetch.mock.mockImplementation(async () => Response.json({}));
    await assert.rejects(client.write("scans"), { message: "invalid_response", ambiguous: true });
});

test("cancellation fences requests before and during a fetch", async (t) => {
    const client = createClient("", () => {});
    const c = new AbortController();
    const fetch = t.mock.method(
        globalThis,
        "fetch",
        (_, options) =>
            new Promise((resolve, reject) => {
                options.signal.addEventListener("abort", () => reject(options.signal.reason));
            }),
    );
    const old = client.request("files", contracts.files, { signal: c.signal });
    c.abort();
    await assert.rejects(old, { name: "AbortError" });
    await assert.rejects(client.request("files", contracts.files, { signal: c.signal }), { name: "AbortError" });
    assert.equal(fetch.mock.callCount(), 1);
});

test("accept nullable telemetry, decimal byte strings and bounded cursor pages", () => {
    const metric = {
        id: "worker",
        name: "Worker",
        status: "idle",
        lastSeen: 0,
        version: "2",
        paused: false,
        memoryBytes: null,
        cpuPercent: null,
    };
    const system = {
        version: "2",
        paused: true,
        reviewOnly: true,
        roots: [],
        workers: [metric],
        counts: { total: 0 },
        bytes: "9007199254740993",
        savedBytes: "0",
        changeBytes: "-1",
        replacements: 1,
        activeJobs: 0,
    };
    assert.equal(contracts.system.parse(system).bytes, system.bytes);
    assert.equal(contracts.system.parse(system).reviewOnly, true);
    assert.equal(contracts.system.parse(system).changeBytes, "-1");
    assert.throws(() => contracts.system.parse({ ...system, replacements: -1 }));
    assert.throws(() => contracts.system.parse({ ...system, changeBytes: -1 }));
    assert.throws(() => contracts.system.parse({ ...system, reviewOnly: undefined }));
    assert.throws(() => contracts.system.parse({ ...system, bytes: 42 }));
    assert.throws(() => contracts.system.parse({ ...system, bytes: "1.4" }));
    assert.equal(contracts.files.parse({ items: [], total: 0, nextCursor: null }).total, 0);
    assert.equal(contracts.jobs.parse({ items: [], total: 0 }).total, 0);
});

test("read worker capability checks, active jobs and accurate storage counters", () => {
    const worker = {
        id: "node",
        name: "Worker",
        status: "busy",
        lastSeen: 1,
        version: "2",
        paused: false,
        slots: 2,
        busy: 1,
        cpuPercent: 254,
        hostname: "fixture",
        platform: "linux",
        architecture: "amd64",
        cores: 4,
        load: 1.25,
        uptimeSeconds: 300,
        connectedAt: 1,
        gpuAvailable: false,
        recoveredScratch: 2,
        unresolvedScratch: 1,
        scratchRecovery: true,
        gpuPercent: null,
        gpuMemoryBytes: null,
        gpuMemoryLimitBytes: null,
        memoryBytes: "123",
        memoryLimitBytes: "1024",
        availableBytes: "4096",
        capabilities: {
            landlockAbi: 6,
            ffmpegVersion: "7",
            ffprobeVersion: "7",
            encoders: ["libx265"],
            hardwareStatus: "device_access_blocked",
        },
    };
    const system = {
        version: "2",
        paused: false,
        reviewOnly: false,
        roots: [],
        workers: [worker],
        counts: { total: 1 },
        bytes: "100",
        savedBytes: "0",
        changeBytes: "80",
        replacements: 2,
        retainedBytes: "180",
        originalBytes: "180",
        adjacentBytes: "45",
        activeJobs: 1,
        retentionDays: 7,
        publication: "controlled",
    };
    assert.deepEqual(contracts.system.parse(system), system);
    assert.throws(() =>
        contracts.worker.parse({ ...worker, capabilities: { ...worker.capabilities, hardwareStatus: undefined } }),
    );
    assert.equal(
        contracts.worker.parse({ ...worker, capabilities: { ...worker.capabilities, hardwareStatus: "" } }).capabilities
            .hardwareStatus,
        "",
    );
    const job = {
        revision: 9,
        priority: 15,
        canPrioritize: false,
        dueAt: 0,
        stage: "encoding",
        id: "one",
        kind: "transcode",
        status: "running",
        rootId: "media",
        path: "example.mkv",
        reason: "",
        createdAt: 1,
        startedAt: 2,
        finishedAt: 0,
        attempts: 1,
        progress: 22.6,
        workerId: "node",
        profileId: "movies",
        profileName: "Movies",
        width: 1920,
        height: 1080,
        durationMs: 1000,
        codec: "h264",
        bytes: "9007199254740993",
        outputMode: "adjacent",
        speed: 1.3,
        fps: 27.5,
        etaSeconds: 42.9,
    };
    assert.deepEqual(contracts.job.parse(job), job);
});
