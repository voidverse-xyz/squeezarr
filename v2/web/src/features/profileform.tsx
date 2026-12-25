import { useState, type FormEvent } from "react";
import { ChevronRight, Eye, Save } from "lucide-react";
import { useLanguage } from "@/hooks/language";
import type { Profile, System } from "@/api/contracts";
import { Publication } from "@/features/publication";
import { Confirm, Dialog, Notice } from "@/components/ui";
import { formProfile, listRules, ranges, tracks } from "@/lib/profiles";

function SourceRules({ profile }: { profile: Profile }) {
    const { t } = useLanguage();
    const p = t.profile;
    const rules = profile.rules ?? {};

    return (
        <>
            <fieldset>
                <legend>{p.match}</legend>
                <div className="form-grid">
                    <label>
                        {t.extensions}
                        <input name="fileExtensions" defaultValue={profile.fileExtensions.join(", ")} />
                        <small>{t.extensionsHelp}</small>
                    </label>
                    <label>
                        {p.path}
                        <input
                            name="matchPattern"
                            maxLength={500}
                            defaultValue={profile.matchPattern}
                            spellCheck={false}
                        />
                        <small>{p.pathHelp}</small>
                    </label>
                    <label className="check full">
                        <input type="checkbox" name="requireSdrH264" defaultChecked={profile.requireSdrH264} />
                        <span>
                            {p.strict}
                            <small>{p.strictHelp}</small>
                        </span>
                    </label>
                </div>
            </fieldset>
            <details className="form-detail" open={!!profile.rules && Object.keys(profile.rules).length > 0}>
                <summary>
                    <ChevronRight aria-hidden size={16} />
                    {p.advanced}
                </summary>
                <div className="form-grid">
                    <label className="full">
                        {p.exclude}
                        <input
                            name="excludePattern"
                            defaultValue={rules.excludePattern}
                            maxLength={500}
                            spellCheck={false}
                        />
                    </label>
                    <p className="full">{p.lists}</p>
                    {listRules.map((name) => (
                        <label key={name}>
                            {p[name]}
                            <input name={name} defaultValue={rules[name]?.join(", ")} />
                        </label>
                    ))}
                    <label>
                        {p.bitDepths}
                        <input name="bitDepths" defaultValue={rules.bitDepths?.join(", ")} />
                    </label>
                    {tracks.map((key) => (
                        <label key={key}>
                            {p[key]}
                            <select name={key} defaultValue={rules[key]?.toString() ?? ""}>
                                <option value="">{p.any}</option>
                                <option value="true">{p.required}</option>
                                <option value="false">{p.excluded}</option>
                            </select>
                        </label>
                    ))}
                    <label className="check full">
                        <input name="allowUnknown" type="checkbox" defaultChecked={rules.allowUnknown} />
                        {p.allowUnknown}
                    </label>
                </div>
            </details>
            <details className="form-detail">
                <summary>
                    <ChevronRight size={16} aria-hidden />
                    {p.ranges}
                </summary>
                {ranges.map(([label, min, max]) => (
                    <div key={label} className="range">
                        <strong>{p[label]}</strong>
                        <input
                            aria-label={p[label] + " " + p.min}
                            name={min}
                            inputMode="numeric"
                            pattern="[0-9]+"
                            placeholder={p.min}
                            defaultValue={rules[min]}
                        />
                        <input
                            aria-label={p[label] + " " + p.max}
                            name={max}
                            inputMode="numeric"
                            pattern="[0-9]+"
                            placeholder={p.max}
                            defaultValue={rules[max]}
                        />
                    </div>
                ))}
            </details>
        </>
    );
}

