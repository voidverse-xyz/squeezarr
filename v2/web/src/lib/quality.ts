import { quality, type Quality } from "../api/contracts.ts";

export function qualityKeys(mode: string, codec: string, backend?: string) {
    const keys: (keyof Quality)[] = [];
    const supports = (kind: string) => (mode === "backend" ? backend === kind : mode !== "cpu");
    if (supports("vaapi") && (codec === "h264" || codec === "hevc")) keys.push("vaapiQp");
    if (supports("nvenc") && codec !== "vp9") keys.push("nvencCq");
    if (supports("qsv")) keys.push("qsvQuality");
    if (["cpu", "preferred", "auto"].includes(mode)) {
        if (codec === "h264") keys.push("x264Crf");
        if (codec === "hevc") keys.push("x265Crf");
    }
    return keys;
}

export function readQuality(form: FormData) {
    const selected: Quality = {};
    for (const key of quality.keyof().options) {
        const value = form.get(key);
        if (value !== null && value !== "") selected[key] = Number(value);
    }
    if (!Object.keys(selected).length) return undefined;
    const result = quality.safeParse(selected);
    if (!result.success) throw new Error("invalid_quality");
    return result.data;
}
