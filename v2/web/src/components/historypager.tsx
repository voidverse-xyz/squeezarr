import { ChevronLeft, ChevronRight } from "lucide-react";
import { useLanguage } from "@/hooks/language";

interface Props {
    label: string;
    cursors: string[];
    setCursors: (cursors: string[]) => void;
    next?: string | null;
    stale: boolean;
}

export function HistoryPager({ label, cursors, setCursors, next, stale }: Props) {
    const { t } = useLanguage();
    if (!cursors.length && !next) return null;
    return (
        <nav className="pager" aria-label={label}>
            <button
                type="button"
                className="button small"
                disabled={!cursors.length}
                onClick={() => setCursors(cursors.slice(0, -1))}
            >
                <ChevronLeft size={15} aria-hidden />
                {t.previous}
            </button>
            <button
                type="button"
                className="button small"
                disabled={stale || !next}
                onClick={() => next && setCursors([...cursors, next])}
            >
                {t.next}
                <ChevronRight size={15} aria-hidden />
            </button>
        </nav>
    );
}
