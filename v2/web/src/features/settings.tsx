import { useState, type FormEvent } from "react";
import { ArrowUpRight, LockKeyhole, Save, Scan } from "lucide-react";
import { Link } from "@/hooks/navigation";
import { useLanguage } from "@/hooks/language";
import { useMonitor, useQuery } from "@/hooks/monitor";
import { settings, type Settings, type System } from "@/api/contracts";
import { Publication } from "@/features/publication";
import { LanguagePicker, Loading, ReadError } from "@/components/ui";
import { Profiles } from "@/features/profiles";

interface SettingsProps {
    system: System;
    profiles: boolean;
    disabled: boolean;
    passwordless: boolean;
}

export interface FormProps {
    config: Settings;
    disabled: boolean;
    save: (settings: Settings) => Promise<boolean>;
}

export function SettingsPage({ profiles, disabled, passwordless, system }: SettingsProps) {
    const { data, error, stale } = useQuery("settings", settings);
    const { client, run, pending } = useMonitor();
    const { t } = useLanguage();

    function save(settings: Settings) {
        const { templates: _templates, ...body } = settings;
        return run(() => client.write("settings", { method: "PUT", body, revision: body.revision }), t.saved);
    }

    if (!data && !error) return <Loading />;
    const staleSettings = disabled || pending || stale;
    const blocked = staleSettings || system.reviewOnly;
    return (
        <>
            <ReadError error={error} stale={!!data} />
            <Publication
                system={system}
                overwrite={data?.transcodeSettings.some(
                    (profile) => profile.enabled && profile.outputMode === "overwrite",
                )}
            />
            {profiles && data && (
                <Profiles
                    config={data}
                    system={system}
                    disabled={blocked}
                    previewDisabled={staleSettings}
                    save={save}
                />
            )}
            {!profiles && (
                <>
                    <section className="panel">
                        <header className="panel-title">
                            <h2>
                                <LockKeyhole size={18} aria-hidden />
                                {t.general}
                            </h2>
                            <Link to="profiles" className="text-link">
                                {t.pages.profiles}
                                <ArrowUpRight size={15} aria-hidden />
                            </Link>
                        </header>
                        <div className="settings-row">
                            <h3>{t.language}</h3>
                            <LanguagePicker />
                        </div>
                        <div className="settings-row">
                            <div>
                                <h3>{t.access}</h3>
                                {passwordless && !system.reviewOnly && <p>{t.passwordlessWarning}</p>}
                            </div>
                            <span>{passwordless ? t.passwordless : t.passwordProtected}</span>
                        </div>
                    </section>
                    {data && <Discovery config={data} disabled={blocked} save={save} readOnly={system.reviewOnly} />}
                </>
            )}
        </>
    );
}

function Discovery({ config, disabled, save, readOnly }: FormProps & { readOnly: boolean }) {
    const { t } = useLanguage();
    const [draft, setDraft] = useState<{ revision: number; interval: string; extensions: string }>();
    const current = draft ?? {
        revision: config.revision,
        interval: String(config.autoScanIntervalMinutes),
        extensions: config.videoExtensions.join(", "),
    };
    const conflict = current.revision !== config.revision;
    const extensions = current.extensions
        .split(",")
        .map((extension) => extension.trim().replace(/^\./, "").toLowerCase());

    async function submit(event: FormEvent) {
        event.preventDefault();
        if (conflict || !draft || disabled || extensions.includes("")) return;
        const succeeded = await save({
            ...config,
            autoScanIntervalMinutes: Number(current.interval),
            videoExtensions: [...new Set(extensions)],
        });
        if (succeeded) setDraft(undefined);
    }

    return (
        <section className="panel">
            <header className="panel-title">
                <h2>
                    <Scan size={18} aria-hidden />
                    {t.scanOptions}
                </h2>
            </header>
            <form onSubmit={submit}>
                <div className="form-grid settings-grid">
                    <label>
                        {t.extensions}
                        <input
                            type="text"
                            readOnly={readOnly}
                            value={current.extensions}
                            required
                            maxLength={1000}
                            onChange={(event) => setDraft({ ...current, extensions: event.target.value })}
                        />
                        <small>{t.extensionsHelp}</small>
                    </label>
                    <label>
                        {t.interval}
                        <input
                            type="number"
                            readOnly={readOnly}
                            value={current.interval}
                            min={0}
                            max={1440}
                            required
                            onChange={(event) => setDraft({ ...current, interval: event.target.value })}
                        />
                        <small>{t.intervalHelp}</small>
                    </label>
                </div>
                {conflict && (
                    <div className="banner caution" role="alert">
                        {t.newVersion}
                    </div>
                )}
                <footer className="dialog-actions">
                    {draft && (
                        <button type="button" className="button" onClick={() => setDraft(undefined)}>
                            {conflict ? t.refresh : t.cancel}
                        </button>
                    )}
                    <button
                        className="button primary"
                        disabled={!draft || disabled || conflict || extensions.includes("")}
                    >
                        <Save aria-hidden size={16} />
                        {t.save}
                    </button>
                </footer>
            </form>
        </section>
    );
}
