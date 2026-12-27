import { ArrowUpRight, CirclePlay } from "lucide-react";
import { type Job, jobs } from "@/api/contracts";
import { Badge, ReadError } from "@/components/ui";
import type { Strings } from "@/locales/en";
import { useLanguage } from "@/hooks/language";
import { Link } from "@/hooks/navigation";
import { useQuery } from "@/hooks/monitor";
import { fileName, formatDuration, formatDate, formatBytes } from "@/lib/format";
import { jobMetrics, jobProgress } from "@/lib/jobs";

function jobStage(t: Strings, job: Job) {
    if (job.reason === "smb_lease_wait") return t.errors.smb_lease_wait;
    return job.stage && t.stages[job.stage];
}

export function JobStatus({ job }: { job: Job }) {
    const { t, locale } = useLanguage();
    const stage = jobStage(t, job);
    const retry = job.dueAt > 0 && (job.status === "waiting" || job.status === "pending");
    return (
        <div className="job-status">
            <Badge status={job.status} />
            {job.status === "running" && stage && <small>{stage}</small>}
            {retry && (
                <small>
                    {t.retryAt} · {formatDate(job.dueAt, locale)}
                </small>
            )}
        </div>
    );
}

export function JobMedia({ job }: { job: Job }) {
    const { locale, t } = useLanguage();
    if (job.kind === "scan") return null;
    const media = [
        job.codec?.toUpperCase(),
        job.width && job.height && job.width + " × " + job.height,
        job.durationMs && formatDuration(job.durationMs),
        job.bytes && job.bytes !== "0" && formatBytes(job.bytes, locale),
        (job.outputMode === "adjacent" || job.outputMode === "overwrite") && t.profile[job.outputMode],
    ].filter(Boolean);
    if (!media.length) return null;
    return <p>{media.join(" · ")}</p>;
}

export function JobProgress({ job }: { job: Job }) {
    const { t, locale } = useLanguage();
    const progress = jobProgress(job);
    if (progress == null) return <>—</>;
    return (
        <div className="job-progress">
            <progress value={progress} max={100} aria-label={t.progress} />
            {(progress / 100).toLocaleString(locale, { style: "percent", maximumFractionDigits: 1 })}
        </div>
    );
}

export function ActiveJobs() {
    const { t, locale } = useLanguage();
    const { data, error } = useQuery("jobs?status=running&limit=5", jobs);
    if (!data?.items.length && !error) return null;
    return (
        <section className="panel">
            <header className="panel-title">
                <h2>
                    <CirclePlay aria-hidden size={18} />
                    {t.nowRunning}
                </h2>
                <Link to="jobs" filter="running" className="text-link">
                    {t.seeAll}
                    <ArrowUpRight size={15} aria-hidden />
                </Link>
            </header>
            <ReadError error={error} stale={!!data} />
            {data?.items.map((job) => {
                const { speed, fps, eta, elapsed } = jobMetrics(job, locale);
                const metrics = [
                    job.test ? t.testJob : job.manual ? t.manualJob : t.jobs[job.kind],
                    jobStage(t, job),
                    job.workerId,
                    job.profileName || job.profileId,
                    elapsed,
                    speed,
                    fps && fps + " " + t.fps,
                    eta && t.remaining + " " + eta,
                ];
                return (
                    <article className="active-job" key={job.id}>
                        <div>
                            <h3 title={job.path}>{fileName(job.path) || job.rootId}</h3>
                            <JobMedia job={job} />
                            <p>{metrics.filter(Boolean).join(" · ")}</p>
                        </div>
                        {jobProgress(job) != null && <JobProgress job={job} />}
                    </article>
                );
            })}
        </section>
    );
}
