import { read, write } from "@/lib/storage";
import { en, type Strings } from "@/locales/en";
import { es } from "@/locales/es";
import type { Locale } from "@/lib/format";
import { createContext, useContext, useEffect, useState, type ReactNode } from "react";

interface Language {
    locale: Locale;
    t: Strings;
    setLocale: (locale: Locale) => void;
}

const LanguageContext = createContext<Language | null>(null);

export function LanguageProvider({ children }: { children: ReactNode }) {
    const [locale, setLocale] = useState<Locale>(() => (read("localStorage", "lang") === "es" ? "es" : "en"));
    const t = locale === "es" ? es : en;
    useEffect(() => {
        document.documentElement.lang = locale;
        write("localStorage", "lang", locale);
    }, [locale]);

    return <LanguageContext.Provider value={{ locale, setLocale, t }}>{children}</LanguageContext.Provider>;
}

export function useLanguage() {
    const language = useContext(LanguageContext);
    if (!language) throw new Error("Missing LanguageProvider");
    return language;
}

export function translated(strings: Record<string, string>, code: string) {
    return Object.hasOwn(strings, code) ? strings[code] : undefined;
}

export function reason(t: Strings, code: string) {
    return (
        translated(t.errors, code) ??
        translated(t.profile.reasons, code) ??
        translated(t.statuses, code) ??
        code.replaceAll("_", " ")
    );
}
