import test from "node:test";
import assert from "node:assert/strict";

test("runtime response validation avoids dynamic code generation under strict CSP", async () => {
    const original = globalThis.Function;
    let attempts = 0;
    function block() {
        attempts++;
        throw new EvalError("code generation blocked");
    }
    globalThis.Function = new Proxy(original, { construct: block, apply: block });
    try {
        const { session, files } = await import("../src/api/contracts.ts");
        session.parse({ authenticated: true, passwordless: true });
        files.parse({ items: [], total: 0 });
        assert.equal(attempts, 0);
    } finally {
        globalThis.Function = original;
    }
});
