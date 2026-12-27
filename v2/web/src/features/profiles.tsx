import { MatchOutcome } from "@/features/metadata";
import { Eye, Plus, Copy, Pencil, Power, Trash2, Clapperboard } from "lucide-react";
import { useMonitor } from "@/hooks/monitor";
import { createProfile } from "@/lib/profiles";
import { useEffect, useState } from "react";
import type { FormProps } from "@/features/settings";
import { EncodingSummary } from "@/features/encoding";
import { ProfileForm } from "@/features/profileform";
import { Publication } from "@/features/publication";
import { translated, useLanguage } from "@/hooks/language";
import { preview, type Profile, type Preview, type System } from "@/api/contracts";
import { Badge, Confirm, Dialog, Empty, Loading } from "@/components/ui";

function PreviewDialog({ profile, onClose }: { profile: Profile; onClose: () => void }) {
    const { t, locale } = useLanguage();
    const { client } = useMonitor();
    const p = t.profile;
    const [cursors, setCursors] = useState<string[]>([]);
    const [matches, setMatches] = useState<Preview>();
    const [error, setError] = useState<string>();
    const expired = cursors.length > 0 && error === "invalid_request";

    useEffect(() => {
        const controller = new AbortController();
        const signal = controller.signal;
        async function load() {
            try {
                const body = { profile: { ...profile, enabled: true }, limit: 50, cursor: cursors.at(-1) };
                const results = await client.request("profiles/preview", preview, { method: "POST", body, signal });
                if (!signal.aborted) setMatches(results);
            } catch (error) {
                if (!signal.aborted) setError(error instanceof Error ? error.message : "unexpected");
            }
        }
        void load();
        return () => controller.abort();
    }, [client, profile, cursors]);

    function page(next: string[]) {
        setMatches(undefined);
        setError(undefined);
        setCursors(next);
    }

    return (
        <Dialog title={p.previewTitle} className="profile-dialog" onClose={onClose}>
            <div className="dialog-body">
                <h3>{profile.name}</h3>
                <div className="metadata">
                    {profile.fileExtensions.length > 0 && (
                        <span>{profile.fileExtensions.join(", ").toUpperCase()}</span>
                    )}
                    {profile.requireSdrH264 && <span>{p.strict}</span>}
                    {profile.matchPattern && (
                        <span>
                            {p.path} · <code>{profile.matchPattern}</code>
                        </span>
                    )}
                </div>
                <EncodingSummary profile={profile} />
                <p>{p.previewHint}</p>
                {error && (
                    <div role="alert" className="banner danger">
                        {expired ? p.previewExpired : (translated(t.errors, error) ?? t.errors.unexpected)}
                        <button
                            type="button"
                            className="button small"
                            onClick={() => page(expired ? [] : [...cursors])}
                        >
                            {expired ? p.restartPreview : t.retry}
                        </button>
                    </div>
                )}
                {!matches && !error && <Loading />}
                {matches && (
                    <>
                        <strong>
                            {p.matched} · {matches.matched.toLocaleString(locale)} {t.of}{" "}
                            {matches.total.toLocaleString(locale)}
                        </strong>
                        {!matches.items.length && (
                            <Empty icon={Clapperboard} title={p.previewNone} hint={t.noFilesHint} />
                        )}
                        {matches.items.map((match) => (
                            <div className="preview-row" key={match.id}>
                                <code>{match.path}</code>
                                <MatchOutcome {...match} />
                            </div>
                        ))}
                    </>
                )}
            </div>
            {!expired && (!!cursors.length || matches?.nextCursor) && (
                <footer className="dialog-actions">
                    <button className="button" disabled={!cursors.length} onClick={() => page(cursors.slice(0, -1))}>
                        {t.previous}
                    </button>
                    <button
                        className="button"
                        disabled={!matches?.nextCursor}
                        onClick={() => matches?.nextCursor && page([...cursors, matches.nextCursor])}
                    >
                        {t.next}
                    </button>
                </footer>
            )}
        </Dialog>
    );
}

interface Intent {
    revision: number;
    mode: "create" | "edit" | "delete" | "toggle";
    profile: Profile;
}

