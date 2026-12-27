import { verification, acceleration, type Profile, type Worker } from "../api/contracts.ts";
import { readQuality, qualityKeys } from "./quality.ts";
import { newId } from "../api/client.ts";

export const listRules = [
    "containers",
    "videoCodecs",
    "excludeVideoCodecs",
    "audioCodecs",
    "colors",
    "languages",
    "subtitleLanguages",
] as const;

export const ranges = [
    ["width", "minWidth", "maxWidth"],
    ["height", "minHeight", "maxHeight"],
    ["bitrate", "minBitrate", "maxBitrate"],
    ["duration", "minDurationMs", "maxDurationMs"],
    ["bytes", "minBytes", "maxBytes"],
] as const;

export const tracks = ["hasSubtitles", "forcedSubtitles"] as const;

export function createProfile(source?: Profile): Profile {
    const id = newId();
    const createdAt = Date.now();
    if (source) return { ...source, id, createdAt, enabled: false, isDefault: false };

    return {
        id,
        createdAt,
        name: "",
        priority: 10,
        isDefault: false,
        enabled: false,
        fileExtensions: [],
        requireSdrH264: false,
        matchPattern: "",
        flags: "-c:v libx265 -crf 26 -preset slow -c:a copy",
        outputMode: "adjacent",
        prefix: "",
        suffix: ".hevc",
        outputExtension: "mkv",
        filters: [],
        deleteOnReject: false,
    };
}

export function deviceChoices(workers: Worker[], codec: string, depth: number) {
    return workers.flatMap((worker) =>
        (worker.slots === 0 ? [] : (worker.capabilities?.devices ?? []))
            .filter((device) =>
                device.formats?.some(
                    (format) => format.encoder === codec + "_" + format.backend && format.bitDepth === depth,
                ),
            )
            .map((device) => ({
                value: worker.id + "/" + device.id,
                label: [worker.name, worker.name === worker.id ? "" : worker.id, device.vendor, device.model, device.id]
                    .filter(Boolean)
                    .join(" · "),
            })),
    );
}

function formAcceleration(form: FormData) {
    const mode = form.get("acceleration");
    if (!mode || mode === "custom") return undefined;
    const [workerId, deviceId, extra] = String(form.get("device") ?? "").split("/");
    const quality = readQuality(form);
    const result = acceleration.safeParse({
        ...(quality && { quality }),
        mode,
        codec: form.get("codec"),
        bitDepth: Number(form.get("bitDepth")),
        ...(mode === "backend" && { backend: form.get("backend") }),
        ...(mode === "device" && { workerId, deviceId }),
    });
    if (!result.success || (mode === "device" && extra !== undefined)) throw new Error("invalid_acceleration");
    const allowed = qualityKeys(result.data.mode, result.data.codec, result.data.backend);
    if (quality && Object.keys(quality).some((key) => !allowed.some((name) => name === key)))
        throw new Error("invalid_quality");
    return result.data;
}

export function formProfile(profile: Profile, form: FormData): Profile {
    const raw = (name: string) => String(form.get(name) ?? "");
    const text = (name: string) => raw(name).trim();

    function list(name: string) {
        const input = text(name);
        if (!input) return [];
        const values = input.split(",").map((entry) => entry.trim().toLowerCase());
        if (values.includes("")) throw new Error("invalidList");
        return [...new Set(values)];
    }

    function bytes(name: string) {
        const input = text(name);
        if (!input) return undefined;
        if (!/^\d+$/.test(input) || BigInt(input) > 9223372036854775807n) throw new Error("invalidRange");
        return BigInt(input).toString();
    }

    const rules = { ...profile.rules };
    for (const name of listRules) rules[name] = list(name);
    const depths = list("bitDepths").map(Number);
    if (depths.some((value) => !Number.isInteger(value) || value < 1 || value > 64)) throw new Error("invalidRange");
    rules.bitDepths = depths;
    for (const name of tracks) rules[name] = text(name) ? text(name) === "true" : undefined;

    for (const [, min, max] of ranges) {
        const lower = bytes(min);
        const upper = bytes(max);
        if (upper && upper !== "0" && BigInt(lower ?? "0") > BigInt(upper)) throw new Error("invalidRange");
        if (min === "minBytes") {
            rules.minBytes = lower;
            rules.maxBytes = upper;
        } else {
            if (![lower, upper].every((value) => Number.isSafeInteger(Number(value ?? 0))))
                throw new Error("invalidRange");
            rules[min] = lower ? Number(lower) : undefined;
            rules[max] = upper ? Number(upper) : undefined;
        }
    }

    rules.excludePattern = raw("excludePattern");
    rules.allowUnknown = form.has("allowUnknown");
    rules.minSavingsBytes = bytes("minSavingsBytes");
    rules.minSavingsPercent = Number(text("minSavingsPercent"));

    const target = formAcceleration(form);
    const thresholds = form.has("ssim")
        ? verification.safeParse({
              minSSIM: text("minSSIM") ? Number(text("minSSIM")) : null,
              minSampleSSIM: text("minSampleSSIM") ? Number(text("minSampleSSIM")) : null,
          })
        : undefined;
    if (thresholds && !thresholds.success) throw new Error("invalid_verification");
    const filters = new Set(profile.filters);
    for (const filter of ["accept-minimal-size", "same-file"]) {
        if (form.has(filter)) filters.add(filter);
        else filters.delete(filter);
    }
    return {
        ...profile,
        name: text("name"),
        priority: Number(text("priority")),
        enabled: form.has("enabled"),
        requireSdrH264: form.has("requireSdrH264"),
        matchPattern: raw("matchPattern"),
        fileExtensions: list("fileExtensions").map((ext) => ext.replace(/^\./, "")),
        outputMode: text("outputMode") === "overwrite" ? "overwrite" : "adjacent",
        acceleration: target,
        verification: thresholds?.data,
        requireBT709: form.has("requireBT709") || undefined,
        flags: target ? "" : text("flags"),
        fallbackFlags: target ? "" : text("fallbackFlags"),
        prefix: raw("prefix"),
        suffix: raw("suffix"),
        outputExtension: text("outputExtension"),
        deleteOnReject: form.has("deleteOnReject"),
        filters: [...filters],
        rules,
    };
}
