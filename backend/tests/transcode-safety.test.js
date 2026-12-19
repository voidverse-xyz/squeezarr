import { test } from "node:test";
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { mkdtemp, writeFile, readFile, copyFile, rm, stat, access, rename, truncate, readdir } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import * as db from "../database/index.js";
import * as settings from "../services/settings.js";
import { validateSettings } from "../services/settings/validation.js";
import { getMatchingSettings, probeMedia } from "../services/probe.js";
import { queueScanProbes } from "../services/scanner.js";
import { prepareTranscode, finalizeTranscode, validateOutput } from "../services/ffmpeg.js";
import { mediaIdentity, installReplacement, reconcileReplacement } from "../services/ffmpeg/shared.js";
import { recoverStuckFiles, recoverOverwriteJournals } from "../services/processing.js";
import { collectKnownOutputPaths } from "../utilities/scanpath.js";
import { replace, requeue, deleteOutput, stop } from "../controllers/files/mutations.js";
import {
    COLLECTION,
    SETTINGS_DOC_ID,
    FILE_STATUS,
    JOB_STATUS,
    JOB_TYPE,
    OUTPUT_MODE,
    RESULT_STATUS,
} from "shared/domain.js";

const run = promisify(execFile);

// Exercise the real facade and schema casting without connecting to a database.
function memoryDatabase(t) {
    for (const collection of [COLLECTION.files, COLLECTION.jobs, COLLECTION.settings]) {
        const Model = db.getModel(collection);
        const documents = new Map();
        const idField =
            collection === COLLECTION.files ? "fileId" : collection === COLLECTION.jobs ? "jobId" : "settingsId";
        t.mock.method(Model, "findOne", (filter) => ({
            lean: async () => structuredClone(documents.get(filter[idField]) ?? null),
        }));
        t.mock.method(Model, "replaceOne", async (filter, document) => {
            documents.set(filter[idField], structuredClone(document));
        });
        t.mock.method(Model, "find", (filter) => ({
            lean: async () =>
                structuredClone(
                    [...documents.values()].filter((document) =>
                        Object.entries(filter).every(([key, expected]) => {
                            const value = key.split(".").reduce((object, part) => object?.[part], document);
                            return expected?.$in ? expected.$in.includes(value) : value === expected;
                        }),
                    ),
                ),
        }));
    }
}

test("scans reuse pending and running probes and respect concurrent stop and requeue", async (t) => {
    memoryDatabase(t);
    for (const id of ["pending", "running", "stopped", "owned", "new"]) {
        await db.add(COLLECTION.files, id, { path: `/data/${id}.mkv` });
    }
    for (const status of [JOB_STATUS.pending, JOB_STATUS.running]) {
        await db.add(COLLECTION.jobs, status, { type: JOB_TYPE.PROBE_FILE, status, payload: { fileId: status } });
    }
    const files = await db.getAll(COLLECTION.files);
    await db.patch(COLLECTION.files, "stopped", { status: FILE_STATUS.stopped });
    await db.patch(COLLECTION.files, "owned", { activeProbeJobId: "manual" });
    assert.equal(await queueScanProbes(files, new Set(), []), 1);
    assert.equal(await queueScanProbes(files, new Set(), []), 0);
    const probes = await db.getAll(COLLECTION.jobs);
    assert.deepEqual(probes.map((job) => job.payload.fileId).sort(), ["new", "pending", "running"]);
});

test("a rescan only revisits ignored sources still present and matching an enabled profile", async (t) => {
    memoryDatabase(t);
    for (const name of ["video.mkv", "other.avi", "gone.mkv"]) {
        await db.add(COLLECTION.files, name, { path: `/data/${name}`, status: FILE_STATUS.ignored });
    }
    const files = await db.getAll(COLLECTION.files);
    const paths = new Set(["/data/video.mkv", "/data/other.avi"]);
    const profile = { enabled: false, fileExtensions: ["mkv"] };
    assert.equal(await queueScanProbes(files, paths, [profile]), 0);
    assert.equal(await queueScanProbes(files, paths, [{ ...profile, enabled: true }]), 1);
    assert.equal((await db.get(COLLECTION.files, "video.mkv")).status, FILE_STATUS.pending);
    assert.equal((await db.get(COLLECTION.files, "other.avi")).status, FILE_STATUS.ignored);
    assert.equal((await db.get(COLLECTION.files, "gone.mkv")).status, FILE_STATUS.ignored);
    assert.equal((await db.getAll(COLLECTION.jobs))[0].payload.fileId, "video.mkv");
});

