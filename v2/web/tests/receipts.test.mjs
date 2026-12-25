import test from "node:test";
import assert from "node:assert/strict";
import { createClient } from "../src/api/client.ts";
import { deletion } from "../src/api/contracts.ts";
import { pendingCommand, forgetCommand, rememberCommand } from "../src/api/receipts.ts";

function tab(t) {
    const values = new Map();
    globalThis.window = {
        sessionStorage: {
            setItem: (key, value) => values.set(key, value),
            getItem: (key) => values.get(key) ?? null,
            removeItem: (key) => values.delete(key),
        },
    };
    t.after(() => delete globalThis.window);
    return values;
}

const reply = (status, output, data = null) => Response.json({ success: status < 400, output, data }, { status });
function settled(status, output, data = null) {
    const response = reply(status, output, data);
    response.headers.set("Squeezarr-Receipt", "settled");
    return response;
}
const interrupted = async () => {
    throw new Error("interrupted");
};

test("retain only the command key across a lost reply and recover over a read without replay", async (t) => {
    const session = tab(t);
    const client = createClient("fixture", () => {});
    const fetch = t.mock.method(globalThis, "fetch", interrupted);
    await assert.rejects(
        client.write("files/file/delete", { body: { resultId: "", confirmation: "fixture" }, revision: 7 }),
        { ambiguous: true },
    );
    const key = fetch.mock.calls[0].arguments[1].headers.get("Idempotency-Key");
    assert.deepEqual([...session.values()], [key]);
    assert.equal(pendingCommand(), key);

    const reloaded = createClient("renewed", () => {});
    fetch.mock.mockImplementation(async () => reply(503, "request_timeout"));
    await assert.rejects(reloaded.receipt(key), { message: "receipt_unavailable", ambiguous: true, receiptKey: key });
    assert.equal(pendingCommand(), key);

    fetch.mock.mockImplementation(async () => reply(409, "command_pending"));
    await assert.rejects(reloaded.receipt(key), { message: "command_pending", ambiguous: true, receiptKey: key });
    assert.equal(pendingCommand(), key);

    fetch.mock.mockImplementation(interrupted);
    await assert.rejects(reloaded.receipt(key), { message: "receipt_unavailable", ambiguous: true, receiptKey: key });
    assert.equal(pendingCommand(), key);

    fetch.mock.mockImplementation(async () => settled(200, "removed"));
    assert.equal(await reloaded.receipt(key), null);
    assert.equal(pendingCommand(), undefined);
    assert.equal(fetch.mock.callCount(), 5);
    for (const {
        arguments: [url, options],
    } of fetch.mock.calls.slice(1)) {
        assert.equal(url, "/api/v2/commands/receipt");
        assert.equal(options.method, "GET");
        assert.equal(options.headers.get("Idempotency-Key"), key);
        assert.equal(options.headers.get("Authorization"), "Bearer renewed");
        assert.equal(options.headers.has("If-Match"), false);
        assert.equal(options.body, undefined);
    }
});

test("failed receipt reads and incomplete responses keep the pending key", async (t) => {
    tab(t);
    const client = createClient("", () => {});
    const fetch = t.mock.method(globalThis, "fetch", interrupted);
    await assert.rejects(client.write("publications/result/rollback"));
    const key = pendingCommand();
    for (const response of [
        reply(401, "unauthorized"),
        reply(429, "too_many_attempts"),
        reply(500, "internal_error"),
        reply(200, "rollback_complete"),
        Response.json({ success: true, output: "ok" }, { headers: { "Squeezarr-Receipt": "settled" } }),
        new Response("unavailable", { status: 503 }),
    ]) {
        fetch.mock.mockImplementation(async () => response);
        await assert.rejects(client.receipt(key), { message: "receipt_unavailable", ambiguous: true, receiptKey: key });
        assert.equal(pendingCommand(), key);
    }
    fetch.mock.mockImplementation(async () => reply(404, "not_found"));
    await assert.rejects(client.receipt(key), { message: "receipt_missing", ambiguous: false });
    assert.equal(pendingCommand(), undefined);
});

