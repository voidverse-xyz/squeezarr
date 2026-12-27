import { encodingFields, QualityResults } from "@/features/quality";
import { FileVideo } from "lucide-react";
import { results, type Conversion, type Result, type Attempt } from "@/api/contracts";
import { Collection } from "@/components/collection";
import { Badge, Details } from "@/components/ui";
import { reason, useLanguage } from "@/hooks/language";
import { changeBytes, resultStatus } from "@/lib/publication";
import { fileName, formatBytes, formatDate, formatReduction } from "@/lib/format";

export function ResultSummary({ item, attempt }: { item: Result; attempt?: Attempt }) {
    const { t, locale } = useLanguage();
    return (
        <>
            {item.path && <code>{item.path}</code>}
            <Details
                fields={[
                    ...(attempt ? encodingFields(t, attempt) : []),
                    [t.recorded, formatDate(item.recordedAt, locale)],
                    [t.sourceSize, formatBytes(item.originalBytes, locale)],
                    [t.outputSize, formatBytes(item.outputBytes, locale)],
                    [t.difference, BigInt(item.outputBytes) > 0n ? formatBytes(changeBytes(item), locale) : "—"],
                    [
                        t.quality.savings,
                        BigInt(item.outputBytes) > 0n
                            ? formatReduction(changeBytes(item), item.originalBytes, locale)
                            : "—",
                    ],
                ]}
            />
            {attempt && <QualityResults attempt={attempt} />}
            {item.status === "replaced" && !item.reversedAt && !item.expiresAt && <p>{t.quality.noBackup}</p>}
            {item.reason && <p>{reason(t, item.reason)}</p>}
            {!!item.removedAt && (
                <p>
                    {t.statuses.removed} · {formatDate(item.removedAt, locale)}
                </p>
            )}
            {item.reversedAt ? (
                <p>
                    {t.restoredAt} · {formatDate(item.reversedAt, locale)}
                </p>
            ) : (
                item.expiresAt > 0 && (
                    <p>
                        {t.quality.backup} · {t.expiry} · {formatDate(item.expiresAt, locale)}
                    </p>
                )
            )}
        </>
    );
}

export function ConversionHistory() {
    const { t, locale } = useLanguage();

    return (
        <Collection<Conversion>
            path="results"
            schema={results}
            statuses={["transcoded", "replaced", "rejected", "failed"]}
            searchLabel={t.searchResults}
            empty={{ icon: FileVideo, title: t.noResults, hint: t.noResultsHint }}
            describe={(item) => fileName(item.sourcePath)}
            columns={[
                {
                    label: t.source,
                    className: "name",
                    render: (item) => (
                        <div className="record-name">
                            <FileVideo aria-hidden size={18} />
                            <div>
                                <strong title={item.sourcePath}>{fileName(item.sourcePath)}</strong>
                                <span>
                                    {item.rootId} · {formatDate(item.recordedAt, locale)}
                                </span>
                            </div>
                        </div>
                    ),
                },
                { label: t.profileName, render: (item) => item.profileId },
                { label: t.outputSize, render: (item) => formatBytes(item.outputBytes, locale) },
                {
                    label: t.difference,
                    render: (item) => (BigInt(item.outputBytes) > 0n ? formatBytes(changeBytes(item), locale) : "—"),
                },
                { label: t.status, render: (item) => <Badge status={resultStatus(item)} /> },
            ]}
            details={(item) => (
                <div className="detail-body">
                    <code>{item.sourcePath}</code>
                    <Details
                        fields={[
                            [t.identifier, item.fileId],
                            [t.resultId, item.id],
                        ]}
                    />
                    <ResultSummary item={item} />
                </div>
            )}
        />
    );
}
