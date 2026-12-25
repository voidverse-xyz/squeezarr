# Failure investigation and regression fixture

[Architecture review](README.md) · [Release tests](delivery.md)

## What the records establish

The surviving records show three distinct failures. A single file can have multiple failed attempts. The jobs endpoint is capped and history can be pruned, so these records give a partial view of the incident.

- **Worker loss.** A prepared task reported progress before cleanup failed with `EHOSTDOWN` on a scratch file. The cleanup error does not identify why the worker disconnected.
- **Interrupted replacement.** A second prepared task reported an interrupted overwrite. Recovery uses that message for an uncommitted journal, including the prepared phase. The message alone cannot establish whether replacement started.
- **Source lookup.** Immediately after a scan, a batch of jobs failed with `ENOENT` on source `lstat`. Most were already queued. One retry concerned the interrupted replacement. None of the jobs had a prepared path, final path, generation or progress. This points to monitor preparation before assignment.

The source files were accessible on a later check. That confirms neither byte integrity nor visibility at the time of failure. The available logs do not establish the mount state, cache behavior or storage-server events during the burst.

## Why it spread

1. `backend/services/scanner.js:76–102,139–193` catches directory read errors and proceeds. `reconcileQueuedFiles` at lines 24–57 uses queued records even if their sources were absent from discovery. The normal dispatcher also consumes already persisted work. Changing scan behavior alone would leave previously queued work exposed.
2. `backend/services/ffmpeg/shared.js:23–33` reads identity with `lstat`. `backend/services/ffmpeg/prepare.js:116–130,206–219,286–293` records a terminal file result on source identity failure **before** persisting task fields. A missing scratch path during collision checks is an expected condition. The observed errors name the sources.
3. `backend/services/event/dispatch.js:220–239,271–276,323–375` decrements capacity only on successful handoff. After preparation throws, the catch resets ownership, fails the job and recomputes file state. The loop can immediately claim another file on the same unavailable root. No failure budget limits this loop.
4. `backend/services/runnerpool/recovery.js:98–132` retires paths and fails a running job when unlink fails with an error other than `ENOENT`. `backend/services/processing.js:639–657,685–713` explains the interruption label. Neither path proves a common trigger.
5. `backend/services/readiness.js:19–25` bases processing availability on connected workers. A live worker can coexist with a monitor that cannot read the source.

**Conclusion** — The current dispatcher can turn a single unavailable directory into a whole batch of terminal failures. The production burst is consistent with that mechanism. A transient mount outage, an empty or wrong mount visible at startup, a changed path namespace and temporary loss of directory visibility are plausible triggers. A worker-only path mismatch cannot directly explain these monitor-side source lookups. The earlier host-down error strengthens the case for storage safeguards but occurred about 26 hours earlier.

## Other defects and evidence to collect

