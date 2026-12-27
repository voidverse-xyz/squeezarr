import type { Attempt, Decision, Facts, FileDetails, Profile } from "@/api/contracts";
import { Badge, Details } from "@/components/ui";
import { reason, translated, useLanguage } from "@/hooks/language";
import { formatColor, formatDate, formatElapsed } from "@/lib/format";

export function MatchOutcome({ matched, reasons }: Pick<Decision, "matched" | "reasons">) {
    const { t } = useLanguage();
    if (matched) return <span className="ready">{t.profile.matched}</span>;
    const labels = (reasons ?? []).map((code) => translated(t.profile.reasons, code) ?? reason(t, code));
    return <span className="excluded">{[t.profile.skipped, ...labels].join(" · ")}</span>;
}

function Streams({ facts }: { facts: Facts }) {
    const { t, locale } = useLanguage();
    return (
        <details className="history">
            <summary>
                {t.streams} · {facts.streams.length.toLocaleString(locale)}
            </summary>
            <div className="history-row">
                <Details
                    fields={[
                        [t.container, facts.container || t.unknown],
                        [
                            t.bitrate,
                            facts.bitrate
                                ? (facts.bitrate / 1000).toLocaleString(locale, { maximumFractionDigits: 1 }) + " kb/s"
                                : t.unknown,
                        ],
                        [t.depth, facts.bitDepth || t.unknown],
                    ]}
                />
            </div>
            {facts.streams.map((stream, index) => (
                <article className="history-row" key={index}>
                    <div className="history-title">
                        <h3>
                            {translated(t.streamType, stream.type) ?? (stream.type || t.unknown)} ·{" "}
                            {stream.codec.toUpperCase() || t.unknown}
                        </h3>
                        <span>
                            {t.language} · {stream.language || t.unknown}
                        </span>
                    </div>
                    {stream.type === "video" && (
                        <Details
                            fields={[
                                [t.depth, stream.bitDepth || t.unknown],
                                [t.color, formatColor(stream.color, t)],
                                [t.transfer, stream.transfer || t.unknown],
                            ]}
                        />
                    )}
                </article>
            ))}
        </details>
    );
}

export function AttemptRows({ items, showJob = false }: { items: Attempt[]; showJob?: boolean }) {
    const { t, locale } = useLanguage();
    return items.map((item) => (
        <article className="history-row" key={item.id}>
            <div className="history-title">
                <Badge status={item.outcome || (item.finishedAt ? "unknown" : "running")} />
                {item.fallback && <span>{t.fallback}</span>}
                <code>{item.id}</code>
            </div>
            <Details
                fields={[
                    ...(showJob ? [[t.job, item.jobId] as [string, string]] : []),
                    [t.assigned, item.workerId || "—"],
                    ...(item.encoder ? [[t.encoder, item.encoder] as [string, string]] : []),
                    ...(item.backend
                        ? [
                              [
                                  t.backend,
                                  item.backend === "cpu"
                                      ? t.cpu
                                      : (translated(t.profile.backends, item.backend) ?? item.backend),
                              ] as [string, string],
                          ]
                        : []),
                    ...(item.gpuId ? [[t.gpu, item.gpuId] as [string, string]] : []),
                    [t.started, formatDate(item.startedAt, locale)],
                    [t.finished, formatDate(item.finishedAt, locale)],
                    [t.elapsed, formatElapsed(item.startedAt, item.finishedAt)],
                ]}
            />
            {item.reason && <p>{reason(t, item.reason)}</p>}
        </article>
    ));
}

export function Metadata({ data, profiles }: { data: FileDetails; profiles?: Profile[] }) {
    const { t, locale } = useLanguage();
    const names = new Map(profiles?.map((profile) => [profile.id, profile.name]));
    return (
        <>
            {data.facts && <Streams facts={data.facts} />}
            {!!data.decisions?.length && (
                <details className="history">
                    <summary>
                        {t.decisions} · {data.decisions.length.toLocaleString(locale)}
                    </summary>
                    {data.decisions.map((item) => (
                        <div className="history-row" key={item.profileId}>
                            <h3 title={item.profileId}>{names.get(item.profileId) ?? item.profileId}</h3>
                            <MatchOutcome {...item} />
                        </div>
                    ))}
                </details>
            )}
            {!!data.attempts?.length && (
                <details className="history">
                    <summary>
                        {t.recentAttempts} · {data.attempts.length.toLocaleString(locale)}
                    </summary>
                    <AttemptRows items={data.attempts} showJob />
                </details>
            )}
        </>
    );
}