test("settled failures, missing receipts and cross-tab storage gaps are handled separately", async (t) => {
    tab(t);
    const client = createClient("", () => {});
    const fetch = t.mock.method(globalThis, "fetch", interrupted);
    for (const [status, output, expected] of [
        [409, "operation_unsettled", "operation_unsettled"],
        [409, "status_conflict", "status_conflict"],
        [404, "not_found", "not_found"],
        [422, "invalid_profile", "invalid_profile"],
        [500, "internal_error", "internal_error"],
        [503, "request_timeout", "request_timeout"],
    ]) {
        fetch.mock.mockImplementation(interrupted);
        await assert.rejects(client.write("settings", { method: "PUT" }), { ambiguous: true });
        const key = pendingCommand();
        fetch.mock.mockImplementation(async () => settled(status, output));
        await assert.rejects(client.receipt(key), { message: expected, ambiguous: false });
        assert.equal(pendingCommand(), undefined);
    }
    const other = "a".repeat(32);
    rememberCommand(other);
    forgetCommand("b".repeat(32));
    assert.equal(pendingCommand(), other);
    rememberCommand("invalid");
    assert.equal(pendingCommand(), undefined);
});

test("a receipt preserves partial batch outcomes and completed jobs", async (t) => {
    tab(t);
    const client = createClient("", () => {});
    const fetch = t.mock.method(globalThis, "fetch", async () => reply(503, "request_timeout"));
    await assert.rejects(client.write("files/batch"), { ambiguous: true });
    const data = { items: [{ id: "file", success: false, output: "status_conflict" }] };
    fetch.mock.mockImplementation(async () => settled(200, "batch_updated", data));
    assert.deepEqual(await client.receipt(pendingCommand()), data);
    assert.equal(pendingCommand(), undefined);

    fetch.mock.mockImplementation(interrupted);
    await assert.rejects(client.write("scans"), { ambiguous: true });
    fetch.mock.mockImplementation(async () => settled(202, "scan_requested", { jobIds: ["scan"] }));
    assert.deepEqual(await client.receipt(pendingCommand()), { jobIds: ["scan"] });
    assert.equal(pendingCommand(), undefined);
});

test("no pending key survives definite outcomes or authentication and preview requests", async (t) => {
    tab(t);
    const client = createClient("", () => {});
    const fetch = t.mock.method(globalThis, "fetch", async () => reply(409, "review_only"));
    await assert.rejects(client.write("scans"), { message: "review_only", ambiguous: false });
    assert.equal(pendingCommand(), undefined);
    fetch.mock.mockImplementation(async () => reply(200, "file_updated"));
    await client.write("files/file/stop");
    assert.equal(pendingCommand(), undefined);
    fetch.mock.mockImplementation(interrupted);
    for (const path of ["auth/login", "auth/logout", "profiles/preview", "files/file/deletion"]) {
        await assert.rejects(client.write(path));
        assert.equal(pendingCommand(), undefined);
    }
});

test("cancelling a deletion preview aborts inspection and leaves no command or confirmation behind", async (t) => {
    const session = tab(t);
    const client = createClient("", () => {});
    const controller = new AbortController();
    const fetch = t.mock.method(
        globalThis,
        "fetch",
        (_, options) =>
            new Promise((resolve, reject) => {
                options.signal.addEventListener("abort", () => reject(options.signal.reason));
            }),
    );
    const preview = client.request("files/file/deletion", deletion, {
        method: "POST",
        body: { resultId: "" },
        revision: 9,
        signal: controller.signal,
    });
    controller.abort();
    await assert.rejects(preview, { name: "AbortError" });
    assert.equal(fetch.mock.callCount(), 1);
    const { headers, signal } = fetch.mock.calls[0].arguments[1];
    assert.ok(signal.aborted);
    assert.equal(headers.get("If-Match"), '"9"');
    assert.ok(headers.has("Idempotency-Key"));
    assert.equal(session.size, 0);
});
