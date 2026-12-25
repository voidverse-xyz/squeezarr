import { ShieldAlert } from "lucide-react";
import type { System } from "@/api/contracts";
import { useLanguage } from "@/hooks/language";

interface PublicationProps {
    system: System;
    overwrite?: boolean;
}

export function Publication({ system, overwrite }: PublicationProps) {
    const { t, locale } = useLanguage();
    const { publication, retentionDays } = system;
    if (!publication || system.reviewOnly) return null;
    const warning = publication === "disabled" || (publication === "adjacent" && overwrite);
    const retention = retentionDays ? t.retainedDays + " · " + retentionDays.toLocaleString(locale) : t.noRetention;

    return (
        <div className={"banner " + (warning ? "caution" : "policy")}>
            <ShieldAlert size={20} aria-hidden />
            <div>
                <strong>{t.publication[publication]}</strong>
                <p>
                    {t.policy[publication]} {publication === "controlled" && retention}
                </p>
            </div>
        </div>
    );
}
