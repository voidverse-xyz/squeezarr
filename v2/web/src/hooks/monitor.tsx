import type { ZodType } from "zod";
import { ApiError, type Client } from "@/api/client";
import { batch, type Batch } from "@/api/contracts";
import { pendingCommand } from "@/api/receipts";
import { createContext, useCallback, useContext, useEffect, useRef, useState, type ReactNode } from "react";

interface Notice {
    error?: ApiError;
    message?: string;
    recovered?: boolean;
    failures?: Batch["items"];
}

interface Monitor {
    client: Client;
    changes: EventTarget;
    revision: number;
    refresh: () => void;
    busy: boolean;
    pending: boolean;
    notice: Notice | null;
    dismiss: () => void;
    run: (operation: () => Promise<unknown>, message?: string) => Promise<boolean>;
}

const MonitorContext = createContext<Monitor | null>(null);

export function MonitorProvider({ client, children }: { client: Client; children: ReactNode }) {
    const [revision, setRevision] = useState(0);
    const [pending, setPending] = useState(false);
    const [notice, setNotice] = useState<Notice | null>(() => {
        const key = pendingCommand();
        return key ? { error: new ApiError("unconfirmed", 0, true, key) } : null;
    });
    const inFlight = useRef(false);
    const receiptKey = notice?.error?.receiptKey;
    const [changes] = useState(() => new EventTarget());

    useEffect(() => {
        let active: AbortController | undefined;
        let retry: number | undefined;
        function stop() {
            clearTimeout(retry);
            active?.abort();
        }
        function start() {
            stop();
            if (document.hidden) return;
            active = new AbortController();
            const { signal } = active;
            const refresh = () => {
                if (!signal.aborted) changes.dispatchEvent(new Event("refresh"));
            };
            void client
                .watch(signal, refresh)
                .catch(() => {})
                .finally(() => {
                    if (!signal.aborted) retry = window.setTimeout(start, 15000);
                });
        }
        start();
        document.addEventListener("visibilitychange", start);
        return () => {
            stop();
            document.removeEventListener("visibilitychange", start);
        };
    }, [client, changes]);

    const refresh = useCallback(async () => {
        if (inFlight.current) return;
        if (!receiptKey) {
            setNotice(null);
            setRevision((current) => current + 1);
            return;
        }

        inFlight.current = true;
        setPending(true);
        try {
            const data = await client.receipt(receiptKey);
            const result = batch.safeParse(data);
            const failures = result.success ? result.data.items.filter((item) => !item.success) : [];
            setNotice({ recovered: true, failures });
        } catch (error) {
            const failure =
                error instanceof ApiError ? error : new ApiError("receipt_unavailable", 0, true, receiptKey);
            setNotice({ error: failure });
        } finally {
            setRevision((current) => current + 1);
            inFlight.current = false;
            setPending(false);
        }
    }, [receiptKey, client]);

    useEffect(() => {
        if (!notice?.message) return;
        const timer = window.setTimeout(() => setNotice(null), 5000);
        return () => clearTimeout(timer);
    }, [notice]);

    async function run(operation: () => Promise<unknown>, message?: string) {
        if (inFlight.current || notice?.error?.ambiguous) return false;
        inFlight.current = true;
        setPending(true);
        setNotice(null);

        try {
            await operation();
            if (message) setNotice({ message });
            return true;
        } catch (error) {
            const failure = error instanceof ApiError ? error : new ApiError("unexpected", 0, true);
            setNotice({ error: failure });
            return false;
        } finally {
            setRevision((current) => current + 1);
            inFlight.current = false;
            setPending(false);
        }
    }

    const value = {
        client,
        changes,
        revision,
        refresh,
        notice,
        dismiss: () => {
            if (!notice?.error?.ambiguous) setNotice(null);
        },
        busy: pending,
        run,
        pending: pending || !!notice?.error?.ambiguous,
    };
    return <MonitorContext.Provider value={value}>{children}</MonitorContext.Provider>;
}

export function useMonitor() {
    const monitor = useContext(MonitorContext);
    if (!monitor) throw new Error("Missing MonitorProvider");
    return monitor;
}

interface Read<T> {
    path: string;
    revision: number;
    data?: T;
    error?: ApiError;
}

const POLL_INTERVAL = 5000;

export function useQuery<T>(path: string, schema: ZodType<T>) {
    const { client, revision, changes } = useMonitor();
    const [latest, setLatest] = useState<Read<T>>();

    useEffect(() => {
        const controller = new AbortController();
        let timer: number | undefined;
        let loading = false;

        async function update() {
            if (loading || controller.signal.aborted) return;
            clearTimeout(timer);
            loading = true;
            try {
                const data = await client.request(path, schema, { signal: controller.signal });
                if (!controller.signal.aborted) setLatest({ path, revision, data });
            } catch (error) {
                if (controller.signal.aborted) return;
                const failure = error instanceof ApiError ? error : new ApiError("unexpected");
                setLatest((previous) => ({
                    path,
                    revision,
                    data: previous?.path === path ? previous.data : undefined,
                    error: failure,
                }));
            } finally {
                loading = false;
                if (!controller.signal.aborted && !document.hidden) timer = window.setTimeout(update, POLL_INTERVAL);
            }
        }

        function onVisibilityChange() {
            if (document.hidden) clearTimeout(timer);
            else {
                // A suspended tab must refresh before showing active controls.
                setLatest((current) => current && { ...current, revision: -1 });
                void update();
            }
        }

        void update();
        changes.addEventListener("refresh", update);
        document.addEventListener("visibilitychange", onVisibilityChange);
        return () => {
            changes.removeEventListener("refresh", update);
            controller.abort();
            clearTimeout(timer);
            document.removeEventListener("visibilitychange", onVisibilityChange);
        };
    }, [path, schema, client, revision, changes]);

    const current = latest?.path === path ? latest : undefined;
    return { data: current?.data, error: current?.error, stale: !!current?.error || current?.revision !== revision };
}
