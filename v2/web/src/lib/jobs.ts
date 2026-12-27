import { priority, type Job } from "../api/contracts.ts";
import { formatDuration, formatElapsed, type Locale } from "./format.ts";

// Pausing dispatch leaves the current attempt running. A waiting or held job
// can still carry samples from its previous attempt, including a start time.
export function jobProgress(job: Job) {
    return job.status === "running" && !job.finishedAt && encoding(job) ? job.progress : null;
}

function encoding(job: Job) {
    return job.stage === "encoding" || (!job.stage && job.kind === "transcode");
}

export function jobMetrics(job: Job, locale: Locale, now = Date.now()) {
    const running = job.status === "running" && !job.finishedAt;
    const metric = (value?: number | null) =>
        running && encoding(job) && value && value > 0
            ? value.toLocaleString(locale, { maximumFractionDigits: 2 })
            : null;
    const end = running ? now : job.finishedAt;
    const elapsed = formatElapsed(job.startedAt, end);
    const speed = metric(job.speed);
    const eta =
        running && encoding(job) && job.etaSeconds && job.etaSeconds > 0 ? formatDuration(job.etaSeconds * 1000) : null;
    return { speed: speed && speed + "×", fps: metric(job.fps), elapsed, eta };
}

export interface PriorityDraft {
    revision: number;
    value: string;
}

export function jobPath(id: string) {
    return "jobs/" + encodeURIComponent(id);
}

export function attemptPath(id: string, sort: "newest" | "oldest", cursor?: string) {
    const query = new URLSearchParams({ limit: "5", sort });
    if (cursor) query.set("cursor", cursor);
    return jobPath(id) + "/attempts?" + query;
}

export function canEditPriority(job: Job, reviewOnly: boolean) {
    return (
        !reviewOnly &&
        job.canPrioritize &&
        job.priority !== null &&
        job.kind === "transcode" &&
        !job.manual &&
        (job.status === "waiting" || job.status === "pending")
    );
}

// The list and detail views poll independently. A draft stays bound to the
// version that was current on the first edit, even across a refresh.
export function priorityRequest(row: Job, job: Job, draft: PriorityDraft, reviewOnly: boolean) {
    if (!canEditPriority(row, reviewOnly) || !canEditPriority(job, reviewOnly)) return null;
    if (
        row.id !== job.id ||
        row.revision !== job.revision ||
        job.revision !== draft.revision ||
        row.priority !== job.priority
    )
        return null;
    if (!/^\d{1,3}$/.test(draft.value)) return null;
    const parsed = priority.safeParse(Number(draft.value));
    if (!parsed.success || parsed.data === job.priority) return null;
    return { method: "PUT" as const, revision: draft.revision, body: { priority: parsed.data } };
}
