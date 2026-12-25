import type { Deletion, FileDetails, MediaFile, System, Result } from "../api/contracts.ts";

export function fileActions(file: MediaFile) {
    // The deadline schedules cleanup. Only the monitor can confirm that it finished.
    return (file.actions ?? []).filter(
        (action) => action === "stop" || (action === "requeue" && file.retentionUntil === 0),
    );
}

export function sameVersion(row: MediaFile, details: FileDetails) {
    return row.id === details.file.id && row.revision === details.file.revision;
}

export function controlled(system: System, details: FileDetails) {
    return system.reviewOnly === false && system.paused && system.publication === "controlled" && !details.unsettled;
}

// Always recheck the current receipt. A dialog may remain open through multiple refreshes.
export function canRestore(system: System, details: FileDetails, publicationId: string) {
    if (!controlled(system, details)) return false;
    return details.results.some(
        (item) =>
            item.id === publicationId &&
            item.status === "replaced" &&
            !item.reversedAt &&
            !item.removedAt &&
            item.canRollback,
    );
}

export function localInspectorReady(system: System) {
    return system.workers.some(
        (worker) => worker.id === "local" && !worker.paused && (worker.status === "idle" || worker.status === "busy"),
    );
}

export function canReplace(system: System, details: FileDetails, resultId: string) {
    return (
        controlled(system, details) &&
        localInspectorReady(system) &&
        details.results.some(
            (item) =>
                item.id === resultId &&
                item.status === "transcoded" &&
                !item.removedAt &&
                !item.reversedAt &&
                item.canReplace,
        )
    );
}

export function canDelete(system: System, details: FileDetails, resultId: string) {
    if (!controlled(system, details)) return false;
    if (resultId === "") return details.canDelete === true;
    return details.results.some(
        (item) => item.id === resultId && !item.removedAt && !item.reversedAt && item.canDelete,
    );
}

// The preview, not the most recent 50 result rows, is the complete deletion scope.
export function matchesDeletion(plan: Deletion, file: MediaFile, resultId: string) {
    if (plan.fileId !== file.id || plan.revision !== file.revision || plan.resultId !== resultId) return false;
    const { items } = plan;
    if (resultId) return items.length === 1 && items[0]?.role === "output" && items[0].resultId === resultId;
    const sources = items.filter((item) => item.role === "source");
    return (
        sources.length === 1 &&
        sources[0]?.resultId === "" &&
        new Set(items.map((item) => item.path)).size === items.length &&
        new Set(items.map((item) => item.resultId)).size === items.length
    );
}

export function deletionRequest(
    system: System,
    details: FileDetails,
    plan: Deletion,
    resultId: string,
    now = Date.now(),
) {
    if (
        now >= plan.expiresAt ||
        !canDelete(system, details, resultId) ||
        !matchesDeletion(plan, details.file, resultId)
    )
        return null;
    return { body: { resultId, confirmation: plan.confirmation }, revision: plan.revision };
}

export function resultStatus(item: Result) {
    return item.removedAt ? "removed" : item.reversedAt ? "restored" : item.status;
}

export function changeBytes(item: Result) {
    return (BigInt(item.originalBytes) - BigInt(item.outputBytes)).toString();
}