test("built-in enabled overrides survive schema persistence, pause changes and revision checks", async (t) => {
    memoryDatabase(t);
    const original = await settings.get();
    const custom = { ...original.transcodeSettings[0], id: "custom", isDefault: false };
    const edited = {
        ...original,
        transcodeSettings: [
            ...original.transcodeSettings.map((s) => ({ ...s, enabled: false, name: "tampered" })),
            custom,
        ],
    };
    const validated = validateSettings(edited);
    assert.equal(validated.error, undefined);
    const saved = await settings.save(validated.value);
    assert.equal(saved.error, undefined);
    assert.equal(saved.value.transcodeSettings[0].enabled, false);
    assert.equal(saved.value.transcodeSettings[0].name, original.transcodeSettings[0].name);
    assert.notEqual(saved.value.revision, original.revision);
    const stored = await db.get(COLLECTION.settings, SETTINGS_DOC_ID);
    assert.deepEqual(
        stored.transcodeSettings.map((s) => s.id),
        ["custom"],
    );
    assert.equal(stored.builtinOverrides.find((s) => s.id === "default-hevc").enabled, false);
    assert.equal((await settings.save(original)).error, "settings_conflict");

    await settings.setProcessing(true);
    await settings.setProcessing(false);
    const reloaded = await settings.get();
    assert.equal(reloaded.processingPaused, false);
    const matches = await getMatchingSettings(reloaded.transcodeSettings, "/data/movie.mp4");
    assert.deepEqual(
        matches.map((s) => s.id),
        ["custom"],
    );

    reloaded.transcodeSettings.find((s) => s.id === "default-av1").enabled = true;
    const enabled = await settings.save(validateSettings(reloaded).value);
    assert.equal(enabled.value.transcodeSettings.find((s) => s.id === "default-av1").enabled, true);
    assert.equal(enabled.value.transcodeSettings.find((s) => s.id === "default-hevc").enabled, false);
});

