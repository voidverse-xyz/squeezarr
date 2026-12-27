import { useState } from "react";
import { accelerationMode, backend, outputCodec, type Profile, type Worker } from "@/api/contracts";
import { useLanguage } from "@/hooks/language";
import { QualityInputs, QualitySummary } from "@/features/quality";
import { qualityKeys } from "@/lib/quality";
import { deviceChoices } from "@/lib/profiles";

export function EncodingSummary({ profile }: { profile: Profile }) {
    const { t } = useLanguage();
    const target = profile.acceleration;
    if (!target) return <code>{profile.flags}</code>;
    const p = t.profile;
    return (
        <div className="metadata">
            <span>
                {p.codecs[target.codec]} · {p.bits[target.bitDepth]}
            </span>
            <span>{p.accelerationModes[target.mode]}</span>
            {target.backend && <span>{p.backends[target.backend]}</span>}
            <QualitySummary profile={profile} />
            {target.deviceId && (
                <span>
                    {target.workerId} · {target.deviceId}
                </span>
            )}
        </div>
    );
}

export function Encoding({ profile, workers }: { profile: Profile; workers: Worker[] }) {
    const { t } = useLanguage();
    const p = t.profile;
    const target = profile.acceleration;
    const [mode, setMode] = useState<string>(target?.mode ?? "custom");
    const [codec, setCodec] = useState<string>(target?.codec ?? "hevc");
    const [depth, setDepth] = useState<number>(target?.bitDepth ?? 10);
    const [selectedBackend, setBackend] = useState<string>(target?.backend ?? "vaapi");
    const [device, setDevice] = useState(target?.deviceId ? target.workerId + "/" + target.deviceId : "");
    const custom = mode === "custom";
    const devices = deviceChoices(workers, codec, depth);
    const missingDevice = device && !devices.some((option) => option.value === device);

    function changeCodec(next: string) {
        setCodec(next);
        setDevice("");
        if (next === "h264" && depth === 10) setDepth(0);
        if (next === "vp9" && selectedBackend === "nvenc") setBackend("");
    }

    return (
        <fieldset>
            <legend>{p.encode}</legend>
            <div className="form-grid">
                <label className="full">
                    {p.acceleration}
                    <select name="acceleration" value={mode} onChange={(event) => setMode(event.target.value)}>
                        <option value="custom">{p.customFlags}</option>
                        {accelerationMode.options.map((key) => (
                            <option key={key} value={key}>
                                {p.accelerationModes[key]}
                            </option>
                        ))}
                    </select>
                    {!custom && (
                        <small>
                            {mode === "auto"
                                ? p.autoHelp
                                : mode === "cpu"
                                  ? p.cpuHelp
                                  : mode === "preferred"
                                    ? p.preferredHelp
                                    : p.gpuHelp}
                        </small>
                    )}
                </label>
                <label className="full" hidden={!custom}>
                    {p.flags}
                    <textarea
                        name="flags"
                        defaultValue={profile.flags}
                        rows={3}
                        maxLength={1000}
                        required
                        disabled={!custom}
                        spellCheck={false}
                    />
                    <small>{p.flagsHelp}</small>
                </label>
                <label className="full" hidden={!custom}>
                    {p.fallbackFlags}
                    <textarea
                        name="fallbackFlags"
                        defaultValue={profile.fallbackFlags}
                        rows={2}
                        maxLength={1000}
                        disabled={!custom}
                        spellCheck={false}
                    />
                    <small>{p.fallbackHelp}</small>
                </label>
                {!custom && (
                    <>
                        <label>
                            {t.codec}
                            <select name="codec" value={codec} onChange={(event) => changeCodec(event.target.value)}>
                                {outputCodec.options.map((key) => (
                                    <option key={key} value={key}>
                                        {p.codecs[key]}
                                    </option>
                                ))}
                            </select>
                        </label>
                        <label>
                            {t.depth}
                            <select
                                required
                                name="bitDepth"
                                value={depth || ""}
                                onChange={(event) => {
                                    setDepth(Number(event.target.value));
                                    setDevice("");
                                }}
                            >
                                <option value="" disabled>
                                    {p.chooseDepth}
                                </option>
                                <option value="8">{p.bits[8]}</option>
                                <option value="10" disabled={codec === "h264"}>
                                    {p.bits[10]}
                                </option>
                            </select>
                        </label>
                        {mode === "backend" && (
                            <label className="full">
                                {t.backend}
                                <select
                                    required
                                    name="backend"
                                    value={selectedBackend}
                                    onChange={(event) => setBackend(event.target.value)}
                                >
                                    <option value="" disabled>
                                        {p.chooseBackend}
                                    </option>
                                    {backend.options.map((key) => (
                                        <option key={key} value={key} disabled={codec === "vp9" && key === "nvenc"}>
                                            {p.backends[key]}
                                        </option>
                                    ))}
                                </select>
                            </label>
                        )}
                        {mode === "device" && (
                            <label className="full">
                                {p.workerDevice}
                                <select
                                    required
                                    name="device"
                                    value={device}
                                    onChange={(event) => setDevice(event.target.value)}
                                >
                                    <option value="" disabled>
                                        {p.chooseDevice}
                                    </option>
                                    {missingDevice && (
                                        <option value={device}>
                                            {device} · {t.statuses.unavailable}
                                        </option>
                                    )}
                                    {devices.map((option) => (
                                        <option key={option.value} value={option.value}>
                                            {option.label}
                                        </option>
                                    ))}
                                </select>
                                {(!devices.length || missingDevice) && <small className="excluded">{p.noDevice}</small>}
                            </label>
                        )}
                        <p className="full">{t.quality.preserve}</p>
                        {codec === "hevc" && <small className="full">{t.quality.compatibility}</small>}
                        <QualityInputs
                            controls={qualityKeys(mode, codec, selectedBackend)}
                            defaults={target?.quality}
                        />
                    </>
                )}
            </div>
        </fieldset>
    );
}
