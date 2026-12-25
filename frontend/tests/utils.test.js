import { test } from "node:test";
import assert from "node:assert/strict";
import { formatBytes } from "../src/lib/utils.js";

test("storage sizes scale through petabytes and preserve dashboard precision", () => {
    assert.equal(formatBytes(null), "—");
    assert.equal(formatBytes(0), "0 B");
    assert.equal(formatBytes(1023), "1023 B");
    assert.equal(formatBytes(1024), "1 KB");
    assert.equal(formatBytes(1024 ** 2), "1.0 MB");
    assert.equal(formatBytes(1024 ** 3), "1.00 GB");
    assert.equal(formatBytes(1024 ** 4), "1.00 TB");
    assert.equal(formatBytes(6.9 * 1024 ** 4), "6.90 TB");
    assert.equal(formatBytes(1024 ** 5), "1.00 PB");
    assert.equal(formatBytes(1024 ** 6), "1024.00 PB");
});