test("transcode output validation and replacement preserve originals on invalid output", async (t) => {
    memoryDatabase(t);
    t.mock.method(console, "error", () => {});
    const dir = await mkdtemp(path.join(os.tmpdir(), "squeezarr-safety-"));
    t.after(() => rm(dir, { recursive: true, force: true }));
    const source = path.join(dir, "fixture.mp4");
    await run("ffmpeg", ["-v", "error", "-f", "lavfi", "-i", "color=s=32x32:d=0.2", "-c:v", "mpeg4", source]);
    const originalBytes = await readFile(source);
    const audio = path.join(dir, "audio.wav");
    await run("ffmpeg", ["-v", "error", "-f", "lavfi", "-i", "sine=duration=0.2", audio]);
    await assert.rejects(validateOutput(audio), /no valid video stream/);
    assert.equal((await validateOutput(source)).size, originalBytes.length);

    const profile = {
        id: "overwrite",
        name: "Overwrite",
        enabled: true,
        flags: "-c:v mpeg4 -an",
        outputMode: OUTPUT_MODE.overwrite,
        outputExtension: "mkv",
        filters: [],
    };
    await db.add(COLLECTION.settings, SETTINGS_DOC_ID, { transcodeSettings: [profile] });

    for (const [name, bytes] of [
        ["empty", Buffer.alloc(0)],
        ["invalid", Buffer.from("not media")],
        ["audio", await readFile(audio)],
    ]) {
        await t.test(`${name} output cannot replace an original despite a successful worker report`, async () => {
            const fileId = name;
            const inputPath = path.join(dir, `${name}.mp4`);
            await copyFile(source, inputPath);
            await db.add(COLLECTION.files, fileId, {
                path: inputPath,
                size: originalBytes.length,
                status: FILE_STATUS.queued,
            });
            await db.add(COLLECTION.jobs, name, {
                type: JOB_TYPE.TRANSCODE_FILE,
                status: JOB_STATUS.running,
                payload: { fileId, settingId: profile.id },
            });
            const task = await prepareTranscode(await db.get(COLLECTION.jobs, name));
            assert.equal(path.extname(task.outputPath), ".mp4");
            assert.equal(task.finalOutputPath, inputPath);
            await writeFile(task.outputPath, bytes);
            const outcome = await finalizeTranscode(await db.get(COLLECTION.jobs, name), {
                exitCode: 0,
                cancelled: false,
            });
            assert.equal(outcome.failed, true);
            assert.deepEqual(await readFile(inputPath), originalBytes);
            const failed = await db.get(COLLECTION.files, fileId);
            assert.equal(failed.status, FILE_STATUS.failed);
            assert.equal(failed.activeJobId, null);
            assert.equal(failed.transcodeResults[0].status, RESULT_STATUS.failed);
            assert.equal((await db.get(COLLECTION.jobs, name)).status, JOB_STATUS.failed);
            await assert.rejects(access(task.outputPath), { code: "ENOENT" });
        });
    }

    await t.test("a real encode preserves the overwrite container and completes", async () => {
        const inputPath = path.join(dir, "valid.mp4");
        await copyFile(source, inputPath);
        await db.add(COLLECTION.files, "valid", {
            path: inputPath,
            size: originalBytes.length,
            status: FILE_STATUS.queued,
        });
        await db.add(COLLECTION.jobs, "valid", {
            type: JOB_TYPE.TRANSCODE_FILE,
            status: JOB_STATUS.running,
            payload: { fileId: "valid", settingId: profile.id },
        });
        const task = await prepareTranscode(await db.get(COLLECTION.jobs, "valid"));
        await run(task.executable, task.args);
        const outcome = await finalizeTranscode(await db.get(COLLECTION.jobs, "valid"), {
            exitCode: 0,
            cancelled: false,
        });
        assert.equal(outcome.completed, true);
        const media = JSON.parse((await probeMedia(inputPath)).stdout);
        assert.ok(media.format.format_name.split(",").includes("mp4"));
        const file = await db.get(COLLECTION.files, "valid");
        assert.equal(file.status, FILE_STATUS.replaced);
        assert.equal(file.path, inputPath);
        assert.equal(file.size, (await stat(inputPath)).size);
        assert.equal(file.activeJobId, null);
    });

    await t.test("adjacent encoding still supports a different output container", async () => {
        const adjacentProfile = { ...profile, outputMode: OUTPUT_MODE.adjacent };
        await db.add(COLLECTION.settings, SETTINGS_DOC_ID, { transcodeSettings: [adjacentProfile] });
        const inputPath = path.join(dir, "adjacent.mp4");
        await copyFile(source, inputPath);
        await db.add(COLLECTION.files, "adjacent", {
            path: inputPath,
            size: originalBytes.length,
            status: FILE_STATUS.queued,
        });
        await db.add(COLLECTION.jobs, "adjacent", {
            type: JOB_TYPE.TRANSCODE_FILE,
            status: JOB_STATUS.running,
            payload: { fileId: "adjacent", settingId: profile.id },
        });
        const job = await db.get(COLLECTION.jobs, "adjacent");
        const task = await prepareTranscode(job);
        assert.equal(path.extname(task.outputPath), ".mkv");
        assert.equal(task.finalOutputPath, path.join(dir, "adjacent.mkv"));
        await run(task.executable, task.args);
        const preparedJob = await db.get(COLLECTION.jobs, "adjacent");
        assert.equal((await finalizeTranscode(preparedJob, { exitCode: 0 })).completed, true);
        assert.deepEqual(await readFile(inputPath), originalBytes);
        await validateOutput(task.finalOutputPath);
        assert.equal((await db.get(COLLECTION.files, "adjacent")).status, FILE_STATUS.transcoded);
    });

    await t.test("an older prepared overwrite with a mismatched extension fails safely", async () => {
        await db.add(COLLECTION.settings, SETTINGS_DOC_ID, { transcodeSettings: [profile] });
        const inputPath = path.join(dir, "legacy.mp4");
        await copyFile(source, inputPath);
        await db.add(COLLECTION.files, "legacy", {
            path: inputPath,
            size: originalBytes.length,
            status: FILE_STATUS.queued,
        });
        await db.add(COLLECTION.jobs, "legacy", {
            type: JOB_TYPE.TRANSCODE_FILE,
            status: JOB_STATUS.running,
            payload: { fileId: "legacy", settingId: profile.id },
        });
        const job = await db.get(COLLECTION.jobs, "legacy");
        const task = await prepareTranscode(job);
        const legacyOutput = `${task.outputPath}.mkv`;
        await copyFile(source, legacyOutput);
        await db.patch(COLLECTION.jobs, "legacy", { preparedOutputPath: legacyOutput });
        await db.update(COLLECTION.files, "legacy", (file) => ({
            ...file,
            currentOutputPath: legacyOutput,
            overwriteJournal: { ...file.overwriteJournal, tempPath: legacyOutput },
        }));
        const preparedJob = await db.get(COLLECTION.jobs, "legacy");
        const outcome = await finalizeTranscode(preparedJob, { exitCode: 0 });
        assert.equal(outcome.failed, true);
        assert.match(outcome.error, /extension differs/);
        assert.deepEqual(await readFile(inputPath), originalBytes);
        assert.equal((await db.get(COLLECTION.files, "legacy")).status, FILE_STATUS.failed);
        await assert.rejects(access(legacyOutput), { code: "ENOENT" });
    });

    await t.test(
        "manual replacement rejects mismatched extensions, invalid media and legacy results without source identity",
        async () => {
            const inputPath = path.join(dir, "manual.mp4");
            const outputPath = path.join(dir, "manual-output.mp4");
            await copyFile(source, inputPath);
            await writeFile(outputPath, "");
            await db.add(COLLECTION.files, "manual", {
                path: inputPath,
                status: FILE_STATUS.transcoded,
                transcodeResults: [{ settingId: "manual", status: RESULT_STATUS.done, outputPath, outputSize: 1 }],
            });
            assert.equal((await replace("manual", "manual")).output, "invalid_transcode_output");
            assert.deepEqual(await readFile(inputPath), originalBytes);
            await db.update(COLLECTION.files, "manual", (file) => ({
                ...file,
                transcodeResults: [{ ...file.transcodeResults[0], outputPath: audio }],
            }));
            assert.equal((await replace("manual", "manual")).output, "output_extension_mismatch");
            assert.deepEqual(await readFile(inputPath), originalBytes);
            await db.update(COLLECTION.files, "manual", (file) => ({
                ...file,
                transcodeResults: [{ ...file.transcodeResults[0], outputPath }],
            }));
            await copyFile(source, outputPath);
            assert.equal((await replace("manual", "manual")).output, "unverified_transcode");
            assert.deepEqual(await readFile(inputPath), originalBytes);
            assert.deepEqual(await readFile(outputPath), originalBytes);
        },
    );
});

