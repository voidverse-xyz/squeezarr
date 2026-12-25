import test from "node:test";
import assert from "node:assert/strict";
import { deletion, replacement } from "../src/api/contracts.ts";
import {
    canDelete,
    canReplace,
    canRestore,
    deletionRequest,
    matchesDeletion,
    resultStatus,
} from "../src/lib/publication.ts";

const system = {
    paused: true,
    publication: "controlled",
    reviewOnly: false,
    workers: [{ id: "local", paused: false, status: "idle" }],
};
const output = { id: "adjacent", status: "transcoded", canReplace: true, canDelete: true };
const details = { file: { id: "film", revision: 7 }, results: [output], canDelete: true, unsettled: false };
const source = { role: "source", path: "/data/film.mkv", bytes: "9007199254740993", resultId: "" };
const item = { role: "output", path: "/data/film.hevc.mkv", bytes: "3000", resultId: "adjacent" };
const preview = {
    fileId: "film",
    resultId: "",
    confirmation: "fixture",
    revision: 7,
    expiresAt: 5000,
    items: [source, item],
};
const outputPreview = { ...preview, resultId: "adjacent", items: [item] };

test("destructive actions must be advertised on a paused, controlled monitor with settled media", () => {
    assert.equal(canReplace(system, details, output.id), true);
    assert.equal(canDelete(system, details, output.id), true);
    assert.equal(canDelete(system, details, ""), true);
    assert.equal(canDelete(system, { ...details, canDelete: false }, ""), false);
    assert.equal(canDelete(system, { ...details, results: [] }, output.id), false);
    assert.equal(canReplace(system, { ...details, results: [{ ...output, canReplace: false }] }, output.id), false);
    for (const config of [
        { paused: false },
        { reviewOnly: true },
        { reviewOnly: undefined },
        { publication: "disabled" },
        { publication: "adjacent" },
        { publication: undefined },
    ]) {
        const monitor = { ...system, ...config };
        assert.equal(canDelete(monitor, details, output.id), false);
        assert.equal(canDelete(monitor, details, ""), false);
        assert.equal(canReplace(monitor, details, output.id), false);
    }
    assert.equal(canReplace(system, { ...details, unsettled: true }, output.id), false);
    assert.equal(canDelete(system, { ...details, unsettled: true }, ""), false);
});

test("manual replacements need the local inspector even when a remote worker is available", () => {
    const remote = { id: "remote", status: "idle", paused: false };
    const local = system.workers[0];
    for (const workers of [
        [remote],
        [remote, { ...local, paused: true }],
        [{ ...local, status: "unavailable" }],
        [{ ...local, status: "checking" }],
    ]) {
        assert.equal(canReplace({ ...system, workers }, details, output.id), false);
    }
    assert.equal(canReplace({ ...system, workers: [{ ...local, status: "busy" }] }, details, output.id), true);
});

test("removed, reversed or rejected results cannot become replacement sources", () => {
    for (const patch of [{ removedAt: 1 }, { reversedAt: 1 }, { status: "rejected" }]) {
        assert.equal(canReplace(system, { ...details, results: [{ ...output, ...patch }] }, output.id), false);
    }
    const gone = { ...output, removedAt: 1, status: "replaced", canRollback: true };
    assert.equal(canRestore(system, { ...details, results: [gone] }, gone.id), false);
    assert.equal(canDelete(system, { ...details, results: [gone] }, gone.id), false);
    assert.equal(resultStatus(gone), "removed");
    assert.equal(resultStatus({ ...output, reversedAt: 2 }), "restored");
    assert.equal(resultStatus(output), "transcoded");
    assert.throws(() => replacement.parse({ jobId: "" }));
});

test("confirmation is bound to the exact scope, current file revision and expiry", () => {
    assert.deepEqual(deletion.parse(preview), preview);
    assert.deepEqual(deletionRequest(system, details, outputPreview, output.id, 4999), {
        body: { resultId: output.id, confirmation: preview.confirmation },
        revision: 7,
    });
    assert.equal(deletionRequest(system, details, preview, "", 5000), null);
    assert.equal(deletionRequest({ ...system, paused: false }, details, preview, "", 4999), null);
    assert.equal(deletionRequest(system, { ...details, unsettled: true }, preview, "", 4999), null);
    for (const invalid of [
        { fileId: "other" },
        { revision: 6 },
        { resultId: "adjacent" },
        { items: [source, source] },
        { items: [source, item, item] },
        { items: [item] },
        { items: [source, { ...item, path: source.path }] },
    ]) {
        assert.equal(deletionRequest(system, details, { ...preview, ...invalid }, "", 4999), null);
    }
});

test("an output-only selection can never authorize a whole-source removal", () => {
    assert.equal(matchesDeletion(outputPreview, details.file, output.id), true);
    assert.equal(matchesDeletion(outputPreview, details.file, ""), false);
    assert.equal(matchesDeletion(preview, details.file, output.id), false);
    for (const items of [[source, item], [source], [{ ...item, resultId: "other" }], []]) {
        assert.equal(matchesDeletion({ ...outputPreview, items }, details.file, output.id), false);
    }
    assert.throws(() => deletion.parse({ ...preview, items: [] }));
    assert.throws(() => deletion.parse({ ...preview, confirmation: "" }));
});
