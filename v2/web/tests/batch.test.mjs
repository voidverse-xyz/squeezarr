import test from "node:test";
import assert from "node:assert/strict";
import { batchResults, batchRequest, selectionChanged } from "../src/lib/batch.ts";

const files = [
    { id: "a", path: "feature.mkv", rootId: "movies", revision: 8 },
    { id: "b", path: "episode.mkv", rootId: "series", revision: 3 },
];

test("batch mutations carry only a fixed set of selected keys and revisions", () => {
    assert.deepEqual(batchRequest("stop", files), {
        action: "stop",
        items: [
            { id: "a", revision: 8 },
            { id: "b", revision: 3 },
        ],
    });
});

test("a page refresh may reorder rows but must never retarget a selection", () => {
    assert.equal(selectionChanged(files, files.toReversed()), false);
    assert.equal(selectionChanged(files, [files[1]]), true);
    assert.equal(selectionChanged(files, [files[0], { ...files[1], revision: 4 }]), true);
    const ready = { ...files[0], actions: ["requeue"], retentionUntil: 0 };
    assert.equal(selectionChanged([ready], [{ ...ready, actions: [] }]), true);
    assert.equal(selectionChanged([ready], [{ ...ready, retentionUntil: 1 }]), true);
});

test("batch results preserve per-file failures even when response order changes", () => {
    const result = batchResults(files, {
        items: [
            { id: "b", success: false, output: "status_conflict" },
            { id: "a", success: true, output: "file_updated" },
        ],
    });
    assert.equal(result[0].success, true);
    assert.equal(result[1].success, false);
    assert.equal(result[1].path, "episode.mkv");
    assert.equal(result[1].output, "status_conflict");
});

test("duplicate, missing and foreign batch receipts are ambiguous", () => {
    for (const ids of [["a", "a"], ["a"], ["a", "b", "c"], ["a", "c"]]) {
        const items = ids.map((id) => ({ id, success: true, output: "file_updated" }));
        assert.throws(() => batchResults(files, { items }), { message: "invalid_response", ambiguous: true });
    }
});
