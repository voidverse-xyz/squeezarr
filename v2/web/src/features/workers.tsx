import { Cpu, Server } from "lucide-react";
import type { System, Worker } from "@/api/contracts";
import { Badge, Details, Empty } from "@/components/ui";
import { DeviceCard, EncoderFormats } from "@/features/devices";
import { ActiveJobs } from "@/features/activity";
import { useLanguage } from "@/hooks/language";
import { useMonitor } from "@/hooks/monitor";
import { formatBytes, formatDate, formatDuration } from "@/lib/format";

function Metrics({ worker }: { worker: Worker }) {
    const { t, locale } = useLanguage();
    const bytes = (value?: string | null) => (value === "0" ? "—" : formatBytes(value, locale));
    const percent = (value: number) =>
        (value / 100).toLocaleString(locale, { style: "percent", maximumFractionDigits: 1 });
    const platform = [worker.platform, worker.architecture].filter(Boolean).join(" / ");
    // A multithreaded process can use more than 100% CPU.
    const capacity = (worker.cores || 1) * 100;
    return (
        <>
            {worker.cpuPercent != null && worker.cpuPercent > 0 && (
                <div className="cpu">
                    <Cpu aria-hidden size={16} />
                    {t.cpu}
                    <progress aria-hidden max={Math.max(capacity, worker.cpuPercent)} value={worker.cpuPercent} />
                    {percent(worker.cpuPercent)}
                    <small>{t.cpuScale}</small>
                </div>
            )}
            <Details
                fields={[
                    [t.identifier, worker.id],
                    [t.version, worker.version || "—"],
                    [t.host, worker.hostname || "—"],
                    [t.platform, platform || "—"],
                    [t.lastSeen, formatDate(worker.lastSeen, locale)],
                    [t.connectionAge, worker.connectedAt ? formatDuration(Date.now() - worker.connectedAt) : "—"],
                    [t.runtime, worker.uptimeSeconds ? formatDuration(worker.uptimeSeconds * 1000) : "—"],
                    [t.slots, worker.slots ? (worker.busy ?? 0) + " / " + worker.slots : "—"],
                    [t.cores, worker.cores || "—"],
                    [t.load, worker.load?.toLocaleString(locale, { maximumFractionDigits: 2 }) ?? "—"],
                    [t.memory, bytes(worker.memoryBytes)],
                    [t.memoryLimit, bytes(worker.memoryLimitBytes)],
                    [t.scratchSpace, bytes(worker.availableBytes)],
                ]}
            />
            {worker.scratchRecovery && worker.recoveredScratch != null && (
                <p>
                    {t.recoveredScratch} · {worker.recoveredScratch.toLocaleString(locale)}
                </p>
            )}
            {!!worker.unresolvedScratch && (
                <div className="banner caution" role="alert">
                    {t.unresolvedScratch} · {worker.unresolvedScratch.toLocaleString(locale)}
                </div>
            )}
        </>
    );
}

function WorkerCard({ worker, disabled }: { worker: Worker; disabled: boolean }) {
    const { t } = useLanguage();
    const { client, run, pending } = useMonitor();
    function toggle() {
        const path = "workers/" + encodeURIComponent(worker.id) + "/pause";
        void run(() => client.write(path, { method: "PUT", body: { paused: !worker.paused } }), t.workerSuccess);
    }

    return (
        <section className="panel worker">
            <header className="panel-title">
                <h2>
                    <Server aria-hidden size={18} />
                    {worker.name}
                </h2>
                <Badge status={worker.status} />
            </header>
            <div className="worker-body">
                <Metrics worker={worker} />
                {worker.capabilities && (
                    <div className="capabilities">
                        <h3>{t.capabilities}</h3>
                        {worker.status === "unavailable" && <p>{t.preflightFailed}</p>}
                        {worker.capabilities.hardwareStatus === "device_access_blocked" && <p>{t.hardwareBlocked}</p>}
                        {worker.capabilities.hardwareStatus === "unavailable" && <p>{t.hardwareFailed}</p>}
                        <Details
                            fields={[
                                [t.encoders, worker.capabilities.encoders?.join(", ") || "—"],
                                [t.ffmpeg, worker.capabilities.ffmpegVersion || "—"],
                                [t.ffprobe, worker.capabilities.ffprobeVersion || "—"],
                                [t.landlock, worker.capabilities.landlockAbi || "—"],
                            ]}
                        />
                        {!!worker.capabilities.software?.length && (
                            <details>
                                <summary>{t.softwareFormats}</summary>
                                <EncoderFormats formats={worker.capabilities.software} />
                            </details>
                        )}
                    </div>
                )}
                {worker.capabilities?.devices?.map((device) => (
                    <DeviceCard key={device.id} worker={worker} device={device} />
                ))}
                <div className="actions">
                    {worker.paused && <Badge status="paused" />}
                    <button className="button small" disabled={disabled || pending} onClick={toggle}>
                        {worker.paused ? t.workerResume : t.workerPause}
                    </button>
                </div>
            </div>
        </section>
    );
}

export function Workers({ system, disabled }: { system: System; disabled: boolean }) {
    const { t } = useLanguage();
    if (!system.workers.length)
        return (
            <section className="panel">
                <Empty icon={Server} title={t.noWorkers} hint={t.noWorkersHint} />
            </section>
        );

    return (
        <>
            {system.workers.some((worker) => worker.status === "busy" || (worker.busy ?? 0) > 0) && <ActiveJobs />}
            <div className="workers">
                {system.workers.map((worker) => (
                    <WorkerCard key={worker.id} worker={worker} disabled={disabled} />
                ))}
            </div>
        </>
    );
}
