import test from "node:test";
import assert from "node:assert/strict";
import { canRestore, changeBytes, fileActions, sameVersion } from "../src/lib/publication.ts";
import { fileDetails, results } from "../src/api/contracts.ts";

const system = { paused: true, publication: "controlled", reviewOnly: false };
const result = {
    id: "publication",
    profileId: "movies",
    status: "replaced",
    reason: "",
    path: "film.mkv",
    originalBytes: "9007199254740993",
    outputBytes: "9007199254740992",
    recordedAt: 1,
    reversedAt: 0,
    expiresAt: 2,
    canRollback: true,
};
const file = {
    id: "file",
    rootId: "movies",
    status: "replaced",
    path: "film.mkv",
    reason: "",
    bytes: result.outputBytes,
    codec: "hevc",
    durationMs: 1000,
    width: 1920,
    height: 1080,
    addedAt: 1,
    color: "sdr",
    revision: 3,
    retentionUntil: result.expiresAt,
    actions: [],
};
const details = { file, jobs: [], results: [result], unsettled: false };

test("retention blocks requeue even after expiry until cleanup is confirmed", () => {
    const ready = { ...file, actions: ["requeue"], retentionUntil: 0 };
    assert.deepEqual(fileActions(ready), ["requeue"]);
    for (const retentionUntil of [1, Date.now() + 60_000]) {
        const retained = { ...ready, retentionUntil };
        assert.deepEqual(fileActions(retained), []);
        assert.deepEqual(fileActions({ ...retained, actions: ["stop"] }), ["stop"]);
    }
    for (const retentionUntil of [undefined, -1, "1", 1.5]) {
        assert.throws(() => fileDetails.parse({ ...details, file: { ...file, retentionUntil } }));
    }
});

test("rollback requires controlled publication, a paused monitor and a current eligible backup", () => {
    assert.equal(canRestore(system, details, result.id), true);
    assert.equal(canRestore({ ...system, reviewOnly: true }, details, result.id), false);
    assert.equal(canRestore(system, details, "unknown"), false);
    assert.equal(canRestore(system, { ...details, unsettled: true }, result.id), false);
    for (const policy of [{ paused: false }, { publication: "adjacent" }, { publication: "disabled" }]) {
        assert.equal(canRestore({ ...system, ...policy }, details, result.id), false);
    }
    for (const invalid of [
        { canRollback: false },
        { reversedAt: 2 },
        { status: "transcoded" },
        { status: "rejected" },
    ]) {
        assert.equal(canRestore(system, { ...details, results: [{ ...result, ...invalid }] }, result.id), false);
    }
});

test("details cannot authorize another version or a different file", () => {
    assert.equal(sameVersion(file, details), true);
    assert.equal(sameVersion({ ...file, revision: 4 }, details), false);
    assert.equal(sameVersion({ ...file, id: "other" }, details), false);
});

test("file histories are bounded and exact savings include negative changes", () => {
    assert.deepEqual(fileDetails.parse(details), details);
    assert.equal(fileDetails.parse({ ...details, nextCursor: "page-two" }).nextCursor, "page-two");
    assert.throws(() => fileDetails.parse({ ...details, nextCursor: "" }));
    assert.throws(() => fileDetails.parse({ ...details, results: Array(51).fill(result) }));
    assert.equal(changeBytes(result), "1");
    assert.equal(changeBytes({ ...result, originalBytes: "1", outputBytes: "120" }), "-119");
});

test("source details retain profile decisions and a bounded attempt history", () => {
    const projection = {
        ...details,
        facts: {
            container: "matroska",
            bitrate: 100000,
            bitDepth: 8,
            streams: [
                { type: "video", codec: "h264", language: "", bitDepth: 8, transfer: "bt709", color: "sdr" },
                { type: "audio", codec: "aac", language: "eng", bitDepth: 0, transfer: "", color: "" },
            ],
        },
        decisions: [
            { profileId: "movies", matched: true, reasons: [] },
            { profileId: "series", matched: false, reasons: ["path"] },
        ],
        attempts: [
            {
                id: "a",
                jobId: "j",
                workerId: "w",
                startedAt: 1,
                finishedAt: 2,
                outcome: "failed",
                reason: "no_space",
                fallback: false,
            },
        ],
    };
    assert.deepEqual(fileDetails.parse(projection), projection);
    assert.throws(() => fileDetails.parse({ ...projection, attempts: Array(51).fill(projection.attempts[0]) }));
    assert.doesNotThrow(() => fileDetails.parse({ ...details, facts: null, decisions: null, attempts: null }));
});

test("conversion history retains source and result identity with cursor metadata", () => {
    const page = {
        items: [{ ...result, fileId: file.id, sourcePath: file.path, rootId: file.rootId }],
        total: 2,
        nextCursor: "page-2",
    };
    assert.deepEqual(results.parse(page), page);
});