| Issue                       | Current evidence                                                                                                                                                                                                                                                                                                                                                             | Required regression or diagnostic                                                                                                                                              |
| --------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| SMB metadata                | A previous disposable link and rename check disagreed immediately and succeeded after a delay. The local patch waits 1.5 seconds **after encoding**. This cannot protect pre-dispatch source reads. [CIFS caching options — https://man7.org/linux/man-pages/man8/mount.cifs.8.html](https://man7.org/linux/man-pages/man8/mount.cifs.8.html) describe configurable caching. | Delay visibility and inject stale timestamps beyond 1.5 seconds. Require bounded, independent evidence of stability or hold. Preserve identity checks.                         |
| Scan and probe duplication  | `f74c90c` coalesces scan execution per snapshot and skips known active probes. Creating two jobs and executing one walk remains possible.                                                                                                                                                                                                                                    | Trigger startup, timer and manual requests together and during a walk. Assert one active scan, one subsequent walk when needed and one probe per version.                      |
| Ignored files               | The rescan gate uses cached metadata. A changed source at the same path can keep stale metadata. Saving settings reapplies the timer.                                                                                                                                                                                                                                        | Change a profile with autoscan disabled. Reevaluate matches, invalidate stale observations and never revive stopped files.                                                     |
| Slow work                   | Slow x265, two requested threads, monitor decode of both files, repeated full collection reads and a busy slot through finalization all cost time. Historic job duration includes interruptions.                                                                                                                                                                             | Record queue wait, probe, encode FPS/speed, transfer, decode, disk wait and commit separately. Benchmark on identical synthetic inputs before changing quality or concurrency. |
| Temporary output visibility | The observed scratch error was `EHOSTDOWN` on cleanup. A missing temporary output is a separate test case.                                                                                                                                                                                                                                                                   | Check writer closure, monitor visibility, digest and exact operation. Keep cleanup pending while storage is offline. Never infer successful deletion from a blind lookup.      |
| Size presentation           | The working tree already scales from bytes to PB.                                                                                                                                                                                                                                                                                                                            | Port `frontend/tests/utils.test.js`, add negative savings, rounding boundaries and values above JavaScript's exact integer range.                                              |

On the next incident, record UTC, monotonic durations, build, boot ID, last good and first bad mount checks, storage scope, scan completeness, operation, path role, errno, attempt and lease IDs, policy revision, worker and cancellation reason. Correlate locally with mount and server events. Store structured causes separately from cleanup errors. Never dump full FFmpeg commands, media paths, environment or tokens into diagnostics.

## Executable baseline

The existing suite passed 223 backend and 31 frontend tests with zero skips in an isolated Node 22 development container. The following independent Node test also passed in baseline mode. It uses disposable marker files, real MongoDB, the current database facade, actual dispatch and preparation, and an injected worker-loss cleanup error. The markers never reach FFmpeg. The directory rename models missing paths. The test exercises local directory visibility only. SMB behavior requires a separate lab.

Use a Linux development image built from the audited tree with the non-root user, FFmpeg, MongoDB and workspace dependencies. The image build needs its normal dependency sources. The test uses no Compose services, network, external volumes or production data. From the repository root, use the image ID returned by a fresh build. Explicit scratch mounts keep runtime state inside the disposable container.

````sh
image=$(docker build -q -f Containerfile.local .) || exit 1
sed -n '/^```js$/,/^```$/p' docs/v2/incident.md | sed '1d;$d' |
    docker run --rm -i --pull=never --network none --cap-drop=ALL --user 1000:1000 \
        --env ISOLATED_AUDIT=1 --env ASSERT_CONTAINMENT --tmpfs /config --tmpfs /data --workdir /server "$image" \
        sh -ec 'cat > /tmp/audit.test.mjs && test -s /tmp/audit.test.mjs && node --input-type=module < /tmp/audit.test.mjs'
````

The optional `ASSERT_CONTAINMENT=1` environment variable turns on the proposed zero-terminal-failures check. The current implementation fails that check for both the 129-job burst and the separate cleanup incident. This mode is a red test for the current dispatcher. Port the scenarios to the new scheduler during phase 2, with additional assertions for bounded attempts, cleanup, safe recovery and independent healthy roots. Keep this fixture outside the normal application test glob.

```js
import test from "node:test";
import assert from "node:assert/strict";
import { mkdtemp, mkdir, rename, writeFile, readFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import * as db from "./backend/database/index.js";
import * as settings from "./backend/services/settings.js";
import * as job from "./backend/services/job.js";
import { dispatchTranscodes, resetTranscode } from "./backend/services/event/dispatch.js";
import { prepareTranscode } from "./backend/services/ffmpeg/prepare.js";
import { createLostWorkRecovery } from "./backend/services/runnerpool/recovery.js";
import { COLLECTION, JOB_TYPE } from "shared/domain.js";

test("one idle slot, a missing root and a lost worker", async () => {
    assert.equal(process.env.ISOLATED_AUDIT, "1");
    assert.equal(process.getuid(), 1000);
    const lab = await mkdtemp(join(tmpdir(), "squeezarr-"));
    const root = join(lab, "library");
    const offline = join(lab, "unavailable");
    await mkdir(root);
    process.env.CONFIG_DIR = join(lab, "config");
    const mongo = await import("./backend/services/mongo.js");
    await mongo.start();
    try {
        await db.connect();
        for (const collection of Object.values(COLLECTION)) assert.equal((await db.getAll(collection)).length, 0);
        await settings.initialize();
        const current = await settings.get();
        const profile = {
            ...current.transcodeSettings[0],
            id: "synthetic",
            isDefault: false,
            requireSdrH264: true,
            outputMode: "overwrite",
        };
        const cleanup = { ...profile, id: "cleanup", requireSdrH264: false };
        await settings.save({ ...current, transcodeSettings: [profile, cleanup] });
        await settings.setProcessing(false);
        const count = 129;
        for (let i = 0; i < count; i++) {
            const fileId = String(i);
            const path = join(root, fileId + ".mkv");
            await writeFile(path, fileId, { flag: "wx" });
            await db.add(COLLECTION.files, fileId, { path, status: "queued" });
            await job.createPending(JOB_TYPE.TRANSCODE_FILE, { fileId, settingId: profile.id });
        }
        await rename(root, offline);
        let assignments = 0;
        const result = await dispatchTranscodes(await job.listPending(), {
            idleRunnerCount: () => 1,
            job,
            prepare: prepareTranscode,
            assign: () => ++assignments,
            reset: resetTranscode,
            isPaused: async () => (await settings.get()).processingPaused,
        });
        await rename(offline, root);
        const jobs = await db.getAll(COLLECTION.jobs);
        const files = await db.getAll(COLLECTION.files);
        const safety = process.env.ASSERT_CONTAINMENT === "1";
        if (!safety) assert.equal(result, "drained");
        assert.equal(assignments, 0);
        assert.equal(jobs.length, count);
        assert.equal(files.length, count);
        for (const item of safety ? [] : jobs) {
            assert.equal(item.status, "failed");
            assert.match(item.error, /ENOENT.*lstat/);
            assert.ok(!item.preparedOutputPath && !item.taskGenerationId && !item.progress);
        }
        for (const file of files) {
            if (!safety) assert.equal(file.status, "failed");
            assert.equal(await readFile(file.path, "utf8"), file.fileId);
        }

        const fileId = "worker-loss";
        const path = join(root, fileId + ".mkv");
        await writeFile(path, fileId, { flag: "wx" });
        await db.add(COLLECTION.files, fileId, { path, status: "queued" });
        const jobId = await job.createPending(JOB_TYPE.TRANSCODE_FILE, { fileId, settingId: cleanup.id });
        const prepared = await prepareTranscode(await job.claim(jobId));
        await writeFile(prepared.outputPath, "partial", { flag: "wx" });
        const recover = createLostWorkRecovery({
            unlinkFile: async () => {
                throw Object.assign(new Error("EHOSTDOWN on unlink"), { code: "EHOSTDOWN" });
            },
        });
        assert.ok(await recover(jobId, fileId));
        const lost = await db.get(COLLECTION.files, fileId);
        if (safety) {
            assert.deepEqual(
                {
                    failedJobs: jobs.filter((j) => j.status === "failed").length,
                    failedFiles: files.filter((f) => f.status === "failed").length,
                    cleanupFailedFile: lost.status === "failed",
                    cleanupFailedJob: (await job.get(jobId)).status === "failed",
                },
                { failedJobs: 0, failedFiles: 0, cleanupFailedFile: false, cleanupFailedJob: false },
            );
        } else {
            assert.equal(lost.status, "failed");
            assert.match(lost.errorMessage, /^Output cleanup after runner loss failed: EHOSTDOWN/);
            assert.equal((await job.get(jobId)).status, "failed");
            assert.ok(lost.retiredOutputPaths.includes(prepared.outputPath));
        }
        assert.equal(await readFile(path, "utf8"), fileId);
        assert.equal(await readFile(prepared.outputPath, "utf8"), "partial");
    } finally {
        await db.close();
        await mongo.stop();
    }
});
```
