import {
    ArrowUpRight,
    FolderOpen,
    FolderSearch,
    HardDrive,
    CirclePlay,
    Clock,
    Library,
    Activity,
    CheckCircle2,
    ShieldAlert,
    RefreshCw,
} from "lucide-react";
import { Link } from "@/hooks/navigation";
import { translated, useLanguage, reason } from "@/hooks/language";
import { formatBytes, formatDate, formatReduction } from "@/lib/format";
import { useMonitor, useQuery } from "@/hooks/monitor";
import { logs, type System } from "@/api/contracts";
import { Badge, Details, Empty, ReadError, Loading } from "@/components/ui";
import { ActiveJobs } from "@/features/activity";
import { Publication } from "@/features/publication";
import { ConversionHistory } from "@/features/results";

export function StorageHold({ system }: { system: System }) {
    const { t } = useLanguage();
    const affected = system.roots.filter((root) => root.status !== "healthy");
    const first = affected[0];
    if (!first) return null;

    return (
        <section className="banner caution" role="status">
            <ShieldAlert aria-hidden size={22} />
            <div>
                <strong>
                    {t.storageHold} · {affected.map((root) => root.name).join(", ")}
                </strong>
                <p>
                    {reason(t, first.reason || "storage_unchecked")} {t.holdText}
                </p>
            </div>
            <Link to="stats" className="button small">
                {t.goToRoots}
                <ArrowUpRight aria-hidden size={15} />
            </Link>
        </section>
    );
}

function Statistics({ system }: { system: System }) {
    const { t, locale } = useLanguage();
    const cards = [
        { label: t.totalFiles, value: (system.counts.total ?? 0).toLocaleString(locale), to: "files", icon: Library },
        { label: t.librarySize, value: formatBytes(system.bytes, locale), to: "stats", icon: HardDrive },
        { label: t.savedSpace, value: formatBytes(system.savedBytes, locale), to: "stats", icon: CheckCircle2 },
        { label: t.jobsActive, value: system.activeJobs.toLocaleString(locale), to: "jobs", icon: CirclePlay },
    ] as const;

    return (
        <div className="summary">
            {cards.map(({ label, value, to, icon: Icon }) => (
                <Link key={label} to={to} className="panel metric">
                    <span>
                        <Icon aria-hidden size={17} />
                        {label}
                    </span>
                    <strong>{value}</strong>
                </Link>
            ))}
        </div>
    );
}

function Folders({ system, disabled }: { system: System; disabled: boolean }) {
    const { t, locale } = useLanguage();
    const { client, run, pending } = useMonitor();

    return (
        <section className="panel">
            <header className="panel-title">
                <h2>
                    <FolderOpen aria-hidden size={18} />
                    {t.folders}
                </h2>
                {system.roots.length > 0 && system.roots.every((root) => root.status === "healthy") && (
                    <span className="ready">
                        <CheckCircle2 size={14} aria-hidden />
                        {t.ready}
                    </span>
                )}
            </header>
            {system.roots.length === 0 && <Empty title={t.noRoots} hint={t.noRootsHint} icon={HardDrive} />}
            {system.roots.map((root) => (
                <article className="folder" key={root.id}>
                    <div className="folder-label">
                        <h3>{root.name}</h3>
                        <code>{root.path}</code>
                        {root.reason && <p>{reason(t, root.reason)}</p>}
                    </div>
                    <Details
                        fields={[
                            [t.files, root.files.toLocaleString(locale)],
                            [t.free, root.status === "healthy" ? formatBytes(root.availableBytes, locale) : "—"],
                            [t.checked, formatDate(root.checkedAt, locale)],
                        ]}
                    />
                    <div className="folder-actions">
                        <Badge status={root.status} />
                        <button
                            className="button small"
                            disabled={disabled || pending}
                            onClick={() =>
                                void run(
                                    () => client.write("roots/" + encodeURIComponent(root.id) + "/check"),
                                    t.checkSuccess,
                                )
                            }
                        >
                            <RefreshCw aria-hidden size={14} />
                            {t.check}
                        </button>
                        <button
                            type="button"
                            className="button small"
                            disabled={disabled || pending}
                            onClick={() =>
                                void run(
                                    () => client.write("roots/" + encodeURIComponent(root.id) + "/scan"),
                                    system.paused ? t.queuedScan : t.scanSuccess,
                                )
                            }
                        >
                            <FolderSearch aria-hidden size={15} />
                            {t.scanFolder}
                        </button>
                    </div>
                </article>
            ))}
        </section>
    );
}

