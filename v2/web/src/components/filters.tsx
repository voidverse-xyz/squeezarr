import type { FormEvent } from "react";
import { useLanguage } from "@/hooks/language";

export interface Filter {
    name: "rootId" | "codec" | "profileId" | "workerId";
    label: string;
    options?: { id: string; name: string }[];
}

export type Values = Partial<Record<Filter["name"], string>>;

interface Props {
    fields: Filter[];
    values: Values;
    apply: (filters: Values) => void;
}

export function ExtraFilters({ fields, values, apply }: Props) {
    const { t } = useLanguage();
    const count = Object.keys(values).length;

    function submit(event: FormEvent<HTMLFormElement>) {
        event.preventDefault();
        const data = new FormData(event.currentTarget);
        const next: Values = {};
        for (const { name } of fields) {
            const value = String(data.get(name) ?? "").trim();
            if (value) next[name] = name === "codec" ? value.toLowerCase() : value;
        }
        apply(next);
    }

    return (
        <details className="extra-filters">
            <summary>
                {t.moreFilters}
                {count > 0 && " (" + count + ")"}
            </summary>
            <form key={JSON.stringify(values)} onSubmit={submit}>
                {fields.map(({ name, label, options }) => (
                    <label key={name}>
                        {label}
                        {options ? (
                            <select name={name} defaultValue={values[name] ?? ""}>
                                <option value="">{t.profile.any}</option>
                                {options.map((option) => (
                                    <option value={option.id} key={option.id}>
                                        {option.name}
                                    </option>
                                ))}
                                {values[name] && !options.some((option) => option.id === values[name]) && (
                                    <option value={values[name]}>{values[name]}</option>
                                )}
                            </select>
                        ) : (
                            <input
                                type="text"
                                name={name}
                                defaultValue={values[name]}
                                maxLength={48}
                                spellCheck={false}
                            />
                        )}
                    </label>
                ))}
                <div className="actions">
                    <button className="button">{t.apply}</button>
                    <button type="reset" className="button" onClick={() => apply({})}>
                        {t.clearFilters}
                    </button>
                </div>
            </form>
        </details>
    );
}