async function preparedFixture(t, { mode = OUTPUT_MODE.adjacent, audio = false } = {}) {
    memoryDatabase(t);
    const dir = await mkdtemp(path.join(os.tmpdir(), "squeezarr-protection-"));
    t.after(() => rm(dir, { recursive: true, force: true }));
    const inputPath = path.join(dir, "source.mkv");
    await run("ffmpeg", [
        "-v",
        "error",
        "-f",
        "lavfi",
        "-i",
        "testsrc2=s=64x64:d=3:r=25",
        ...(audio ? ["-f", "lavfi", "-i", "sine=duration=3"] : []),
        "-c:v",
        "ffv1",
        inputPath,
    ]);
    const original = await readFile(inputPath);
    const profile = { id: "profile", name: "Profile", flags: "-c:v mpeg4 -an", outputMode: mode, suffix: ".encoded" };
    await db.add(COLLECTION.settings, SETTINGS_DOC_ID, { transcodeSettings: [profile] });
    const fileId = "movie";
    const read = () => db.get(COLLECTION.files, fileId);
    await db.add(COLLECTION.files, fileId, { path: inputPath, size: original.length, status: FILE_STATUS.queued });
    const prepare = async (jobId) => {
        await db.add(COLLECTION.jobs, jobId, {
            type: JOB_TYPE.TRANSCODE_FILE,
            status: JOB_STATUS.running,
            payload: { fileId, settingId: profile.id },
        });
        const task = await prepareTranscode(await db.get(COLLECTION.jobs, jobId));
        const job = await db.get(COLLECTION.jobs, jobId);
        await run(task.executable, task.args);
        return { ...task, finish: (exitCode = 0) => finalizeTranscode(job, { exitCode }) };
    };
    return { dir, fileId, read, original, prepare, ...(await prepare("first")) };
}

async function completedFixture(t) {
    const fixture = await preparedFixture(t);
    assert.equal((await fixture.finish()).completed, true);
    return { ...fixture, encoded: await readFile(fixture.finalOutputPath) };
}

