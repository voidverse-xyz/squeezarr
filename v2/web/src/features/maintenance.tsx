import { useEffect, useRef, useState } from "react";
import { ArchiveRestore, LoaderCircle, Replace, Trash2 } from "lucide-react";
import { ApiError } from "@/api/client";
import { deletion, replacement, type Deletion, type FileDetails, type Result, type System } from "@/api/contracts";
import { Confirm, Dialog } from "@/components/ui";
import { translated, useLanguage } from "@/hooks/language";
import { useMonitor } from "@/hooks/monitor";
import { formatBytes, formatDate } from "@/lib/format";
import {
    canDelete,
    canReplace,
    canRestore,
    matchesDeletion,
    deletionRequest,
    localInspectorReady,
} from "@/lib/publication";
import { Publication } from "@/features/publication";

interface Props {
    item?: Result;
    system: System;
    details: FileDetails;
    onRemoveSource?: () => void;
    disabled: boolean;
}

interface ReviewProps {
    plan: Deletion;
    disabled: boolean;
    conflict: boolean;
    onClose: () => void;
    remove: () => void;
}

function ReviewDeletion({ plan, disabled, conflict, onClose, remove }: ReviewProps) {
    const { t, locale } = useLanguage();
    const [expired, setExpired] = useState(() => Date.now() >= plan.expiresAt);
    useEffect(() => {
        const timer = window.setTimeout(() => setExpired(true), Math.max(0, plan.expiresAt - Date.now()));
        return () => clearTimeout(timer);
    }, [plan.expiresAt]);

    return (
        <Confirm
            title={plan.resultId ? t.deleteOutputTitle : t.deleteSourceTitle}
            action={t.deletePermanently}
            danger
            disabled={disabled || expired || conflict}
            onClose={onClose}
            onConfirm={remove}
        >
            <p>{plan.resultId ? t.deleteOutputHint : t.deleteSourceHint}</p>
            <strong>
                {t.deleteScope} · {plan.items.length.toLocaleString(locale)}
            </strong>
            <ul className="batch-list deletion-list">
                {plan.items.map((item) => (
                    <li key={item.path}>
                        <strong>
                            {item.role === "source" ? t.source : t.output} · {formatBytes(item.bytes, locale)}
                        </strong>
                        <code>{item.path}</code>
                    </li>
                ))}
            </ul>
            <p>
                {t.reviewExpiry} · {formatDate(plan.expiresAt, locale)}
            </p>
            {conflict || expired ? (
                <p role="alert">{expired ? t.reviewExpired : t.errors.status_conflict}</p>
            ) : (
                <div className="banner danger">{t.irreversible}</div>
            )}
        </Confirm>
    );
}

type Intent =
    | { kind: "preview"; error?: string }
    | { kind: "delete"; plan: Deletion }
    | { kind: "rollback" | "replace"; revision: number; resultId: string };

