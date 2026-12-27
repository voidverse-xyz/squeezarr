import type { Strings } from "../locales/en.ts";

export function formatDeviceFailure(value: string, t: Strings) {
    const match = /^((?:h264|hevc|vp9|av1)_(?:vaapi|nvenc|qsv)):(8|10):([a-z0-9_]+)$/.exec(value);
    const code = match?.[3] ?? value;
    const reasons: Record<string, string> = t.gpuReasons;
    const errors: Record<string, string> = t.errors;
    const detail = Object.hasOwn(reasons, code)
        ? reasons[code]
        : match && Object.hasOwn(errors, code)
          ? errors[code]
          : t.preflightFailed;
    if (!match) return detail;
    const bits = match[2] === "8" ? "8" : "10";
    return [match[1], t.profile.bits[bits], detail].join(" · ");
}

export type Locale = "en" | "es";

export function formatColor(value: string, labels: { unknown: string; colorConflict: string }) {
    if (value === "sdr" || value === "hdr") return value.toUpperCase();
    return value === "conflict" ? labels.colorConflict : labels.unknown;
}

export function formatReduction(change: string, original: string, locale: Locale) {
    if (BigInt(original) <= 0n) return "—";
    return (Number(change) / Number(original)).toLocaleString(locale, { style: "percent", maximumFractionDigits: 2 });
}

const units = ["B", "KB", "MB", "GB", "TB", "PB"];

export function formatBytes(bytes: string | null | undefined, locale: Locale = "en") {
    if (bytes == null || !/^-?\d+$/.test(bytes)) return "—";
    const signed = BigInt(bytes);
    const value = signed < 0n ? -signed : signed;
    let unit = 0;
    let divisor = 1n;
    while (value >= divisor * 1024n && unit < units.length - 1) {
        divisor *= 1024n;
        unit++;
    }

    const digits = unit < 2 ? 0 : unit === 2 ? 1 : 2;
    const factor = 10n ** BigInt(digits);
    const rounded = (value * factor + divisor / 2n) / divisor;
    const whole = (rounded / factor).toString();
    const fraction = String(rounded % factor).padStart(digits, "0");
    const separator = locale === "es" ? "," : ".";
    const decimal = digits ? separator + fraction : "";
    return (signed < 0n ? "−" : "") + whole + decimal + " " + units[unit];
}

export function formatDate(time: number, locale: Locale) {
    if (time <= 0) return "—";
    return new Date(time).toLocaleString(locale, {
        month: "short",
        day: "numeric",
        year: "numeric",
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
    });
}

export function formatDuration(milliseconds: number) {
    if (milliseconds <= 0) return "—";
    const seconds = Math.floor(milliseconds / 1000);
    const hours = Math.floor(seconds / 3600);
    const minutes = Math.floor((seconds % 3600) / 60);
    const pad = (value: number) => String(value).padStart(2, "0");
    return (hours ? hours + ":" : "") + pad(minutes) + ":" + pad(seconds % 60);
}

export function formatElapsed(start: number, end: number) {
    return start && end ? formatDuration(end - start) : "—";
}

export function fileName(path: string) {
    return path.slice(path.lastIndexOf("/") + 1);
}
