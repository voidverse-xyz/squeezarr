import { useState, type FormEvent } from "react";
import { FlaskConical } from "lucide-react";
import { replacement, type System, type FileDetails, type Settings } from "@/api/contracts";
import { Dialog, Notice } from "@/components/ui";
import { useLanguage } from "@/hooks/language";
import { useMonitor } from "@/hooks/monitor";
import { canTest, testTargets, testRequest } from "@/lib/filetest";
import { EncodingSummary } from "@/features/encoding";
import { QualityInputs } from "@/features/quality";

interface Props {
    details: FileDetails;
    system: System;
    settings: Settings;
    disabled: boolean;
}

export function FileTest({ details, system, settings, disabled }: Props) {
    const { t } = useLanguage();
    const { pending, run, client, dismiss } = useMonitor();
    const [open, setOpen] = useState(false);
    const [profileId, setProfile] = useState("");
    const [targetId, setTarget] = useState("");
    const [error, setError] = useState("");
    const profiles = [
        ...settings.transcodeSettings.map((profile) => ({ profile, template: false })),
        ...(settings.templates ?? []).map((profile) => ({ profile, template: true })),
    ].map((entry) => ({ ...entry, key: (entry.template ? "template/" : "profile/") + entry.profile.id }));
    const selected = profiles.find((entry) => entry.key === profileId);
    const targets = selected ? testTargets(system, selected.profile) : [];
    const target = targets.find((entry) => entry.workerId + "/" + entry.deviceId === targetId);
    const allowed = canTest(system, details);
    const blocked = disabled || pending || !allowed;
    async function submit(e: FormEvent<HTMLFormElement>) {
        e.preventDefault();
        if (blocked || !selected || !target) return;
        setError("");
        let request;
        try {
            request = testRequest(
                system,
                details,
                selected.profile,
                selected.template,
                targetId,
                new FormData(e.currentTarget),
            );
        } catch {
            setError(t.errors.invalid_quality);
            return;
        }
        if (!request) return;
        const path = "files/" + encodeURIComponent(details.file.id) + "/test";
        const ok = await run(
            () => client.request(path, replacement, { ...request, method: "POST" }),
            t.errors.test_requested,
        );
        if (ok) setOpen(false);
    }
    return (
        <div>
            <button
                className="button small"
                type="button"
                disabled={blocked}
                onClick={() => {
                    dismiss();
                    setError("");
                    setOpen(true);
                }}
            >
                <FlaskConical aria-hidden size={14} />
                {t.quality.test}
            </button>
            {!allowed && <p>{t.quality.requirements}</p>}
            {open && (
                <Dialog className="profile-dialog" title={t.quality.test} onClose={() => setOpen(false)}>
                    <form onSubmit={submit}>
                        <div className="dialog-body">
                            <code>{details.file.path}</code>
                            <p>{t.quality.testHelp}</p>
                            <label>
                                {t.profileName}
                                <select
                                    required
                                    value={profileId}
                                    onChange={(event) => {
                                        setProfile(event.target.value);
                                        setTarget("");
                                    }}
                                >
                                    <option value="" disabled>
                                        {t.quality.selectProfile}
                                    </option>
                                    {profiles.map((entry) => (
                                        <option key={entry.key} value={entry.key}>
                                            {entry.template ? t.profile.template + " · " : ""}
                                            {entry.profile.name}
                                        </option>
                                    ))}
                                </select>
                            </label>
                            {selected && (
                                <>
                                    <EncodingSummary profile={selected.profile} />
                                    <label>
                                        {t.quality.target}
                                        <select
                                            required
                                            value={target ? targetId : ""}
                                            onChange={(event) => setTarget(event.target.value)}
                                        >
                                            <option value="" disabled>
                                                {t.quality.selectTarget}
                                            </option>
                                            {targets.map((entry) => {
                                                const id = entry.workerId + "/" + entry.deviceId;
                                                return (
                                                    <option key={id} value={id}>
                                                        {entry.label}
                                                        {entry.deviceId ? "" : " · " + t.cpu}
                                                    </option>
                                                );
                                            })}
                                        </select>
                                    </label>
                                    {!targets.length && <p>{t.quality.noTarget}</p>}
                                    {!!target?.controls.length && (
                                        <div className="form-grid" key={profileId + "/" + targetId}>
                                            <strong className="full">{t.quality.control}</strong>
                                            <QualityInputs
                                                trial
                                                controls={target.controls}
                                                defaults={selected.profile.acceleration?.quality}
                                            />
                                        </div>
                                    )}
                                </>
                            )}
                            {!allowed && <p>{t.quality.requirements}</p>}
                            {error && <p role="alert">{error}</p>}
                            <Notice />
                        </div>
                        <footer className="dialog-actions">
                            <button type="button" className="button" onClick={() => setOpen(false)}>
                                {t.cancel}
                            </button>
                            <button className="button primary" disabled={blocked || !target}>
                                {t.quality.run}
                            </button>
                        </footer>
                    </form>
                </Dialog>
            )}
        </div>
    );
}
