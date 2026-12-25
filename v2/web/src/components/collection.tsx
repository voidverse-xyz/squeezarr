import { Search, ChevronUp, ChevronLeft, ChevronDown, ChevronRight, type LucideIcon } from "lucide-react";
import type { ZodType } from "zod";
import { useQuery } from "@/hooks/monitor";
import { useNavigation } from "@/hooks/navigation";
import { Empty, Loading, ReadError } from "@/components/ui";
import { translated, useLanguage } from "@/hooks/language";
import { Fragment, useEffect, useState, type ReactNode } from "react";
import { ExtraFilters, type Filter, type Values } from "@/components/filters";

interface Page<T> {
    items: T[];
    total: number;
    nextCursor?: string | null;
}

interface CollectionProps<T> {
    schema: ZodType<Page<T>>;
    path: "files" | "jobs" | "logs" | "results";
    filters?: Filter[];
    statuses: string[];
    searchLabel: string;
    empty: { title: string; hint: string; icon: LucideIcon };
    columns: { label: string; render: (row: T) => ReactNode; className?: string }[];
    details: (row: T, stale: boolean, collapse: () => void) => ReactNode;
    describe: (row: T) => string;
    selection?: {
        allowed: (row: T) => boolean;
        controls: (selection: Selection<T>) => ReactNode;
    };
}

export interface Selection<T> {
    selected: T[];
    rows: T[];
    disabled: boolean;
    clear: () => void;
}

interface View {
    filters: Values;
    status: string;
    search: string;
    sort: string;
    cursors: string[];
}

const LIMIT = 50;

