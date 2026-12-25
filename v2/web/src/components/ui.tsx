import { useMonitor } from "@/hooks/monitor";
import { reason, translated, useLanguage } from "@/hooks/language";
import { useEffect, useId, useRef, type ReactNode } from "react";
import { AlertTriangle, CheckCircle2, Languages, LoaderCircle, X, type LucideIcon } from "lucide-react";

export function Brand() {
    const { t } = useLanguage();
    return (
        <div className="brand">
            <img src="/squeezarr.svg" alt="" width="36" height="36" />
            {t.app}
        </div>
    );
}

export function LanguagePicker() {
    const { t, locale, setLocale } = useLanguage();
    return (
        <label className="language">
            <Languages size={17} aria-hidden />
            <select
                aria-label={t.language}
                value={locale}
                onChange={(event) => setLocale(event.target.value === "en" ? "en" : "es")}
            >
                <option value="en">{t.english}</option>
                <option value="es">{t.spanish}</option>
            </select>
        </label>
    );
}

export function Loading() {
    const { t } = useLanguage();
    return (
        <div className="empty" role="status">
            <LoaderCircle className="spin" aria-hidden />
            {t.loading}
        </div>
    );
}

export function ReadError({ error, stale = false }: { error?: Error; stale?: boolean }) {
    const { t } = useLanguage();
    const { refresh } = useMonitor();
    if (!error) return null;
    return (
        <div role="alert" className="banner danger">
            <AlertTriangle aria-hidden size={19} />
            <span>
                {stale && t.stale + " "}
                {translated(t.errors, error.message) ?? t.errors.unexpected}
            </span>
            <button type="button" className="button small" onClick={refresh}>
                {t.retry}
            </button>
        </div>
    );
}

export function Notice() {
    const { t } = useLanguage();
    const { notice, dismiss, refresh, busy } = useMonitor();
    if (busy)
        return (
            <div className="banner policy" role="status">
                <LoaderCircle className="spin" size={19} aria-hidden />
                {notice?.error?.receiptKey ? t.checkingReceipt : t.commandProgress}
            </div>
        );
    if (!notice) return null;
    const { error, message, recovered, failures } = notice;
    const ambiguous = error?.ambiguous;
    const receiptStatus = error?.message === "command_pending" || error?.message === "receipt_unavailable";
    const text = error
        ? (translated(t.errors, error.message) ?? t.errors.unexpected)
        : recovered
          ? t.commandConfirmed
          : message;
    const warning = !!failures?.length;
    return (
        <div
            className={"banner " + (error ? "danger" : warning ? "caution" : "success")}
            role={error || warning ? "alert" : "status"}
        >
            {error || warning ? <AlertTriangle size={19} aria-hidden /> : <CheckCircle2 size={19} aria-hidden />}
            {warning ? (
                <div>
                    {t.batchFailures}
                    <ul className="batch-list">
                        {failures.map((item) => (
                            <li key={item.id}>
                                <code>{item.id}</code>
                                {reason(t, item.output)}
                            </li>
                        ))}
                    </ul>
                </div>
            ) : (
                <span>{ambiguous && !receiptStatus ? t.ambiguous : text}</span>
            )}
            {ambiguous ? (
                <button type="button" className="button small" onClick={refresh}>
                    {t.refresh}
                </button>
            ) : (
                <button type="button" className="icon" aria-label={t.close} onClick={dismiss}>
                    <X size={17} />
                </button>
            )}
        </div>
    );
}

export function Empty({
    icon: Icon,
    title,
    hint,
    children,
}: {
    icon: LucideIcon;
    title: string;
    hint: string;
    children?: ReactNode;
}) {
    return (
        <div className="empty">
            <Icon aria-hidden size={28} />
            <h3>{title}</h3>
            <p>{hint}</p>
            {children}
        </div>
    );
}

export function Badge({ status }: { status: string }) {
    const { t } = useLanguage();
    return (
        <span className="badge" data-status={status}>
            {translated(t.statuses, status) ?? status}
        </span>
    );
}

export function Details({ fields }: { fields: [string, ReactNode][] }) {
    return (
        <dl className="details">
            {fields.map(([key, value]) => (
                <div key={key}>
                    <dt>{key}</dt>
                    <dd>{value}</dd>
                </div>
            ))}
        </dl>
    );
}

interface DialogProps {
    title: string;
    onClose: () => void;
    children: ReactNode;
    className?: string;
}

export function Dialog({ title, onClose, children, className }: DialogProps) {
    const dialog = useRef<HTMLDialogElement>(null);
    const titleId = useId();
    useEffect(() => {
        const node = dialog.current!;
        node.showModal();
        return () => node.close();
    }, []);
    const { t } = useLanguage();

    return (
        <dialog
            ref={dialog}
            aria-labelledby={titleId}
            className={className}
            onCancel={(event) => {
                event.preventDefault();
                onClose();
            }}
        >
            <header className="dialog-heading">
                <h2 id={titleId}>{title}</h2>
                <button type="button" className="icon" aria-label={t.close} onClick={onClose}>
                    <X size={18} />
                </button>
            </header>
            {children}
        </dialog>
    );
}

interface ConfirmProps extends DialogProps {
    onConfirm: () => void;
    action: string;
    disabled?: boolean;
    danger?: boolean;
}

export function Confirm({ title, onClose, onConfirm, action, children, disabled, danger }: ConfirmProps) {
    const { t } = useLanguage();
    return (
        <Dialog title={title} onClose={onClose}>
            <div className="dialog-body">{children}</div>
            <footer className="dialog-actions">
                <button type="button" className="button" onClick={onClose}>
                    {t.cancel}
                </button>
                <button
                    type="button"
                    className={danger ? "button destructive" : "button primary"}
                    onClick={onConfirm}
                    disabled={disabled}
                >
                    {action}
                </button>
            </footer>
        </Dialog>
    );
}