function Output({ profile }: { profile: Profile }) {
    const {
        t: { profile: p },
    } = useLanguage();
    const [overwrite, setOverwrite] = useState(profile.outputMode === "overwrite");
    return (
        <>
            <fieldset>
                <legend>{p.encode}</legend>
                <div className="form-grid">
                    <label className="full">
                        {p.flags}
                        <textarea
                            name="flags"
                            defaultValue={profile.flags}
                            rows={3}
                            maxLength={1000}
                            required
                            spellCheck={false}
                        />
                        <small>{p.flagsHelp}</small>
                    </label>
                    <label className="full">
                        {p.fallbackFlags}
                        <textarea
                            name="fallbackFlags"
                            defaultValue={profile.fallbackFlags}
                            rows={2}
                            maxLength={1000}
                            spellCheck={false}
                        />
                        <small>{p.fallbackHelp}</small>
                    </label>
                </div>
            </fieldset>
            <fieldset>
                <legend>{p.output}</legend>
                <div className="form-grid">
                    <label>
                        {p.mode}
                        <select
                            name="outputMode"
                            defaultValue={profile.outputMode}
                            onChange={(event) => setOverwrite(event.target.value === "overwrite")}
                        >
                            <option value="adjacent">{p.adjacent}</option>
                            <option value="overwrite">{p.overwrite}</option>
                        </select>
                    </label>
                    <label hidden={overwrite}>
                        {p.extension}
                        <input name="outputExtension" defaultValue={profile.outputExtension} />
                    </label>
                    <label hidden={overwrite}>
                        {p.prefix}
                        <input name="prefix" defaultValue={profile.prefix} />
                    </label>
                    <label hidden={overwrite}>
                        {p.suffix}
                        <input name="suffix" defaultValue={profile.suffix} />
                    </label>
                    {overwrite && <div className="banner caution full">{p.overwriteWarning}</div>}
                </div>
            </fieldset>
            <fieldset>
                <legend>{p.filters}</legend>
                <div className="form-grid">
                    <label className="check">
                        <input
                            name="accept-minimal-size"
                            type="checkbox"
                            defaultChecked={profile.filters.includes("accept-minimal-size")}
                        />
                        {p.smaller}
                    </label>
                    <label className="check">
                        <input
                            name="same-file"
                            type="checkbox"
                            defaultChecked={profile.filters.includes("same-file")}
                        />
                        {p.identical}
                    </label>
                    <label>
                        {p.savingsBytes}
                        <input
                            name="minSavingsBytes"
                            inputMode="numeric"
                            pattern="[0-9]+"
                            defaultValue={profile.rules?.minSavingsBytes}
                        />
                    </label>
                    <label>
                        {p.savingsPercent}
                        <input
                            name="minSavingsPercent"
                            type="number"
                            min={0}
                            max={100}
                            step="any"
                            defaultValue={profile.rules?.minSavingsPercent}
                        />
                    </label>
                    <label className="check full">
                        <input name="deleteOnReject" type="checkbox" defaultChecked={profile.deleteOnReject} />
                        {p.reject}
                    </label>
                </div>
            </fieldset>
        </>
    );
}

interface EditorProps {
    system: System;
    profile: Profile;
    copy: boolean;
    conflict: boolean;
    disabled: boolean;
    onSave: (profile: Profile) => Promise<void>;
    onPreview: (profile: Profile) => void;
    onClose: () => void;
}

export function ProfileForm({ profile, system, copy, conflict, disabled, onSave, onPreview, onClose }: EditorProps) {
    const { t } = useLanguage();
    const p = t.profile;
    const [error, setError] = useState("");
    const [confirmation, setConfirmation] = useState<Profile>();

    function submit(event: FormEvent<HTMLFormElement>) {
        event.preventDefault();
        if (disabled || conflict) return;
        const button = (event.nativeEvent as SubmitEvent).submitter;
        setError("");
        let draft: Profile;
        try {
            draft = formProfile(profile, new FormData(event.currentTarget));
        } catch (error) {
            setError(error instanceof Error && error.message === "invalidList" ? p.invalidList : p.invalidRange);
            return;
        }
        if (button?.getAttribute("name") === "preview") onPreview(draft);
        else if (draft.outputMode === "overwrite" && draft.enabled) setConfirmation(draft);
        else void onSave(draft);
    }

    return (
        <Dialog title={copy ? p.create : p.edit} onClose={onClose} className="profile-dialog">
            <form onSubmit={submit}>
                <div className="editor-body">
                    <div className="form-grid">
                        <label>
                            {p.name}
                            <input required name="name" maxLength={200} defaultValue={profile.name} />
                        </label>
                        <label>
                            {p.priority}
                            <input
                                type="number"
                                name="priority"
                                min={0}
                                max={999}
                                required
                                defaultValue={profile.priority}
                            />
                            <small>{p.priorityHelp}</small>
                        </label>
                        <label className="check">
                            <input type="checkbox" name="enabled" defaultChecked={profile.enabled} />
                            {p.active}
                        </label>
                    </div>
                    <SourceRules profile={profile} />
                    <Output profile={profile} />
                </div>
                {conflict && (
                    <div className="banner caution" role="alert">
                        {t.newVersion}
                    </div>
                )}
                {error && (
                    <div className="banner danger" role="alert">
                        {error}
                    </div>
                )}
                <Notice />
                <footer className="dialog-actions">
                    <button type="button" className="button" onClick={onClose}>
                        {t.cancel}
                    </button>
                    <button name="preview" className="button" disabled={disabled || conflict}>
                        <Eye size={15} aria-hidden />
                        {p.preview}
                    </button>
                    <button className="button primary" disabled={disabled || conflict}>
                        <Save size={15} aria-hidden />
                        {t.save}
                    </button>
                </footer>
            </form>
            {confirmation && (
                <Confirm
                    title={p.enableTitle}
                    action={t.save}
                    disabled={disabled || conflict}
                    danger
                    onConfirm={() => {
                        setConfirmation(undefined);
                        void onSave(confirmation);
                    }}
                    onClose={() => setConfirmation(undefined)}
                >
                    <strong>{confirmation.name}</strong>
                    <p>{p.enableText}</p>
                    <Publication system={system} overwrite />
                </Confirm>
            )}
        </Dialog>
    );
}
