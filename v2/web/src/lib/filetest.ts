import type { Profile, System, FileDetails } from "../api/contracts.ts";
import { qualityKeys, readQuality } from "./quality.ts";

export function canTest(system: System, details: FileDetails) {
    return (
        !system.reviewOnly &&
        system.paused &&
        !system.workers.some((worker) => worker.status === "busy" || (worker.busy ?? 0) > 0) &&
        !["replaced", "processing", "removed"].includes(details.file.status) &&
        details.file.retentionUntil === 0 &&
        !details.unsettled &&
        (system.publication === "controlled" || system.publication === "adjacent") &&
        system.roots.some((root) => root.id === details.file.rootId && root.status === "healthy")
    );
}

export function testTargets(system: System, profile: Profile) {
    const a = profile.acceleration;
    const targets = [];
    const custom = profile.flags.match(/(?:^|\s)-c:v(?::\d+)?\s+(\S+)/)?.[1];
    for (const worker of system.workers) {
        if (worker.paused || worker.status !== "idle" || !worker.slots) continue;
        const caps = worker.capabilities;
        const name = worker.name === worker.id ? worker.name : worker.name + " (" + worker.id + ")";
        const cpuAllowed = a
            ? ["cpu", "auto", "preferred"].includes(a.mode)
            : !custom || custom === "copy" || caps?.encoders?.includes(custom);
        const software =
            a &&
            caps?.software?.some(
                (format) =>
                    format.bitDepth === a.bitDepth &&
                    ((a.codec === "h264" && format.encoder === "libx264") ||
                        (a.codec === "hevc" && format.encoder === "libx265") ||
                        (a.codec === "av1" && ["libaom-av1", "libsvtav1"].includes(format.encoder)) ||
                        (a.codec === "vp9" && format.encoder === "libvpx-vp9")),
            );
        if (cpuAllowed && (a ? software : !custom?.includes("_"))) {
            targets.push({
                workerId: worker.id,
                deviceId: "",
                label: name,
                controls: a ? qualityKeys("cpu", a.codec) : [],
            });
        }
        if (a?.mode === "cpu") continue;
        for (const device of caps?.devices ?? []) {
            if (a?.mode === "device" && (a.workerId !== worker.id || a.deviceId !== device.id)) continue;
            const format = device.formats?.find((f) =>
                a
                    ? f.encoder === a.codec + "_" + f.backend &&
                      f.bitDepth === a.bitDepth &&
                      (!a.backend || a.backend === f.backend)
                    : f.encoder === custom,
            );
            if (!format) continue;
            const label = [name, device.vendor, device.model, device.id, format.encoder].filter(Boolean).join(" · ");
            targets.push({
                workerId: worker.id,
                deviceId: device.id,
                label,
                controls: a ? qualityKeys("backend", a.codec, format.backend) : [],
            });
        }
    }
    return targets;
}

export function testRequest(
    system: System,
    details: FileDetails,
    profile: Profile,
    template: boolean,
    targetId: string,
    form: FormData,
) {
    if (!canTest(system, details)) return null;
    const target = testTargets(system, profile).find((t) => t.workerId + "/" + t.deviceId === targetId);
    if (!target) return null;
    const quality = readQuality(form);
    if (quality && Object.keys(quality).some((key) => !target.controls.some((control) => control === key))) return null;
    return {
        revision: details.file.revision,
        body: { profileId: profile.id, template, workerId: target.workerId, deviceId: target.deviceId, quality },
    };
}