test("overwrite preserves a new source even if its bytes and length are identical", async (t) => {
    const f = await preparedFixture(t, { mode: OUTPUT_MODE.overwrite });
    const other = path.join(f.dir, "other.mkv");
    await copyFile(f.inputPath, other);
    const inode = (await stat(other)).ino;
    await rename(other, f.inputPath);
    assert.equal((await f.finish()).failed, true);
    assert.equal((await stat(f.inputPath)).ino, inode);
    assert.deepEqual(await readFile(f.inputPath), f.original);
    const file = await f.read();
    assert.equal(file.activeJobId, null);
    assert.ok(collectKnownOutputPaths([file]).has(f.outputPath));
    await access(f.outputPath);
});

test("truncated Matroska output with unchanged declared duration never replaces the source", async (t) => {
    const f = await preparedFixture(t, { mode: OUTPUT_MODE.overwrite });
    const duration = async () => JSON.parse((await probeMedia(f.outputPath)).stdout).format.duration;
    const before = await duration();
    await truncate(f.outputPath, Math.floor((await stat(f.outputPath)).size * 0.45));
    assert.equal(await duration(), before);
    assert.equal((await f.finish()).failed, true);
    assert.deepEqual(await readFile(f.inputPath), f.original);
    assert.equal((await f.read()).activeJobId, null);
});

test("a short but playable output cannot replace a complete source", async (t) => {
    const f = await preparedFixture(t, { mode: OUTPUT_MODE.overwrite });
    await run("ffmpeg", ["-y", "-v", "error", "-i", f.inputPath, "-t", "0.5", "-c:v", "mpeg4", f.outputPath]);
    assert.equal((await f.finish()).failed, true);
    assert.deepEqual(await readFile(f.inputPath), f.original);
});

test("overwrite fails if encoding lost the audio track", async (t) => {
    const f = await preparedFixture(t, { mode: OUTPUT_MODE.overwrite, audio: true });
    const outcome = await f.finish();
    assert.equal(outcome.failed, true);
    assert.match(outcome.error, /lost media streams/);
    assert.deepEqual(await readFile(f.inputPath), f.original);
});

for (const changed of ["source", "output"]) {
    test("manual replacement verifies the " + changed + " again after review", async (t) => {
        const f = await completedFixture(t);
        if (changed === "source") await writeFile(f.inputPath, f.encoded);
        else await writeFile(f.finalOutputPath, f.original);
        assert.equal((await replace(f.fileId, f.settingId)).output, changed + "_changed");
        await access(f.inputPath);
        await access(f.finalOutputPath);
        assert.equal((await f.read()).overwriteJournal, null);
    });
}

test("verified manual replacement commits the selected output and removes the backup", async (t) => {
    const f = await completedFixture(t);
    assert.equal((await replace(f.fileId, f.settingId)).success, true);
    assert.deepEqual(await readFile(f.inputPath), f.encoded);
    assert.deepEqual(await readdir(f.dir), ["source.mkv"]);
    const file = await f.read();
    assert.equal(file.status, FILE_STATUS.replaced);
    assert.equal(file.size, f.encoded.length);
    assert.equal(file.transcodeResults[0].outputPath, null);
    assert.equal(file.overwriteJournal, null);
});

test("manual commit database failure restores both media files and permits retry", async (t) => {
    const f = await completedFixture(t);
    const model = db.getModel(COLLECTION.files);
    const save = model.replaceOne;
    let injected = false;
    t.mock.method(model, "replaceOne", async (filter, doc) => {
        if (!injected && doc.overwriteJournal?.phase === "committed") {
            injected = true;
            throw new Error("simulated write failure");
        }
        return save(filter, doc);
    });
    assert.equal((await replace(f.fileId, f.settingId)).success, false);
    assert.equal(injected, true);
    assert.deepEqual(await readFile(f.inputPath), f.original);
    assert.deepEqual(await readFile(f.finalOutputPath), f.encoded);
    assert.equal((await f.read()).overwriteJournal, null);
    assert.equal((await replace(f.fileId, f.settingId)).success, true);
});