function Distribution({ system }: { system: System }) {
    const { t, locale } = useLanguage();
    const total = system.counts.total ?? 0;
    const statuses = [
        "pending",
        "queued",
        "processing",
        "transcoded",
        "replaced",
        "failed",
        "rejected",
        "stopped",
        "ignored",
    ];
    const present = statuses.filter((status) => (system.counts[status] ?? 0) > 0);
    const queue = (system.counts.pending ?? 0) + (system.counts.queued ?? 0);
    const done = (system.counts.transcoded ?? 0) + (system.counts.replaced ?? 0);
    return (
        <section className="panel">
            <header className="panel-title">
                <h2>
                    <Activity aria-hidden size={18} />
                    {t.distribution}
                </h2>
            </header>
            {!present.length ? (
                <Empty title={t.noFiles} hint={t.noFilesHint} icon={Library} />
            ) : (
                <div className="distribution">
                    <div className="distribution-totals">
                        <Link to="files" filter="queue" className="text-link">
                            {t.statuses.queue} · {queue.toLocaleString(locale)}
                        </Link>
                        <Link to="files" filter="done" className="text-link">
                            {t.statuses.done} · {done.toLocaleString(locale)}
                        </Link>
                    </div>
                    {present.map((status) => {
                        const count = system.counts[status]!;
                        return (
                            <Link key={status} to="files" filter={status} className="distribution-row">
                                <span>{translated(t.statuses, status) ?? status}</span>
                                <progress aria-hidden data-status={status} value={count} max={total || 1} />
                                <strong>{count.toLocaleString(locale)}</strong>
                            </Link>
                        );
                    })}
                </div>
            )}
        </section>
    );
}

function ActivityLog() {
    const { t, locale } = useLanguage();
    const { data, error } = useQuery("logs?limit=5", logs);
    return (
        <section className="panel">
            <header className="panel-title">
                <h2>
                    <Clock aria-hidden size={18} />
                    {t.activity}
                </h2>
                <Link to="logs" className="text-link">
                    {t.seeAll}
                    <ArrowUpRight size={15} aria-hidden />
                </Link>
            </header>
            <ReadError error={error} stale={!!data} />
            {!data && !error && <Loading />}
            {data && !data.items.length && <Empty icon={Clock} title={t.noLogs} hint={t.noLogsHint} />}
            {data?.items.map((log) => (
                <article className="activity" key={log.id}>
                    <Badge status={log.level} />
                    <div>
                        <span>{reason(t, log.code)}</span>
                        <time>{formatDate(log.createdAt, locale)}</time>
                    </div>
                </article>
            ))}
        </section>
    );
}

export function Overview({ system, disabled }: { system: System; disabled: boolean }) {
    return (
        <>
            <Statistics system={system} />
            {system.publication === "disabled" && <Publication system={system} />}
            {system.activeJobs > 0 && <ActiveJobs />}
            <Folders system={system} disabled={disabled} />
            <div className="columns">
                <Distribution system={system} />
                <ActivityLog />
            </div>
        </>
    );
}

export function Storage({ system, disabled }: { system: System; disabled: boolean }) {
    const { t, locale } = useLanguage();
    const original = system.originalBytes ?? (BigInt(system.bytes) + BigInt(system.changeBytes)).toString();

    return (
        <>
            <section className="panel storage">
                <Details
                    fields={[
                        [t.currentSize, formatBytes(system.bytes, locale)],
                        [t.originalSize, formatBytes(original, locale)],
                        [
                            t.difference,
                            <>
                                {formatBytes(system.changeBytes, locale)}{" "}
                                <small>({formatReduction(system.changeBytes, original, locale)})</small>
                            </>,
                        ],
                        [t.savedSpace, formatBytes(system.savedBytes, locale)],
                        [t.totalFiles, (system.counts.total ?? 0).toLocaleString(locale)],
                        [t.replacements, system.replacements.toLocaleString(locale)],
                        [t.adjacentSpace, formatBytes(system.adjacentBytes, locale)],
                        [t.retainedSpace, formatBytes(system.retainedBytes, locale)],
                    ]}
                />
                <p>{t.estimateHint}</p>
            </section>
            <Folders system={system} disabled={disabled} />
            <Distribution system={system} />
            <ConversionHistory />
        </>
    );
}
