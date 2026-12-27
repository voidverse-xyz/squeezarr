import { z } from "zod";
import { watchChanges } from "./events.ts";
import { envelope } from "./contracts.ts";
import { forgetCommand, hasReceipt, rememberCommand } from "./receipts.ts";

const REQUEST_TIMEOUT = 15_000;
// These actions re-read complete media files before changing anything.
const VERIFICATION_TIMEOUT = 6 * 60 * 60 * 1000 + 60_000;
const API_PREFIX = "/api/v2/";
const RECEIPT_PATH = "commands/receipt";

export class ApiError extends Error {
    readonly status: number;
    readonly ambiguous: boolean;
    readonly receiptKey?: string;

    constructor(code: string, status = 0, ambiguous = false, receiptKey?: string) {
        super(code);
        this.status = status;
        this.ambiguous = ambiguous;
        this.receiptKey = receiptKey;
    }
}

// randomUUID is unavailable on some local HTTP origins.
export function newId() {
    const bytes = crypto.getRandomValues(new Uint8Array(16));
    return Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("");
}

interface RequestOptions {
    method?: "GET" | "POST" | "PUT";
    body?: unknown;
    signal?: AbortSignal;
    revision?: number;
}

export function createClient(token: string, onExpired: () => void) {
    async function send<T>(path: string, schema: z.ZodType<T>, options: RequestOptions, key?: string): Promise<T> {
        const { method = "GET", revision, signal } = options;
        const mutation = method !== "GET";
        const headers = new Headers({ Accept: "application/json" });

        if (token) headers.set("Authorization", "Bearer " + token);
        if (key) headers.set("Idempotency-Key", key);
        if (mutation) headers.set("Content-Type", "application/json");
        if (revision != null) headers.set("If-Match", '"' + revision + '"');

        const controller = new AbortController();
        const cancel = () => controller.abort();
        signal?.throwIfAborted();
        signal?.addEventListener("abort", cancel);
        const verifiesMedia = mutation && /\/(deletion|delete|rollback)$/.test(path);
        const timeout = mutation && path.endsWith("/test") ? 45_000 : REQUEST_TIMEOUT;
        const timer = setTimeout(cancel, verifiesMedia ? VERIFICATION_TIMEOUT : timeout);

        try {
            const response = await fetch(API_PREFIX + path, {
                method,
                headers,
                body: mutation ? JSON.stringify(options.body ?? {}) : undefined,
                signal: controller.signal,
                cache: "no-store",
                redirect: "error",
            });

            if (response.status === 401 && path !== "auth/login") onExpired();
            const result = envelope.safeParse(await response.json());
            if (!result.success) throw new ApiError("invalid_response", response.status, mutation);
            if (path === RECEIPT_PATH) {
                // An error status alone cannot distinguish a failed lookup from a
                // recorded command failure. Only a settled receipt can do that.
                const { success, output, data } = result.data;
                if (success !== response.ok || data === undefined) throw new ApiError("invalid_response");
                if (response.headers.get("Squeezarr-Receipt") !== "settled") {
                    if (response.status === 404 && output === "not_found") throw new ApiError("receipt_missing", 404);
                    if (response.status === 409 && output === "command_pending")
                        throw new ApiError("command_pending", 409, true, key);
                    throw new ApiError("receipt_unavailable", response.status, true, key);
                }
            }
            if (!response.ok || !result.data.success) {
                const uncertain = response.status >= 500 || result.data.output === "operation_unsettled";
                throw new ApiError(result.data.output, response.status, mutation && uncertain);
            }

            const payload = schema.safeParse(result.data.data);
            if (!payload.success) throw new ApiError("invalid_response", response.status, mutation);
            return payload.data;
        } catch (error) {
            if (error instanceof ApiError) throw error;
            if (signal?.aborted) throw error;
            throw new ApiError(controller.signal.aborted ? "timeout" : "connection_failed", 0, mutation);
        } finally {
            clearTimeout(timer);
            signal?.removeEventListener("abort", cancel);
        }
    }

    async function request<T>(path: string, schema: z.ZodType<T>, options: RequestOptions = {}): Promise<T> {
        if (!options.method || options.method === "GET") return send(path, schema, options);
        const key = newId();
        if (!hasReceipt(path)) return send(path, schema, options, key);

        options.signal?.throwIfAborted();
        rememberCommand(key);
        try {
            const data = await send(path, schema, options, key);
            forgetCommand(key);
            return data;
        } catch (error) {
            if (error instanceof ApiError && !error.ambiguous) {
                forgetCommand(key);
                throw error;
            }
            throw new ApiError(
                error instanceof ApiError ? error.message : "connection_failed",
                error instanceof ApiError ? error.status : 0,
                true,
                key,
            );
        }
    }

    // Receipt reads never replay the original write. An unresolved claim and
    // an admitted command that returned operation_unsettled are distinct.
    async function receipt(key: string) {
        try {
            const data = await send(RECEIPT_PATH, z.unknown(), {}, key);
            forgetCommand(key);
            return data;
        } catch (error) {
            if (!(error instanceof ApiError)) throw new ApiError("receipt_unavailable", 0, true, key);
            if (error.ambiguous) throw error;
            if (!error.status || error.status === 401 || error.message === "invalid_response")
                throw new ApiError("receipt_unavailable", error.status, true, key);
            forgetCommand(key);
            throw error;
        }
    }

    function write(path: string, options: RequestOptions = {}) {
        return request(path, z.unknown(), { method: "POST", ...options });
    }

    function watch(signal: AbortSignal, refresh: () => void) {
        return watchChanges(token, signal, refresh, onExpired);
    }

    return { request, write, receipt, watch };
}

export type Client = ReturnType<typeof createClient>;