export function Profiles({
    config,
    system,
    disabled,
    save,
    previewDisabled,
}: FormProps & { system: System; previewDisabled: boolean }) {
    const { t } = useLanguage();
    const { dismiss } = useMonitor();
    const p = t.profile;
    const [intent, setIntent] = useState<Intent>();
    const [draft, setDraft] = useState<Profile>();
    const conflict = !!intent && intent.revision !== config.revision;
    const entries = config.transcodeSettings;
    const sorted = [...entries].sort((a, b) => a.priority - b.priority || a.createdAt - b.createdAt);

    function start(mode: Intent["mode"], profile: Profile) {
        dismiss();
        setIntent({ mode, profile, revision: config.revision });
    }

    async function apply(profile: Profile, mode: Intent["mode"]) {
        if (disabled || conflict) return;
        let next: Profile[];
        if (mode === "create") next = [...entries, profile];
        else if (mode === "delete") next = entries.filter((entry) => entry.id !== profile.id);
        else next = entries.map((entry) => (entry.id === profile.id ? profile : entry));

        const ok = await save({ ...config, transcodeSettings: next });
        if (ok) setIntent(undefined);
    }

    function toggle(profile: Profile) {
        const next = { ...profile, enabled: !profile.enabled };
        if (next.enabled && next.outputMode === "overwrite") start("toggle", next);
        else void apply(next, "toggle");
    }

    const deleting = intent?.mode === "delete";

    return (
        <>
            <section className="panel">
                <header className="panel-title">
                    <h2>
                        <Clapperboard aria-hidden size={18} />
                        {t.pages.profiles}
                    </h2>
                    <button
                        className="button small"
                        disabled={disabled}
                        onClick={() => start("create", createProfile())}
                    >
                        <Plus aria-hidden size={16} />
                        {p.add}
                    </button>
                </header>
                {!sorted.length && <Empty icon={Clapperboard} title={p.noProfiles} hint={p.optIn} />}
                {sorted.map((profile) => (
                    <article className="profile" key={profile.id}>
                        <div className="profile-heading">
                            <h3>{profile.name}</h3>
                            <Badge status={profile.enabled ? "enabled" : "disabled"} />
                        </div>
                        <div className="metadata">
                            <span>{profile.isDefault ? p.builtIn : p.custom}</span>
                            <span>
                                {p.priority} {profile.priority}
                            </span>
                            <span>{p[profile.outputMode]}</span>
                            {profile.fileExtensions.length > 0 && (
                                <span>{profile.fileExtensions.join(", ").toUpperCase()}</span>
                            )}
                            {profile.requireSdrH264 && <span>{p.strict}</span>}
                            {profile.matchPattern && (
                                <span>
                                    {p.path} · <code>{profile.matchPattern}</code>
                                </span>
                            )}
                        </div>
                        <EncodingSummary profile={profile} />
                        <div className="actions">
                            <button
                                className="button small"
                                onClick={() => setDraft(profile)}
                                disabled={previewDisabled}
                            >
                                <Eye aria-hidden size={15} />
                                {p.preview}
                            </button>
                            <button
                                className="button small"
                                disabled={disabled}
                                onClick={() =>
                                    profile.isDefault ? start("create", createProfile(profile)) : start("edit", profile)
                                }
                            >
                                {profile.isDefault ? <Copy aria-hidden size={15} /> : <Pencil aria-hidden size={15} />}
                                {profile.isDefault ? p.fork : p.edit}
                            </button>
                            <button className="button small" disabled={disabled} onClick={() => toggle(profile)}>
                                <Power aria-hidden size={15} />
                                {profile.enabled ? p.disable : p.enable}
                            </button>
                            {!profile.isDefault && (
                                <button
                                    className="icon danger-link"
                                    disabled={disabled}
                                    onClick={() => start("delete", profile)}
                                    aria-label={p.delete + " " + profile.name}
                                    title={p.delete}
                                >
                                    <Trash2 size={16} />
                                </button>
                            )}
                        </div>
                    </article>
                ))}
            </section>
            {!!config.templates?.length && (
                <section className="panel">
                    <header className="panel-title">
                        <h2>{p.templates}</h2>
                    </header>
                    <div className="templates">
                        <p>{p.optIn}</p>
                        {config.templates.map((template) => (
                            <div key={template.id}>
                                <h3>{template.name}</h3>
                                {template.acceleration && <EncodingSummary profile={template} />}
                                {template.outputMode === "overwrite" && <p>{p.overwriteWarning}</p>}
                                <button
                                    className="button small"
                                    disabled={disabled}
                                    onClick={() => start("create", createProfile(template))}
                                >
                                    {p.use}
                                </button>
                            </div>
                        ))}
                    </div>
                </section>
            )}
            {intent &&
                (intent.mode === "create" || intent.mode === "edit" ? (
                    <ProfileForm
                        profile={intent.profile}
                        system={system}
                        copy={intent.mode === "create"}
                        conflict={conflict}
                        disabled={disabled}
                        onClose={() => setIntent(undefined)}
                        onSave={(profile) => apply(profile, intent.mode)}
                        onPreview={setDraft}
                    />
                ) : (
                    <Confirm
                        title={deleting ? p.deleteTitle : p.enableTitle}
                        action={deleting ? p.delete : p.enable}
                        disabled={conflict || disabled}
                        danger
                        onClose={() => setIntent(undefined)}
                        onConfirm={() => {
                            void apply(intent.profile, intent.mode);
                            setIntent(undefined);
                        }}
                    >
                        <strong>{intent.profile.name}</strong>
                        <p>{conflict ? t.newVersion : deleting ? p.deleteText : p.enableText}</p>
                        {!deleting && <Publication system={system} overwrite />}
                    </Confirm>
                ))}
            {draft && <PreviewDialog profile={draft} onClose={() => setDraft(undefined)} />}
        </>
    );
}
