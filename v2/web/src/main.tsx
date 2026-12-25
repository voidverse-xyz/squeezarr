import {
    Activity,
    ChevronRight,
    Clapperboard,
    FolderSearch,
    HardDrive,
    LayoutDashboard,
    Library,
    ListVideo,
    LogOut,
    Menu,
    Pause,
    Play,
    RefreshCw,
    ShieldAlert,
    ScrollText,
    Server,
    Settings,
    type LucideIcon,
} from "lucide-react";
import "./styles.css";
import { createRoot } from "react-dom/client";
import type { Page } from "@/lib/routes";
import { AuthGate } from "@/features/auth";
import * as api from "@/api/contracts";
import { SettingsPage } from "@/features/settings";
import { Publication } from "@/features/publication";
import { Link, useNavigation } from "@/hooks/navigation";
import { Library as FileLibrary, Jobs, EventLog } from "@/features/library";
import { useMonitor, useQuery } from "@/hooks/monitor";
import { LanguageProvider, useLanguage } from "@/hooks/language";
import { StrictMode, useEffect, useRef, useState } from "react";
import { Overview, Storage, StorageHold } from "@/features/overview";
import { Workers } from "@/features/workers";
import { Brand, Badge, ReadError, Confirm, Loading, Dialog, Notice } from "@/components/ui";

const navigation: [Page, LucideIcon][] = [
    ["overview", LayoutDashboard],
    ["files", Library],
    ["jobs", ListVideo],
    ["workers", Server],
    ["stats", HardDrive],
    ["profiles", Clapperboard],
    ["logs", ScrollText],
    ["settings", Settings],
];

interface Session {
    passwordless: boolean;
    signOut: () => void;
}

interface SidebarProps extends Session {
    system?: api.System;
    onNavigate?: () => void;
}

function Sidebar({ system, passwordless, signOut, onNavigate }: SidebarProps) {
    const { t, locale } = useLanguage();

    return (
        <div className="sidebar">
            <Brand />
            <nav aria-label={t.navigation}>
                {navigation.map(([page, Icon]) => (
                    <div key={page}>
                        {page === "profiles" && <div className="nav-heading">{t.settingsGroup}</div>}
                        <Link to={page} className="nav-link" onNavigate={onNavigate}>
                            <Icon size={18} aria-hidden />
                            {t.pages[page]}
                            {page === "jobs" && !!system?.activeJobs && (
                                <small>{system.activeJobs.toLocaleString(locale)}</small>
                            )}
                        </Link>
                    </div>
                ))}
            </nav>
            <div className="sidebar-footer">
                {passwordless ? (
                    <Link to="settings" onNavigate={onNavigate} className="access-label">
                        {t.passwordless}
                        <ChevronRight size={14} aria-hidden />
                    </Link>
                ) : (
                    <button className="nav-link" onClick={signOut}>
                        <LogOut size={17} aria-hidden />
                        {t.logout}
                    </button>
                )}
                {system && (
                    <span>
                        <Activity size={14} aria-hidden />
                        {t.monitor} · {system.version}
                    </span>
                )}
            </div>
        </div>
    );
}

function Controls({ system, disabled }: { system: api.System; disabled: boolean }) {
    const { client, run, pending } = useMonitor();
    const { t } = useLanguage();
    const [target, setTarget] = useState<boolean>();
    const blocked = disabled || pending;
    const paused = system.paused;

    function updatePause() {
        if (target == null || target === paused) return;
        void run(
            () => client.write("processing", { method: "PUT", body: { paused: target } }),
            target ? t.pauseSuccess : t.resumeSuccess,
        );
        setTarget(undefined);
    }

    return (
        <div className="controls">
            <Badge status={paused ? "paused" : "active"} />
            <button
                className="button"
                onClick={() => setTarget(!paused)}
                disabled={blocked}
                title={paused ? t.resumeTitle : t.pauseTitle}
            >
                {paused ? <Play size={16} aria-hidden /> : <Pause size={16} aria-hidden />}
                {paused ? t.resume : t.pause}
            </button>
            <button
                className="button primary"
                disabled={blocked || !system.roots.length}
                onClick={() => void run(() => client.write("scans"), paused ? t.queuedScan : t.scanSuccess)}
            >
                <FolderSearch size={16} aria-hidden />
                {t.scan}
            </button>
            {target != null && (
                <Confirm
                    title={target ? t.pauseTitle : t.resumeTitle}
                    action={target ? t.pause : t.resume}
                    disabled={blocked || target === paused}
                    onClose={() => setTarget(undefined)}
                    onConfirm={updatePause}
                >
                    <p>{target === paused ? t.errors.status_conflict : target ? t.pauseText : t.resumeText}</p>
                    {!target && <Publication system={system} overwrite />}
                </Confirm>
            )}
        </div>
    );
}

