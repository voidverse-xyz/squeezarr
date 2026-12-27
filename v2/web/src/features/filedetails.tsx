import { FileTest } from "@/features/filetest";
import { Maintenance } from "@/features/maintenance";
import { HistoryPager } from "@/components/historypager";
import { ResultSummary } from "@/features/results";
import { Metadata } from "@/features/metadata";
import { useState } from "react";
import { RotateCw, Square } from "lucide-react";
import * as api from "@/api/contracts";
import { Badge, Confirm, Details, ReadError } from "@/components/ui";
import { reason, useLanguage } from "@/hooks/language";
import { useMonitor, useQuery } from "@/hooks/monitor";
import { formatBytes, formatColor, formatDate, formatDuration } from "@/lib/format";
import { fileActions, resultStatus, sameVersion } from "@/lib/publication";
import { JobProgress, JobStatus } from "@/features/activity";
import { jobProgress } from "@/lib/jobs";

interface Props {
    file: api.MediaFile;
    collapse: () => void;
    profiles?: api.Profile[];
    settings?: api.Settings;
    system: api.System;
    disabled: boolean;
}

function JobHistory({ jobs }: { jobs: api.Job[] }) {
    const { t, locale } = useLanguage();
    if (!jobs.length) return null;
    return (
        <details className="history">
            <summary>
                {t.recentJobs} · {jobs.length.toLocaleString(locale)}
            </summary>
            {jobs.map((job) => (
                <article key={job.id} className="history-row">
                    <div className="history-title">
                        <h3>{job.test ? t.testJob : job.manual ? t.manualJob : t.jobs[job.kind]}</h3>
                        <JobStatus job={job} />
                        <p>{formatDate(job.createdAt, locale)}</p>
                    </div>
                    <code>{job.id}</code>
                    {jobProgress(job) != null && <JobProgress job={job} />}
                    {job.reason && <p>{reason(t, job.reason)}</p>}
                </article>
            ))}
        </details>
    );
}

type Intent = { name: "stop" | "requeue"; revision: number };
export function FileDetails({ file, system, disabled, profiles, settings, collapse }: Props) {
    const { t, locale } = useLanguage();
    const { pending, run, client } = useMonitor();
    const [action, setAction] = useState<Intent>();
    const path = "files/" + encodeURIComponent(file.id);
    const [cursors, setCursors] = useState<string[]>([]);
    const cursor = cursors.at(-1);
    const { data, error, stale } = useQuery(
        cursor ? path + "?cursor=" + encodeURIComponent(cursor) : path,
        api.fileDetails,
    );
    const current = data && sameVersion(file, data);
    const actions = current && !system.reviewOnly ? fileActions(data.file) : [];
    const retentionUntil = current ? data.file.retentionUntil : file.retentionUntil;
    const blocked = pending || disabled || stale || !current;
    const stopping = action?.name === "stop";
    const conflict = action && (action.revision !== file.revision || !current || !actions.includes(action.name));

    function confirm() {
        if (!action || blocked || conflict) return;
        const revision = action.revision;
        void run(
            () => client.write(path + "/" + action.name, { revision }),
            stopping ? t.stopSuccess : t.requeueSuccess,
        );
        setAction(undefined);
    }

    return (
        <div className="detail-body">
            <code>{file.path}</code>
            <Details
                fields={[
                    [t.scope, file.rootId],
                    [t.identifier, file.id],
                    [t.added, formatDate(file.addedAt, locale)],
                    [t.duration, formatDuration(file.durationMs)],
                    [t.codec, file.codec.toUpperCase() || "—"],
                    [t.resolution, file.width > 0 && file.height > 0 ? file.width + " × " + file.height : "—"],
                    [t.color, formatColor(file.color, t)],
                    [
                        t.size,
                        <span title={BigInt(file.bytes).toLocaleString(locale) + " B"}>
                            {formatBytes(file.bytes, locale)}
                        </span>,
                    ],
                ]}
            />
            {file.reason && file.reason !== "retention_active" && <p>{reason(t, file.reason)}</p>}
            {retentionUntil > 0 && (
                <div className="banner caution" role="status">
                    <div>
                        <strong>{t.errors.retention_active}</strong>
                        <p>
                            {t.expiry} · {formatDate(retentionUntil, locale)}
                        </p>
                    </div>
                </div>
            )}
            <ReadError error={error} stale={!!data} />
            {!data && !error && <p role="status">{t.loading}</p>}
            {data && !current && <p role="status">{t.errors.status_conflict}</p>}
            {data?.unsettled && <div className="banner caution">{t.errors.publication_recovery}</div>}
            {!!actions.length && (
                <div className="actions">
                    {actions.includes("stop") && (
                        <button
                            className="button small"
                            disabled={blocked}
                            onClick={() => setAction({ name: "stop", revision: file.revision })}
                        >
                            <Square aria-hidden size={14} />
                            {t.stop}
                        </button>
                    )}
                    {actions.includes("requeue") && (
                        <button
                            className="button small"
                            disabled={blocked}
                            onClick={() => setAction({ name: "requeue", revision: file.revision })}
                        >
                            <RotateCw aria-hidden size={14} />
                            {t.requeue}
                        </button>
                    )}
                </div>
            )}
            {data && settings && !system.reviewOnly && (
                <FileTest
                    key={settings.revision + "/" + data.file.revision}
                    system={system}
                    settings={settings}
                    details={data}
                    disabled={blocked}
                />
            )}
            {data && <Maintenance system={system} details={data} disabled={blocked} onRemoveSource={collapse} />}
            {data && !!data.results.length && (
                <section className="history">
                    <h3>
                        {t.recentResults} · {t.page} {(cursors.length + 1).toLocaleString(locale)}
                    </h3>
                    {data.results.map((item) => (
                        <article className="history-row" key={item.id}>
                            <div className="history-title">
                                <h3>{item.profileId}</h3>
                                <Badge status={resultStatus(item)} />
                            </div>
                            <ResultSummary
                                item={item}
                                attempt={data.attempts?.find((attempt) => attempt.jobId === item.jobId)}
                            />
                            <Maintenance system={system} details={data} disabled={blocked} item={item} />
                        </article>
                    ))}
                </section>
            )}
            <HistoryPager
                label={t.recentResults}
                cursors={cursors}
                setCursors={setCursors}
                next={data?.nextCursor}
                stale={stale || pending}
            />
            {data && current && <Metadata data={data} profiles={profiles} />}
            {data && <JobHistory jobs={data.jobs} />}
            {action && (
                <Confirm
                    title={stopping ? t.stopTitle : t.requeueTitle}
                    action={stopping ? t.stop : t.requeue}
                    disabled={blocked || conflict}
                    onClose={() => setAction(undefined)}
                    onConfirm={confirm}
                >
                    <code>
                        {file.rootId} · {file.path}
                    </code>
                    <p>{stopping ? t.stopText : t.requeueText}</p>
                    {conflict && <p role="alert">{t.errors.status_conflict}</p>}
                </Confirm>
            )}
        </div>
    );
}