export function Maintenance({ item, system, details, disabled, onRemoveSource }: Props) {
    const { t, locale } = useLanguage();
    const { client, run, pending } = useMonitor();
    const [intent, setIntent] = useState<Intent>();
    const inspection = useRef<AbortController | null>(null);
    useEffect(() => () => inspection.current?.abort(), []);
    const { file } = details;
    const resultId = item?.id ?? "";
    const endpoint = "files/" + encodeURIComponent(file.id);
    const blocked = disabled || pending;
    const restore = item && canRestore(system, details, resultId);
    const replace = item && canReplace(system, details, resultId);
    const deletable = canDelete(system, details, resultId);
    const showDelete = item ? item.canDelete : details.canDelete;
    const showAction = !system.reviewOnly && (item?.canRollback || item?.canReplace || showDelete);

    function close() {
        inspection.current?.abort();
        inspection.current = null;
        setIntent(undefined);
    }

    // A preview can hash large files. Cancelling it only discards this inspection,
    // and never cancels or replays a confirmed deletion.
    async function preview() {
        if (blocked || !deletable || inspection.current) return;
        const controller = new AbortController();
        inspection.current = controller;
        setIntent({ kind: "preview" });
        try {
            const plan = await client.request(endpoint + "/deletion", deletion, {
                method: "POST",
                body: { resultId },
                revision: file.revision,
                signal: controller.signal,
            });
            if (controller.signal.aborted) return;
            if (!matchesDeletion(plan, file, resultId)) throw new ApiError("invalid_response");
            setIntent({ kind: "delete", plan });
        } catch (error) {
            if (!controller.signal.aborted)
                setIntent({ kind: "preview", error: error instanceof ApiError ? error.message : "unexpected" });
        } finally {
            if (inspection.current === controller) inspection.current = null;
        }
    }

    function remove(plan: Deletion) {
        const request = deletionRequest(system, details, plan, resultId);
        if (blocked || !request) return;
        // Discard the one-use confirmation even if the reply is lost.
        close();
        // Stop detail polling before a confirmed removal invalidates the URL.
        // The collection and command receipt remain mounted until refreshed.
        if (!resultId) onRemoveSource?.();
        void run(() => client.write(endpoint + "/delete", request), t.removalSuccess);
    }

    const current = intent && "revision" in intent && intent.revision === file.revision && intent.resultId === resultId;
    const allowed = current && (intent.kind === "replace" ? replace : restore);

    function confirm() {
        if (!intent || !("revision" in intent) || blocked || !allowed) return;
        close();
        const id = encodeURIComponent(resultId);
        const options = { body: { fileId: file.id }, revision: intent.revision };
        if (intent.kind === "replace") {
            void run(
                () => client.request("results/" + id + "/replace", replacement, { ...options, method: "POST" }),
                t.replaceSuccess,
            );
        } else {
            void run(() => client.write("publications/" + id + "/rollback", options), t.restoreSuccess);
        }
    }

    return (
        <>
            {showAction && (
                <div className="actions">
                    {item?.canRollback && (
                        <button
                            type="button"
                            className="button small"
                            disabled={blocked || !restore}
                            onClick={() => setIntent({ kind: "rollback", revision: file.revision, resultId })}
                        >
                            <ArchiveRestore aria-hidden size={15} />
                            {t.restore}
                        </button>
                    )}
                    {item?.canReplace && (
                        <button
                            type="button"
                            className="button small"
                            disabled={blocked || !replace}
                            onClick={() => setIntent({ kind: "replace", revision: file.revision, resultId })}
                        >
                            <Replace aria-hidden size={15} />
                            {t.replace}
                        </button>
                    )}
                    {showDelete && (
                        <button
                            type="button"
                            className="button small danger-link"
                            disabled={blocked || !deletable}
                            onClick={preview}
                        >
                            <Trash2 aria-hidden size={15} />
                            {item ? t.deleteOutput : t.deleteSource}
                        </button>
                    )}
                    {!restore && !replace && !deletable && <p>{t.restoreRequirements}</p>}
                    {item?.canReplace && !localInspectorReady(system) && <p>{t.inspectorRequired}</p>}
                </div>
            )}

            {intent?.kind === "preview" && (
                <Dialog title={item ? t.deleteOutput : t.deleteSource} onClose={close}>
                    <div className="dialog-body">
                        {intent.error ? (
                            <div role="alert" className="banner danger">
                                {translated(t.errors, intent.error) ?? t.errors.unexpected}
                            </div>
                        ) : (
                            <div role="status" className="banner policy">
                                <LoaderCircle className="spin" aria-hidden size={18} />
                                <span>{t.inspectingDeletion}</span>
                            </div>
                        )}
                        <code>
                            {file.rootId} · {item?.path || file.path}
                        </code>
                    </div>
                    <footer className="dialog-actions">
                        <button type="button" className="button" onClick={close}>
                            {intent.error ? t.close : t.cancel}
                        </button>
                    </footer>
                </Dialog>
            )}
            {intent?.kind === "delete" && (
                <ReviewDeletion
                    plan={intent.plan}
                    disabled={blocked}
                    conflict={!deletable || !matchesDeletion(intent.plan, file, resultId)}
                    onClose={close}
                    remove={() => remove(intent.plan)}
                />
            )}
            {intent && "revision" in intent && item && (
                <Confirm
                    title={intent.kind === "replace" ? t.replaceTitle : t.restoreTitle}
                    action={intent.kind === "replace" ? t.replace : t.restore}
                    danger
                    disabled={blocked || !allowed}
                    onClose={close}
                    onConfirm={confirm}
                >
                    <p>
                        {item.profileId} · {formatDate(item.recordedAt, locale)}
                    </p>
                    <code>
                        {file.rootId} · {file.path}
                    </code>
                    {intent.kind === "replace" && (
                        <>
                            <code>
                                {t.output} · {item.path}
                            </code>
                            <Publication system={system} overwrite />
                        </>
                    )}
                    <p>{intent.kind === "replace" ? t.replaceHint : t.restoreText}</p>
                    {!allowed && <p role="alert">{t.errors.status_conflict}</p>}
                </Confirm>
            )}
        </>
    );
}