export function Collection<T extends { id: string }>({
    schema,
    path,
    statuses,
    searchLabel,
    empty,
    columns,
    details,
    describe,
    selection,
    filters,
}: CollectionProps<T>) {
    const { t, locale } = useLanguage();
    const { filter, setFilter } = useNavigation();
    const status = statuses.includes(filter) ? filter : "";
    const [expanded, setExpanded] = useState("");
    const [input, setInput] = useState("");
    const [selected, setSelected] = useState<T[]>([]);
    const [view, setView] = useState<View>({
        filters: {},
        status,
        search: "",
        sort: "newest",
        cursors: [],
    });

    // New filters, including history navigation, invalidate the old server cursor and selection.
    if (view.status !== status) {
        setView({ ...view, status, cursors: [] });
        setExpanded("");
        setSelected([]);
    }

    useEffect(() => {
        if (input.trim() === view.search) return;
        const timer = setTimeout(() => {
            setView((current) => ({ ...current, search: input.trim(), cursors: [] }));
            setExpanded("");
            setSelected([]);
        }, 250);
        return () => clearTimeout(timer);
    }, [input, view.search]);

    const query = new URLSearchParams({ limit: String(LIMIT), sort: view.sort });
    if (view.search) query.set("q", view.search);
    if (status) query.set("status", status);
    for (const [key, value] of Object.entries(view.filters)) query.set(key, value);
    if (view.cursors.length) query.set("cursor", view.cursors.at(-1)!);
    const { data, error, stale } = useQuery(path + "?" + query, schema);
    const nextCursor = data?.nextCursor;
    const offset = view.cursors.length * LIMIT;
    const searching = input.trim() !== view.search;
    const filtered = Boolean(status || view.search || view.cursors.length || Object.keys(view.filters).length);
    const sorts = Object.entries(t.order).filter(([key]) => path === "files" || key === "oldest" || key === "newest");
    const rows = data?.items ?? [];
    const selectable = selection ? rows.filter(selection.allowed) : [];
    const checked = new Set(selected.map((row) => row.id));
    const all = selectable.length > 0 && selectable.every((row) => checked.has(row.id));

    function toggle(row: T) {
        setSelected(checked.has(row.id) ? selected.filter((item) => item.id !== row.id) : [...selected, row]);
    }

    function change(options: Partial<View>) {
        setView({ ...view, cursors: [], ...options });
        setExpanded("");
        setSelected([]);
    }

    function reset() {
        setInput("");
        setFilter("");
        change({ search: "", sort: "newest", filters: {} });
    }

    return (
        <section className="panel collection">
            {path === "results" && (
                <header className="panel-title">
                    <h2>{t.pages.results}</h2>
                </header>
            )}
            <div className="collection-filters">
                <label className="search">
                    <Search aria-hidden size={17} />
                    <input
                        type="search"
                        value={input}
                        onChange={(event) => setInput(event.target.value)}
                        placeholder={searchLabel}
                        aria-label={searchLabel}
                        maxLength={160}
                    />
                </label>
                <select
                    value={status}
                    aria-label={path === "logs" ? t.severity : t.filter}
                    onChange={(event) => setFilter(event.target.value)}
                >
                    <option value="">{path === "logs" ? t.allLevels : t.all}</option>
                    {statuses.map((status) => (
                        <option key={status} value={status}>
                            {translated(t.statuses, status) ?? status}
                        </option>
                    ))}
                </select>
                <select
                    value={view.sort}
                    aria-label={t.sort}
                    onChange={(event) => change({ sort: event.target.value })}
                >
                    {sorts.map(([id, label]) => (
                        <option key={id} value={id}>
                            {label}
                        </option>
                    ))}
                </select>
            </div>
            {!!filters?.length && (
                <ExtraFilters fields={filters} values={view.filters} apply={(filters) => change({ filters })} />
            )}
            <ReadError error={error} stale={!!data} />
            {selection && (
                <div className="selection">
                    {!!selectable.length && (
                        <label>
                            <input
                                type="checkbox"
                                checked={all}
                                disabled={stale || searching}
                                ref={(node) => {
                                    if (node) node.indeterminate = !all && selected.length > 0;
                                }}
                                onChange={() => setSelected(all ? [] : selectable)}
                            />
                            {t.selectPage}
                        </label>
                    )}
                    {selection.controls({ selected, rows, disabled: stale || searching, clear: () => setSelected([]) })}
                </div>
            )}
            {error && filtered && (
                <button className="button small" onClick={reset}>
                    {t.reset}
                </button>
            )}
            {!data && !error && <Loading />}
            {data &&
                !data.items.length &&
                (filtered ? (
                    <Empty title={t.noMatches} hint={t.adjustFilters} icon={Search}>
                        <button className="button small" onClick={reset}>
                            {t.reset}
                        </button>
                    </Empty>
                ) : (
                    <Empty {...empty} />
                ))}
            {data && data.items.length > 0 && (
                <>
                    <table aria-label={t.pages[path]} aria-busy={searching}>
                        <thead>
                            <tr>
                                {columns.map(({ label, className }) => (
                                    <th key={label} scope="col" className={className}>
                                        {label}
                                    </th>
                                ))}
                                <th aria-hidden />
                            </tr>
                        </thead>
                        <tbody>
                            {data.items.map((row) => {
                                const open = expanded === row.id;
                                return (
                                    <Fragment key={row.id}>
                                        <tr
                                            className="record"
                                            data-expanded={open}
                                            onClick={() => setExpanded(open ? "" : row.id)}
                                        >
                                            {columns.map(({ label, className, render }, index) => (
                                                <td className={className} key={label} data-label={label}>
                                                    {selection && index === 0 ? (
                                                        <div className="select-row">
                                                            <input
                                                                type="checkbox"
                                                                aria-label={t.selectItem + " " + describe(row)}
                                                                checked={checked.has(row.id)}
                                                                disabled={stale || searching || !selection.allowed(row)}
                                                                onClick={(event) => event.stopPropagation()}
                                                                onChange={() => toggle(row)}
                                                            />
                                                            {render(row)}
                                                        </div>
                                                    ) : (
                                                        render(row)
                                                    )}
                                                </td>
                                            ))}
                                            <td className="expand">
                                                <button
                                                    type="button"
                                                    aria-label={describe(row)}
                                                    className="icon"
                                                    aria-expanded={open}
                                                >
                                                    {open ? <ChevronUp size={17} /> : <ChevronDown size={17} />}
                                                </button>
                                            </td>
                                        </tr>
                                        {open && (
                                            <tr className="expanded">
                                                <td colSpan={columns.length + 1}>
                                                    {details(row, stale || searching, () => setExpanded(""))}
                                                </td>
                                            </tr>
                                        )}
                                    </Fragment>
                                );
                            })}
                        </tbody>
                    </table>
                    <footer className="pager">
                        <span>
                            {(offset + 1).toLocaleString(locale)}–{(offset + data.items.length).toLocaleString(locale)}{" "}
                            {t.of} {data.total.toLocaleString(locale)}
                        </span>
                        <button
                            className="button small"
                            disabled={!offset || searching}
                            onClick={() => change({ cursors: view.cursors.slice(0, -1) })}
                        >
                            <ChevronLeft aria-hidden size={16} />
                            {t.previous}
                        </button>
                        <button
                            className="button small"
                            disabled={!nextCursor || searching || stale}
                            onClick={() => nextCursor && change({ cursors: [...view.cursors, nextCursor] })}
                        >
                            {t.next}
                            <ChevronRight aria-hidden size={16} />
                        </button>
                    </footer>
                </>
            )}
        </section>
    );
}
