import { read, write } from "@/lib/storage";
import { LockKeyhole } from "lucide-react";
import * as api from "@/api/contracts";
import { createClient } from "@/api/client";
import { MonitorProvider } from "@/hooks/monitor";
import { NavigationProvider } from "@/hooks/navigation";
import { translated, useLanguage } from "@/hooks/language";
import { Brand, LanguagePicker, Loading } from "@/components/ui";
import { useEffect, useMemo, useState, type FormEvent, type ReactNode } from "react";

const TOKEN_KEY = "squeezarr.session";

type AuthState =
    | { state: "checking" }
    | { state: "unavailable"; code: string }
    | { state: "login"; code?: string }
    | { state: "active"; token: string; passwordless: boolean };

interface Session {
    passwordless: boolean;
    signOut: () => void;
}

export function AuthGate({ children }: { children: (session: Session) => ReactNode }) {
    const { t } = useLanguage();
    const [auth, setAuth] = useState<AuthState>({ state: "checking" });
    const [busy, setBusy] = useState<"login" | "logout">();
    const client = useMemo(
        () =>
            createClient(auth.state === "active" ? auth.token : "", () => {
                // A 401 from a previous session must never invalidate a new login.
                setAuth((current) => (current === auth ? { state: "login", code: "expired" } : current));
            }),
        [auth],
    );

    function endSession(code?: string) {
        setAuth({ state: "login", code });
    }

    useEffect(() => {
        if (auth.state === "login") write("sessionStorage", TOKEN_KEY, null);
        if (auth.state !== "checking") return;
        const controller = new AbortController();
        const token = read("sessionStorage", TOKEN_KEY) ?? "";
        const client = createClient(token, () => {});
        const signal = controller.signal;
        async function discover() {
            try {
                const info = await client.request("auth/session", api.session, { signal });
                if (signal.aborted) return;
                if (!info.authenticated) {
                    endSession(token ? "expired" : undefined);
                    return;
                }
                if (info.passwordless) write("sessionStorage", TOKEN_KEY, null);
                setAuth({ state: "active", token: info.passwordless ? "" : token, passwordless: info.passwordless });
            } catch (error) {
                if (signal.aborted) return;
                const code = error instanceof Error ? error.message : "unexpected";
                if (code === "unauthorized") endSession("expired");
                else setAuth({ state: "unavailable", code });
            }
        }
        void discover();
        return () => controller.abort();
    }, [auth.state]);

    async function signIn(event: FormEvent<HTMLFormElement>) {
        event.preventDefault();
        if (busy) return;
        const password = new FormData(event.currentTarget).get("password");
        setBusy("login");
        try {
            const { token } = await client.request("auth/login", api.login, { method: "POST", body: { password } });
            write("sessionStorage", TOKEN_KEY, token);
            setAuth({ state: "active", token, passwordless: false });
        } catch (error) {
            const code = error instanceof Error ? error.message : "unexpected";
            endSession(code);
        } finally {
            setBusy(undefined);
        }
    }

    if (auth.state === "active") {
        async function signOut() {
            write("sessionStorage", TOKEN_KEY, null);
            setBusy("logout");
            setAuth({ state: "login" });
            try {
                await client.write("auth/logout");
            } catch {
                endSession("signOutFailed");
            } finally {
                setBusy(undefined);
            }
        }
        return (
            <MonitorProvider client={client}>
                <NavigationProvider>{children({ passwordless: auth.passwordless, signOut })}</NavigationProvider>
            </MonitorProvider>
        );
    }

    const message = auth.state !== "checking" && auth.code;
    return (
        <main className="auth">
            <section className="panel auth-panel">
                <Brand />
                {auth.state === "checking" ? (
                    <Loading />
                ) : (
                    <>
                        <h1>{auth.state === "unavailable" ? t.unavailable : t.login}</h1>
                        {auth.state === "login" && <p>{t.signInPrompt}</p>}
                        {message && (
                            <div className="banner danger" role="alert">
                                {message === "expired"
                                    ? t.expired
                                    : message === "signOutFailed"
                                      ? t.signOutFailed
                                      : (translated(t.errors, message) ?? t.errors.unexpected)}
                            </div>
                        )}
                        {auth.state === "unavailable" ? (
                            <button className="button primary" onClick={() => setAuth({ state: "checking" })}>
                                {t.retry}
                            </button>
                        ) : (
                            <form onSubmit={signIn}>
                                <label>
                                    {t.password}
                                    <input type="password" required name="password" autoComplete="current-password" />
                                </label>
                                <button className="button primary" disabled={!!busy}>
                                    <LockKeyhole size={16} aria-hidden />
                                    {busy === "login" ? t.signingIn : busy === "logout" ? t.signingOut : t.login}
                                </button>
                            </form>
                        )}
                    </>
                )}
                <LanguagePicker />
            </section>
        </main>
    );
}
