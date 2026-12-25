// SSE carries a single process-local sequence. It never edits browser state
// directly. Re-read the visible pages even on the first event after reconnect.
export async function readChanges(body: ReadableStream<Uint8Array>, refresh: () => void) {
    const reader = body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";
    let previous = -1n;
    try {
        for (;;) {
            const { done, value } = await reader.read();
            if (done) return;
            buffer += decoder.decode(value, { stream: true });
            const messages = buffer.split(/\r?\n\r?\n/);
            buffer = messages.pop() ?? "";
            if (buffer.length > 256) throw new Error("invalid_response");
            for (const message of messages) {
                if (message.startsWith(":")) continue;
                const match = /^event: refresh\r?\ndata: (\d{1,20})$/.exec(message);
                if (!match?.[1]) throw new Error("invalid_response");
                const sequence = BigInt(match[1]);
                if (sequence <= previous) continue;
                previous = sequence;
                refresh();
            }
        }
    } finally {
        await reader.cancel().catch(() => {});
    }
}

// Fetch supports the bearer header without placing session tokens in a URL.
// Normal polling continues independently when a proxy cannot stream.
export async function watchChanges(token: string, signal: AbortSignal, refresh: () => void, expired: () => void) {
    const headers = new Headers({ Accept: "text/event-stream" });
    if (token) headers.set("Authorization", "Bearer " + token);
    const response = await fetch("/api/v2/events", { headers, signal, cache: "no-store", redirect: "error" });
    if (response.status === 401) {
        expired();
        return;
    }
    if (!response.ok || !response.body || response.headers.get("Content-Type") !== "text/event-stream") {
        await response.body?.cancel();
        return;
    }
    await readChanges(response.body, refresh);
}
