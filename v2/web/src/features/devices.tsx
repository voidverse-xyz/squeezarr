import type { Device, EncoderFormat, Worker } from "@/api/contracts";
import { Details } from "@/components/ui";
import { translated, useLanguage } from "@/hooks/language";
import { formatBytes } from "@/lib/format";

function useDeviceFailure() {
    const { t } = useLanguage();
    return (code: string) => {
        const [encoder, bits] = code.split(":");
        if (bits === "8" || bits === "10") return encoder + " · " + t.profile.bits[bits];
        return translated(t.gpuReasons, code) ?? code;
    };
}

export function EncoderFormats({ formats }: { formats: EncoderFormat[] }) {
    const { t } = useLanguage();
    const groups = new Map<string, EncoderFormat[]>();
    for (const format of formats) {
        const current = groups.get(format.encoder) ?? [];
        groups.set(format.encoder, [...current, format]);
    }
    return (
        <div className="encoder-formats">
            {[...groups].map(([name, options]) => (
                <details key={name}>
                    <summary>
                        <code>{name}</code>
                        <span>{[...new Set(options.map((item) => t.profile.bits[item.bitDepth]))].join(" · ")}</span>
                    </summary>
                    {options.map(({ bitDepth, pixelFormat, profile }) => (
                        <div key={[bitDepth, pixelFormat, profile].join("/")}>
                            {[t.profile.bits[bitDepth], profile, pixelFormat].filter(Boolean).join(" · ")}
                        </div>
                    ))}
                </details>
            ))}
        </div>
    );
}

export function DeviceCard({ worker, device }: { worker: Worker; device: Device }) {
    const { t, locale } = useLanguage();
    const describeFailure = useDeviceFailure();
    const sample = worker.telemetry?.find((entry) => entry.id === device.id);
    const sessions = worker.sessions?.[device.id];
    const percent = (value?: number | null) =>
        value == null ? "—" : (value / 100).toLocaleString(locale, { style: "percent", maximumFractionDigits: 1 });
    const backends = new Set(
        device.formats?.map((item) => translated(t.profile.backends, item.backend) ?? item.backend),
    );

    return (
        <section className="gpu-device">
            <h3>{[device.vendor, device.model].filter(Boolean).join(" ") || t.gpu}</h3>
            <Details
                fields={[
                    [t.identifier, device.id],
                    [t.driver, device.driver || "—"],
                    [t.backend, [...backends].join(", ") || t.statuses.unavailable],
                    [t.sessions, (sessions ?? "—") + " / " + device.limit],
                    [t.gpuLoad, percent(sample?.gpuPercent)],
                    [t.videoLoad, percent(sample?.videoPercent)],
                    [
                        t.graphicsMemory,
                        formatBytes(sample?.memoryBytes, locale) +
                            " / " +
                            formatBytes(sample?.memoryLimitBytes, locale),
                    ],
                ]}
            />
            {!!device.formats?.length && <EncoderFormats formats={device.formats} />}
            {!!device.errors?.length && (
                <details className="gpu-errors" open={!device.formats?.length}>
                    <summary>
                        {t.gpuErrors} · {device.errors.length}
                    </summary>
                    {device.errors.map((code) => (
                        <div key={code}>{describeFailure(code)}</div>
                    ))}
                </details>
            )}
        </section>
    );
}
