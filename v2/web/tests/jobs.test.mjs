import { test } from "node:test";
import assert from "node:assert/strict";
import { createClient } from "../src/api/client.ts";
import { job, jobs, attempts } from "../src/api/contracts.ts";
import { priorityRequest, canEditPriority, jobPath, attemptPath, jobMetrics, jobProgress } from "../src/lib/jobs.ts";

const queued = {
    id: "task",
    kind: "transcode",
    manual: false,
    status: "waiting",
    rootId: "folder",
    path: "film.mkv",
    reason: "transcode_retry",
    createdAt: 12,
    startedAt: 18,
    dueAt: 40,
    finishedAt: 0,
    attempts: 1,
    progress: null,
    priority: 7,
    revision: 5,
    stage: "",
    canPrioritize: true,
};
const draft = { revision: 5, value: "0" };

test("only running attempts expose live samples and accumulate elapsed time", () => {
    const job = { ...queued, startedAt: 1000, speed: 1.5, fps: 30, etaSeconds: 80, progress: 70 };
    for (const status of ["waiting", "pending", "held", "paused"]) {
        const inactive = { ...job, status };
        assert.equal(jobProgress(inactive), null);
        assert.deepEqual(jobMetrics(inactive, "en", 61_000), { speed: null, fps: null, eta: null, elapsed: "—" });
    }
    const active = { ...job, status: "running" };
    assert.equal(jobProgress(active), 70);
    assert.equal(jobProgress({ ...active, progress: 0 }), 0);
    assert.deepEqual(jobMetrics(active, "en", 61_000), { speed: "1.5×", fps: "30", eta: "01:20", elapsed: "01:00" });
    const done = { ...job, status: "succeeded", finishedAt: 65_000 };
    assert.equal(jobProgress(done), null);
    assert.deepEqual(jobMetrics(done, "en", 81_000), { speed: null, fps: null, eta: null, elapsed: "01:04" });
});

test("jobs require a stage, retry time, revision and nullable bounded priority", () => {
    const sample = [queued, { ...queued, kind: "probe", priority: null, canPrioritize: false }];
    const page = { items: sample, total: sample.length };
    assert.deepEqual(jobs.parse(page), page);
    for (const stage of ["inspecting", "encoding", "verifying", "publishing"]) {
        const active = { ...queued, status: "running", stage, dueAt: 0, canPrioritize: false };
        assert.deepEqual(job.parse(active), active);
    }
    for (const invalid of [
        { stage: "invalid" },
        { stage: undefined },
        { priority: undefined },
        { priority: 1000 },
        { priority: -1 },
        { priority: 4.5 },
        { dueAt: -1 },
        { revision: 0 },
        { canPrioritize: undefined },
    ]) {
        assert.throws(() => job.parse({ ...queued, ...invalid }));
    }
});

test("priority changes require eligible, current and matching job versions", () => {
    for (const status of ["waiting", "pending"]) {
        const row = { ...queued, status };
        assert.equal(canEditPriority(row, false), true);
        assert.deepEqual(priorityRequest(row, row, draft, false), {
            method: "PUT",
            revision: 5,
            body: { priority: 0 },
        });
        assert.equal(priorityRequest(row, row, { ...draft, value: "999" }, false).body.priority, 999);
    }
    assert.equal(priorityRequest(queued, queued, draft, true), null);
    assert.equal(priorityRequest(queued, queued, { ...draft, revision: 3 }, false), null);
    for (const invalid of [
        { revision: 6 },
        { id: "other" },
        { priority: 10 },
        { canPrioritize: false },
        { status: "running" },
        { status: "held" },
        { kind: "probe" },
        { kind: "scan" },
        { manual: true },
        { priority: null },
    ]) {
        const updated = { ...queued, ...invalid };
        assert.equal(priorityRequest(queued, updated, draft, false), null);
        assert.equal(priorityRequest(updated, queued, draft, false), null);
    }
    for (const value of ["", "7", "-1", "1.3", "1e2", " 0 ", "1000"]) {
        assert.equal(priorityRequest(queued, queued, { ...draft, value }, false), null);
    }
});

test("priority PUT sends the job revision and uses a command key", async (t) => {
    const client = createClient("", () => {});
    const updated = { ...queued, priority: 0, revision: 6 };
    const fetch = t.mock.method(globalThis, "fetch", async () =>
        Response.json({ success: true, output: "priority_updated", data: updated }),
    );
    const reply = await client.request(
        jobPath(queued.id) + "/priority",
        job,
        priorityRequest(queued, queued, draft, false),
    );
    assert.deepEqual(reply, updated);
    const [url, options] = fetch.mock.calls[0].arguments;
    assert.equal(url, "/api/v2/jobs/task/priority");
    assert.equal(options.method, "PUT");
    assert.equal(options.headers.get("If-Match"), '"5"');
    assert.ok(options.headers.has("Idempotency-Key"));
    assert.deepEqual(JSON.parse(options.body), { priority: 0 });
});

test("attempt pages bind their cursor and sort to one encoded job ID", () => {
    const path = attemptPath("job-1", "newest");
    assert.equal(path, "jobs/job-1/attempts?limit=5&sort=newest");
    const cursor = "opaque+/value=1&limit=100";
    const url = new URL(attemptPath("a/b", "oldest", cursor), "http://localhost/");
    assert.equal(url.pathname, "/jobs/a%2Fb/attempts");
    assert.equal(url.searchParams.get("sort"), "oldest");
    assert.deepEqual(url.searchParams.getAll("limit"), ["5"]);
    assert.equal(url.searchParams.get("cursor"), cursor);
    const attempt = {
        id: "1",
        jobId: "job-1",
        workerId: "node",
        startedAt: 1,
        finishedAt: 2,
        outcome: "waiting",
        reason: "transcode_retry",
        fallback: true,
    };
    const page = { items: [attempt], total: 8, nextCursor: "next" };
    assert.deepEqual(attempts.parse(page), page);
    assert.throws(() => attempts.parse({ ...page, items: [{ ...attempt, fallback: "false" }] }));
});

test("post-encode stages discard stale encoder speed, percentage and ETA", () => {
    for (const stage of ["inspecting", "transferring", "verifying", "quality", "publishing"]) {
        const row = job.parse({
            ...queued,
            status: "running",
            stage,
            test: true,
            speed: 3,
            fps: 72,
            etaSeconds: 1,
            progress: 99.9,
        });
        assert.equal(jobProgress(row), null);
        assert.deepEqual(jobMetrics(row, "en", 60018), { speed: null, fps: null, eta: null, elapsed: "01:00" });
        assert.equal(row.test, true);
    }
});
