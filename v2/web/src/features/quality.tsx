import type { Strings } from "@/locales/en";
import { useState } from "react";
import type { Profile, Quality, Attempt } from "@/api/contracts";
import { Details } from "@/components/ui";
import { reason, useLanguage, translated } from "@/hooks/language";

export function QualityInputs({
    controls,
    defaults,
    trial = false,
}: {
    controls: (keyof Quality)[];
    defaults?: Quality;
    trial?: boolean;
}) {
    const { t } = useLanguage();
    if (!controls.length) return null;
    return (
        <>
            <small className="full">
                {trial ? (controls.includes("vaapiQp") ? t.quality.trialHelp : t.quality.once) : t.quality.help}
            </small>
            {controls.map((key) => (
                <label key={key}>
                    {t.quality.controls[key]}
                    <input
                        type="number"
                        name={key}
                        min={key === "x264Crf" || key === "x265Crf" ? 0 : 1}
                        max={51}
                        step={1}
                        placeholder={trial ? t.quality.inherit : t.quality.default}
                        defaultValue={defaults?.[key]}
                    />
                </label>
            ))}
        </>
    );
}

export function QualitySummary({ profile }: { profile: Profile }) {
    const { t, locale } = useLanguage();
    return (
        <>
            {Object.entries(profile.acceleration?.quality ?? {}).map(([key, value]) => (
                <span key={key}>
                    {translated(t.quality.controls, key) ?? key} {value}
                </span>
            ))}
            {!!profile.rules?.minSavingsPercent && (
                <span>
                    {t.quality.savings} ≥{" "}
                    {(profile.rules.minSavingsPercent / 100).toLocaleString(locale, {
                        style: "percent",
                        maximumFractionDigits: 2,
                    })}
                </span>
            )}
            {profile.verification && (
                <span>
                    {t.quality.mean} ≥ {profile.verification.minSSIM.toLocaleString(locale)} · {t.quality.worst} ≥{" "}
                    {profile.verification.minSampleSSIM.toLocaleString(locale)}
                </span>
            )}
        </>
    );
}

export function Verification({ profile }: { profile: Profile }) {
    const { t } = useLanguage();
    const [enabled, setEnabled] = useState(!!profile.verification);
    return (
        <fieldset>
            <legend>{t.quality.verify}</legend>
            <div className="form-grid">
                <label className="check full">
                    <input
                        type="checkbox"
                        name="ssim"
                        checked={enabled}
                        onChange={(e) => setEnabled(e.target.checked)}
                    />
                    {t.quality.compare}
                </label>
                {enabled && (
                    <>
                        <label>
                            {t.quality.minMean}
                            <input
                                type="number"
                                name="minSSIM"
                                min={0}
                                max={1}
                                step="any"
                                required
                                defaultValue={profile.verification?.minSSIM ?? 0}
                            />
                        </label>
                        <label>
                            {t.quality.minWorst}
                            <input
                                type="number"
                                name="minSampleSSIM"
                                min={0}
                                max={1}
                                step="any"
                                required
                                defaultValue={profile.verification?.minSampleSSIM ?? 0}
                            />
                        </label>
                        <small className="full">{t.quality.thresholds}</small>
                    </>
                )}
            </div>
        </fieldset>
    );
}

export function encodingFields(t: Strings, item: Attempt): [string, string][] {
    const fields: [string, string][] = [[t.assigned, item.workerId || "—"]];
    if (item.encoder) fields.push([t.encoder, item.encoder]);
    if (item.backend)
        fields.push([
            t.backend,
            item.backend === "cpu" ? t.cpu : (translated(t.profile.backends, item.backend) ?? item.backend),
        ]);
    if (item.gpuId) fields.push([t.gpu, item.gpuId]);
    if (item.qualityControl && item.qualityValue != null) {
        const label =
            item.qualityControl === "global_quality" && item.backend === "qsv"
                ? t.quality.controls.qsvQuality
                : item.qualityControl.replaceAll("_", " ").toUpperCase();
        fields.push([t.quality.control, label + " " + item.qualityValue]);
    }
    return fields;
}

export function QualityResults({ attempt }: { attempt: Attempt }) {
    const { t, locale } = useLanguage();
    const report = attempt.verification;
    if (!report) return null;
    const score = (value: number) =>
        value.toLocaleString(locale, { minimumFractionDigits: 4, maximumFractionDigits: 6 });
    return (
        <>
            {!!report.samples?.length && (
                <>
                    <Details
                        fields={[
                            [t.quality.mean, score(report.meanSSIM)],
                            [t.quality.worst, score(report.worstSSIM)],
                        ]}
                    />
                    <details>
                        <summary>
                            {t.quality.samples} · {report.samples.length}
                        </summary>
                        {report.samples.map((sample, i) => (
                            <p key={i}>
                                {sample.streamIndex != null && t.streamType.video + " #" + sample.streamIndex + " · "}
                                {(sample.timeMs / 1000).toLocaleString(locale, {
                                    style: "unit",
                                    unit: "second",
                                })}{" "}
                                · {sample.frames} {t.quality.frames} · {score(sample.ssim)}
                            </p>
                        ))}
                        <small>{t.quality.limitations}</small>
                    </details>
                </>
            )}
            {report.reason && report.reason !== attempt.reason && <p>{reason(t, report.reason)}</p>}
        </>
    );
}
