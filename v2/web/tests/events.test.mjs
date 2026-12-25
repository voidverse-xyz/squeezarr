import { test } from "node:test";
import assert from "node:assert/strict";
import { readChanges, watchChanges } from "../src/api/events.ts";

function stream(...chunks) {
    return new ReadableStream({
        start(controller) {
            for (const item of chunks) controller.enqueue(new TextEncoder().encode(item));
            controller.close();
        },
    });
}

test("refreshes on initial state, gaps and reconnection, never on heartbeats or duplicates", async () => {
    let changes = 0;
    const refresh = () => changes++;
    const body = stream(
        "event: refr",
        "esh\ndata: 9007199254740992\n\n: keepalive\n",
        "\nevent: refresh\ndata: 9007199254740992\n\nevent: refresh\r\ndata: 9007199254740993\r\n\r\n",
        "event: refresh\ndata: 1\n\nevent: refresh\ndata: 9007199254740999\n\n",
    );
    await readChanges(body, refresh);
    assert.equal(changes, 3);
    await readChanges(stream("event: refresh\ndata: 1\n\n"), refresh);
    assert.equal(changes, 4);
});

test("bounded decoder rejects unrelated payloads", async () => {
    await assert.rejects(readChanges(stream("x".repeat(257)), assert.fail), /invalid_response/);
    await assert.rejects(readChanges(stream("data: {}\n\n"), assert.fail), /invalid_response/);
});

test("event authorization never enters the URL and expires with the session", async (t) => {
    const expired = t.mock.fn();
    t.mock.method(globalThis, "fetch", async (path, options) => {
        assert.equal(path, "/api/v2/events");
        assert.equal(options.headers.get("Authorization"), "Bearer example");
        assert.equal(options.redirect, "error");
        return new Response(null, { status: 401 });
    });
    await watchChanges("example", new AbortController().signal, assert.fail, expired);
    assert.equal(expired.mock.callCount(), 1);
});
