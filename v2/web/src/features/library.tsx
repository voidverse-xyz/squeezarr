import { FileDetails } from "@/features/filedetails";
import { BatchActions } from "@/features/batch";
import { JobProgress, JobStatus } from "@/features/activity";
import { JobDetails } from "@/features/jobdetails";
import { useQuery } from "@/hooks/monitor";
import * as api from "@/api/contracts";
import { Collection } from "@/components/collection";
import { Badge, Details } from "@/components/ui";
import { useLanguage, reason } from "@/hooks/language";
import { fileName, formatBytes, formatDate, formatDuration } from "@/lib/format";
import { fileActions } from "@/lib/publication";
import { FileVideo, ListVideo, ScrollText } from "lucide-react";

function resolution(file: api.MediaFile) {
    return file.width > 0 && file.height > 0 ? file.width + " × " + file.height : "—";
}

export function Library({ disabled, system }: { disabled: boolean; system: api.System }) {
    const { t, locale } = useLanguage();
    const { data: settings, stale: settingsStale } = useQuery("settings", api.settings);
    const profiles = settings?.transcodeSettings;

    return (
        <Collection<api.MediaFile>
            schema={api.files}
            path="files"
            filters={[
                { name: "rootId", label: t.scope, options: system.roots },
                { name: "profileId", label: t.profileName, options: profiles },
                { name: "codec", label: t.codec },
            ]}
            selection={
                system.reviewOnly
                    ? undefined
                    : {
                          allowed: (file) => fileActions(file).length > 0,
                          controls: (selection) => (
                              <BatchActions {...selection} disabled={selection.disabled || disabled} />
                          ),
                      }
            }
            statuses={[
                "done",
                "queue",
                "pending",
                "queued",
                "processing",
                "transcoded",
                "replaced",
                "failed",
                "rejected",
                "stopped",
                "ignored",
            ]}
            searchLabel={t.searchFiles}
            empty={{ title: t.noFiles, hint: t.noFilesHint, icon: FileVideo }}
            describe={(file) => fileName(file.path)}
            columns={[
                {
                    label: t.file,
                    className: "name",
                    render: (file) => (
                        <div className="record-name">
                            <FileVideo aria-hidden size={18} />
                            <div>
                                <strong title={file.path}>{fileName(file.path)}</strong>
                                <span>
                                    {file.rootId} · {formatDate(file.addedAt, locale)}
                                </span>
                            </div>
                        </div>
                    ),
                },
                {
                    label: t.format,
                    render: (file) => (
                        <div className="technical">
                            {file.codec.toUpperCase() || "—"}
                            <span>{resolution(file)}</span>
                        </div>
                    ),
                },
                { label: t.duration, render: (file) => formatDuration(file.durationMs) },
                { label: t.size, render: (file) => formatBytes(file.bytes, locale) },
                { label: t.status, render: (file) => <Badge status={file.status} /> },
            ]}
            details={(file, stale, collapse) => (
                <FileDetails
                    key={file.id}
                    collapse={collapse}
                    system={system}
                    file={file}
                    profiles={profiles}
                    settings={settingsStale ? undefined : settings}
                    disabled={disabled || stale}
                />
            )}
        />
    );
}

export function Jobs({ system, disabled }: { system: api.System; disabled: boolean }) {
    const { t, locale } = useLanguage();
    return (
        <Collection<api.Job>
            schema={api.jobs}
            path="jobs"
            filters={[{ name: "workerId", label: t.assigned, options: system.workers }]}
            statuses={[
                "running",
                "pending",
                "held",
                "waiting",
                "succeeded",
                "failed",
                "cancelled",
                "superseded",
                "rejected",
            ]}
            searchLabel={t.searchJobs}
            empty={{ title: t.noJobs, hint: t.noJobsHint, icon: ListVideo }}
            describe={(job) =>
                (job.test ? t.testJob : job.manual ? t.manualJob : t.jobs[job.kind]) + " " + (job.path || job.rootId)
            }
            columns={[
                {
                    label: t.job,
                    className: "name",
                    render: (job) => (
                        <div className="record-name">
                            <ListVideo aria-hidden size={18} />
                            <div>
                                <strong>{job.test ? t.testJob : job.manual ? t.manualJob : t.jobs[job.kind]}</strong>
                                <span title={job.path}>{fileName(job.path) || job.rootId}</span>
                            </div>
                        </div>
                    ),
                },
                { label: t.created, render: (job) => formatDate(job.createdAt, locale) },
                { label: t.progress, render: (job) => <JobProgress job={job} /> },
                { label: t.status, render: (job) => <JobStatus job={job} /> },
            ]}
            details={(job, stale) => (
                <JobDetails row={job} reviewOnly={system.reviewOnly} disabled={disabled || stale} />
            )}
        />
    );
}

export function EventLog() {
    const { t, locale } = useLanguage();
    return (
        <Collection<api.Log>
            schema={api.logs}
            path="logs"
            statuses={["info", "warn", "error"]}
            searchLabel={t.searchLogs}
            empty={{ title: t.noLogs, hint: t.noLogsHint, icon: ScrollText }}
            describe={(log) => reason(t, log.code)}
            columns={[
                {
                    label: t.event,
                    className: "name",
                    render: (log) => (
                        <div className="record-name">
                            <div>
                                <strong>{reason(t, log.code)}</strong>
                                <span>{log.code}</span>
                            </div>
                        </div>
                    ),
                },
                { label: t.time, render: (log) => formatDate(log.createdAt, locale) },
                { label: t.scope, render: (log) => log.rootId || "—" },
                { label: t.severity, render: (log) => <Badge status={log.level} /> },
            ]}
            details={(log) => (
                <div className="detail-body">
                    <Details
                        fields={[
                            [t.identifier, log.id],
                            [t.event, log.code],
                        ]}
                    />
                    {log.message && <p>{log.message}</p>}
                </div>
            )}
        />
    );
}