for (const phase of ["replacing", "committed"]) {
    test("startup reconciles a manual replacement interrupted at " + phase, async (t) => {
        const f = await completedFixture(t);
        const journal = {
            manual: true,
            sourcePath: f.inputPath,
            tempPath: f.finalOutputPath,
            backupPath: path.join(f.dir, "backup.mkv"),
            sourceIdentity: await mediaIdentity(f.inputPath),
            outputIdentity: await mediaIdentity(f.finalOutputPath),
            phase,
        };
        const committed = phase === "committed";
        await installReplacement(journal);
        await db.update(COLLECTION.files, f.fileId, (file) => ({
            ...file,
            overwriteJournal: journal,
            ...(committed
                ? {
                      replaced: true,
                      status: FILE_STATUS.replaced,
                      size: f.encoded.length,
                      transcodeResults: [
                          { ...file.transcodeResults[0], status: RESULT_STATUS.replaced, outputPath: null },
                      ],
                  }
                : {}),
        }));
        await recoverOverwriteJournals();
        await recoverOverwriteJournals();
        assert.equal((await f.read()).overwriteJournal, null);
        assert.deepEqual(await readFile(f.inputPath), committed ? f.encoded : f.original);
        if (committed) await assert.rejects(access(f.finalOutputPath), { code: "ENOENT" });
        else assert.deepEqual(await readFile(f.finalOutputPath), f.encoded);
        await assert.rejects(access(journal.backupPath), { code: "ENOENT" });
    });
}

test("recovery never replaces a file that arrived after moving the original", async (t) => {
    const f = await completedFixture(t);
    const journal = {
        sourcePath: f.inputPath,
        tempPath: f.finalOutputPath,
        backupPath: path.join(f.dir, "backup.mkv"),
        sourceIdentity: await mediaIdentity(f.inputPath),
        outputIdentity: await mediaIdentity(f.finalOutputPath),
    };
    await rename(f.inputPath, journal.backupPath);
    await writeFile(f.inputPath, "external release");
    for (const action of ["roll-back", "roll-forward"]) {
        await assert.rejects(reconcileReplacement(journal, action), { code: "output_changed" });
        assert.equal(await readFile(f.inputPath, "utf8"), "external release");
        assert.deepEqual(await readFile(journal.backupPath), f.original);
        assert.deepEqual(await readFile(f.finalOutputPath), f.encoded);
    }
});

test("requeue with a missing source leaves the last good copy and its ownership untouched", async (t) => {
    const f = await completedFixture(t);
    await rename(f.inputPath, path.join(f.dir, "moved.mkv"));
    const before = await f.read();
    assert.equal((await requeue(f.fileId)).output, "source_unavailable");
    assert.deepEqual(await f.read(), before);
    assert.deepEqual(await readFile(f.finalOutputPath), f.encoded);
});

for (const exitCode of [0, 1]) {
    test("requeue retains the previous result across a retry with exit code " + exitCode, async (t) => {
        const f = await completedFixture(t);
        assert.equal((await requeue(f.fileId)).success, true);
        const pending = await f.read();
        const retained = pending.transcodeResults[0];
        assert.ok(retained.retainedId);
        assert.ok(collectKnownOutputPaths([pending]).has(f.finalOutputPath));
        await db.patch(COLLECTION.files, f.fileId, { activeProbeJobId: null, status: FILE_STATUS.queued });
        const retry = await f.prepare("retry");
        assert.notEqual(retry.finalOutputPath, f.finalOutputPath);
        await retry.finish(exitCode);
        const file = await f.read();
        assert.equal(file.status, exitCode ? FILE_STATUS.failed : FILE_STATUS.transcoded);
        assert.deepEqual(await readFile(f.finalOutputPath), f.encoded);
        assert.ok(collectKnownOutputPaths([file]).has(f.finalOutputPath));
        assert.equal((await deleteOutput(f.fileId, retained.retainedId)).success, true);
        await assert.rejects(access(f.finalOutputPath), { code: "ENOENT" });
        if (!exitCode) await access(retry.finalOutputPath);
    });
}

test("startup preserves a user's stopped file after the job owner has gone", async (t) => {
    memoryDatabase(t);
    await db.add(COLLECTION.files, "stopped", { status: FILE_STATUS.queued, path: "movie.mkv" });
    assert.equal((await stop("stopped")).success, true);
    await recoverStuckFiles();
    await recoverStuckFiles();
    assert.equal((await db.get(COLLECTION.files, "stopped")).status, FILE_STATUS.stopped);
});