function App({ passwordless, signOut }: Session) {
    const { page } = useNavigation();
    const { t } = useLanguage();
    const { refresh, pending } = useMonitor();
    const { data: system, error, stale } = useQuery("system", api.system);
    const writesDisabled = stale || system?.reviewOnly === true;
    const [open, setOpen] = useState(false);
    const title = useRef<HTMLHeadingElement>(null);

    useEffect(() => {
        document.title = t.pages[page] + " · " + t.app;
    }, [page, t]);
    useEffect(() => {
        title.current?.focus({ preventScroll: true });
    }, [page]);

    const sidebar = { system, passwordless, signOut };
    return (
        <div className="shell">
            <a href="#content" className="skip">
                {t.skip}
            </a>
            <aside>
                <Sidebar {...sidebar} />
            </aside>
            <header className="mobile-header">
                <Brand />
                <button aria-label={t.menu} className="icon" onClick={() => setOpen(true)}>
                    <Menu size={22} />
                </button>
            </header>
            {open && (
                <Dialog title={t.navigation} className="drawer" onClose={() => setOpen(false)}>
                    <Sidebar {...sidebar} onNavigate={() => setOpen(false)} />
                </Dialog>
            )}
            <main id="content">
                <header className="page-title">
                    <div>
                        <h1 ref={title} tabIndex={-1}>
                            {t.pages[page]}
                        </h1>
                        <button
                            className="icon"
                            onClick={refresh}
                            disabled={pending}
                            title={t.refresh}
                            aria-label={t.refresh}
                        >
                            <RefreshCw size={16} />
                        </button>
                    </div>
                    {system && <Controls system={system} disabled={writesDisabled} />}
                </header>
                {system?.reviewOnly && (
                    <section className="banner caution" role="status">
                        <ShieldAlert aria-hidden size={20} />
                        <div>
                            <strong>{t.reviewOnly}</strong>
                            <p>{t.errors.review_only}</p>
                        </div>
                    </section>
                )}
                <Notice />
                <ReadError error={error} stale={!!system} />
                {!system && !error && <Loading />}
                {system && (
                    <>
                        {!system.reviewOnly && page !== "stats" && <StorageHold system={system} />}
                        {page === "overview" && <Overview system={system} disabled={writesDisabled} />}
                        {page === "files" && <FileLibrary system={system} disabled={writesDisabled} />}
                        {page === "jobs" && <Jobs system={system} disabled={writesDisabled} />}
                        {page === "workers" && <Workers system={system} disabled={writesDisabled} />}
                        {page === "stats" && <Storage system={system} disabled={writesDisabled} />}
                        {page === "logs" && <EventLog />}
                        {(page === "profiles" || page === "settings") && (
                            <SettingsPage
                                system={system}
                                profiles={page === "profiles"}
                                disabled={stale}
                                passwordless={passwordless}
                            />
                        )}
                    </>
                )}
            </main>
        </div>
    );
}

createRoot(document.getElementById("root")!).render(
    <StrictMode>
        <LanguageProvider>
            <AuthGate>{(session) => <App {...session} />}</AuthGate>
        </LanguageProvider>
    </StrictMode>,
);
