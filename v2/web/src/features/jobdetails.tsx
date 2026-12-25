import { useId, useState, type FormEvent } from "react";
import { Save } from "lucide-react";
import { HistoryPager } from "@/components/historypager";
import * as api from "@/api/contracts";
import { ApiError } from "@/api/client";
import { Details, Loading, ReadError } from "@/components/ui";
import { JobMedia } from "@/features/activity";
import { AttemptRows } from "@/features/metadata";
import { reason, useLanguage } from "@/hooks/language";
import { useMonitor, useQuery } from "@/hooks/monitor";
import { formatDate } from "@/lib/format";
import { attemptPath, canEditPriority, jobMetrics, jobPath, priorityRequest, type PriorityDraft } from "@/lib/jobs";

interface Props {
    row: api.Job;
    reviewOnly: boolean;
    disabled: boolean;
}

function PriorityForm({ row, job, reviewOnly, disabled }: Props & { job: api.Job }) {
    const { t } = useLanguage();
    const { client, run, pending } = useMonitor();
    const help = useId();
    const [draft, setDraft] = useState<PriorityDraft>();
    const conflict = !!draft && draft.revision !== job.revision;
    const blocked = disabled || pending || conflict;
    const request = draft && priorityRequest(row, job, draft, reviewOnly);

    async function save(event: FormEvent) {
        event.preventDefault();
        if (blocked || !request) return;
        const saved = await run(async () => {
            const updated = await client.request(jobPath(job.id) + "/priority", api.job, request);
            if (updated.id !== job.id) throw new ApiError("invalid_response", 0, true);
        }, t.prioritySaved);
        if (saved) setDraft(undefined);
    }

    return (
        <form onSubmit={save} className="priority-form">
            <label>
                {t.jobPriority}
                <input
                    type="number"
                    name="priority"
                    min={0}
                    max={999}
                    step={1}
                    required
                    inputMode="numeric"
                    value={draft?.value ?? String(job.priority)}
                    disabled={blocked}
                    aria-describedby={help}
                    onChange={(event) =>
                        setDraft({ revision: draft?.revision ?? job.revision, value: event.target.value })
                    }
                />
            </label>
            <div className="actions">
                <button type="submit" className="button small" disabled={blocked || !request}>
                    <Save size={15} aria-hidden />
                    {t.updatePriority}
                </button>
                {draft && (
                    <button type="button" className="text-link" disabled={pending} onClick={() => setDraft(undefined)}>
                        {conflict ? t.refresh : t.cancel}
                    </button>
                )}
            </div>
            <p id={help}>{t.priorityHelp}</p>
            {conflict && <p role="alert">{t.errors.status_conflict}</p>}
        </form>
    );
}

function AttemptPage({ id }: { id: string }) {
    const { t, locale } = useLanguage();
    const [sort, setSort] = useState<"newest" | "oldest">("newest");
    const [cursors, setCursors] = useState<string[]>([]);
    const { data, error, stale } = useQuery(attemptPath(id, sort, cursors.at(-1)), api.attempts);
    const next = data?.nextCursor;
    if (data?.items.some((item) => item.jobId !== id)) return <ReadError error={new ApiError("invalid_response")} />;
    return (
        <>
            <div className="attempt-tools">
                <label>
                    {t.sort}
                    <select
                        value={sort}
                        onChange={(event) => {
                            setSort(event.target.value === "oldest" ? "oldest" : "newest");
                            setCursors([]);
                        }}
                    >
                        <option value="newest">{t.order.newest}</option>
                        <option value="oldest">{t.order.oldest}</option>
                    </select>
                </label>
                {data && (
                    <span role="status">
                        {t.page} {(cursors.length + 1).toLocaleString(locale)} · {t.attempts}{" "}
                        {data.total.toLocaleString(locale)}
                    </span>
                )}
            </div>
            <ReadError error={error} stale={!!data} />
            {!error && !data && <Loading />}
            {data && !data.items.length && <p className="history-row">{t.noAttempts}</p>}
            {data && <AttemptRows items={data.items} />}
            <HistoryPager
                label={t.attemptHistory}
                cursors={cursors}
                setCursors={setCursors}
                next={next}
                stale={stale}
            />
        </>
    );
}

export function JobDetails({ row, reviewOnly, disabled }: Props) {
    const { t, locale } = useLanguage();
    const [history, setHistory] = useState(false);
    const { data, error, stale } = useQuery(jobPath(row.id), api.job);
    const job = data?.id === row.id && data.revision >= row.revision ? data : row;
    const current = data?.id === row.id && data.revision === row.revision;
    const { speed, fps, eta, elapsed } = jobMetrics(job, locale);
    const editable = canEditPriority(job, reviewOnly);

    return (
        <div className="detail-body">
            {job.path && <code>{job.path}</code>}
            <JobMedia job={job} />
            <Details
                fields={[
                    [t.identifier, job.id],
                    [t.scope, job.rootId],
                    [t.attempts, job.attempts.toLocaleString(locale)],
                    [t.assigned, job.workerId || "—"],
                    [t.profileName, job.profileName || job.profileId || "—"],
                    [t.started, formatDate(job.startedAt, locale)],
                    [t.finished, formatDate(job.finishedAt, locale)],
                    [t.elapsed, elapsed],
                    [t.speed, speed || "—"],
                    [t.fps, fps || "—"],
                    [t.remaining, eta || "—"],
                    [t.jobPriority, job.priority?.toLocaleString(locale) ?? "—"],
                ]}
            />
            {job.reason && <p>{reason(t, job.reason)}</p>}
            <ReadError error={error} stale />
            {editable && data && !current && <p role="status">{t.errors.status_conflict}</p>}
            {editable && (
                <PriorityForm job={job} row={row} disabled={disabled || stale || !current} reviewOnly={reviewOnly} />
            )}
            {job.attempts > 0 && (
                <details className="history" onToggle={(event) => setHistory(event.currentTarget.open)}>
                    <summary>
                        {t.attemptHistory} · {job.attempts.toLocaleString(locale)}
                    </summary>
                    {history && <AttemptPage id={job.id} />}
                </details>
            )}
        </div>
    );
}
