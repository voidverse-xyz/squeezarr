import { useState } from "react";
import { RotateCw, Square } from "lucide-react";
import { useLanguage, reason } from "@/hooks/language";
import { useMonitor } from "@/hooks/monitor";
import type { Selection } from "@/components/collection";
import { Confirm, Dialog } from "@/components/ui";
import { batch, type MediaFile } from "@/api/contracts";
import { batchRequest, batchResults, selectionChanged, type Results, type Action } from "@/lib/batch";
import { fileActions } from "@/lib/publication";

function Receipt({ items, onClose }: { items: Results; onClose: () => void }) {
    const { t, locale } = useLanguage();
    const failed = items.filter((item) => !item.success);
    return (
        <Dialog title={t.batchResult} onClose={onClose}>
            <div className="dialog-body">
                <h3>
                    {t.batchApplied} · {(items.length - failed.length).toLocaleString(locale)} {t.of}{" "}
                    {items.length.toLocaleString(locale)}
                </h3>
                {failed.length > 0 && (
                    <>
                        <p>{t.batchFailures}</p>
                        <ul className="batch-list">
                            {failed.map((item) => (
                                <li key={item.id}>
                                    <code>
                                        {item.rootId} · {item.path}
                                    </code>
                                    <p>{reason(t, item.output)}</p>
                                </li>
                            ))}
                        </ul>
                    </>
                )}
            </div>
            <footer className="dialog-actions">
                <button type="button" className="button primary" onClick={onClose}>
                    {t.close}
                </button>
            </footer>
        </Dialog>
    );
}

export function BatchActions({ selected, rows, disabled, clear }: Selection<MediaFile>) {
    const { t, locale } = useLanguage();
    const { run, client, pending } = useMonitor();
    const [intent, setIntent] = useState<{ action: Action; files: MediaFile[] }>();
    const [results, setResults] = useState<Results>();
    const changed = selectionChanged(selected, rows) || intent?.files.some((file) => !selected.includes(file));
    const blocked = disabled || pending || changed;
    const stopping = intent?.action === "stop";

    async function submit() {
        if (!intent || blocked) return;
        const { action, files } = intent;
        const success = await run(async () => {
            const result = await client.request("files/batch", batch, {
                method: "POST",
                body: batchRequest(action, files),
            });
            setResults(batchResults(files, result));
        }, t.batchFinished);
        setIntent(undefined);
        if (success) clear();
    }

    return (
        <>
            {!!selected.length && (
                <div className="actions">
                    <span>
                        {t.selected} · {selected.length.toLocaleString(locale)}
                    </span>
                    {(["stop", "requeue"] as const).map((action) => {
                        const files = selected.filter((file) => fileActions(file).includes(action));
                        if (!files.length) return null;
                        return (
                            <button
                                type="button"
                                key={action}
                                className="button small"
                                disabled={blocked}
                                onClick={() => setIntent({ action, files })}
                            >
                                {action === "stop" ? (
                                    <Square aria-hidden size={14} />
                                ) : (
                                    <RotateCw aria-hidden size={14} />
                                )}
                                {t[action]} ({files.length.toLocaleString(locale)})
                            </button>
                        );
                    })}
                    <button type="button" className="text-link" onClick={clear}>
                        {t.clearSelection}
                    </button>
                </div>
            )}
            {changed && (
                <p className="selection-warning" role="alert">
                    {t.selectionChanged}
                </p>
            )}
            {intent && (
                <Confirm
                    title={stopping ? t.batchStop : t.batchRequeue}
                    action={t[intent.action] + " (" + intent.files.length.toLocaleString(locale) + ")"}
                    onClose={() => {
                        if (!pending) setIntent(undefined);
                    }}
                    onConfirm={() => void submit()}
                    disabled={blocked}
                >
                    <strong>
                        {t.batchCount} · {intent.files.length.toLocaleString(locale)} {t.of}{" "}
                        {selected.length.toLocaleString(locale)}
                    </strong>
                    <p>{stopping ? t.batchStopHint : t.batchRequeueHint}</p>
                    <ul className="batch-list">
                        {intent.files.map((file) => (
                            <li key={file.id}>
                                <code>
                                    {file.rootId} · {file.path}
                                </code>
                            </li>
                        ))}
                    </ul>
                    {changed && <p role="alert">{t.selectionChanged}</p>}
                </Confirm>
            )}
            {results && <Receipt items={results} onClose={() => setResults(undefined)} />}
        </>
    );
}
