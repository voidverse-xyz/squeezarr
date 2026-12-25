import { ApiError } from "../api/client.ts";
import type { Batch, MediaFile } from "../api/contracts.ts";
import { fileActions } from "./publication.ts";

export type Action = "stop" | "requeue";

export function batchRequest(action: Action, files: MediaFile[]) {
    return {
        action,
        items: files.map(({ id, revision }) => ({ id, revision })),
    };
}

export function selectionChanged(selected: MediaFile[], rows: MediaFile[]) {
    const versions = new Map(rows.map((row) => [row.id, row]));
    return selected.some((row) => {
        const current = versions.get(row.id);
        if (!current || current.revision !== row.revision) return true;
        return fileActions(row).some((action) => !fileActions(current).includes(action));
    });
}

export function batchResults(files: MediaFile[], result: Batch) {
    // A partial or duplicate receipt is ambiguous. Never assume missing entries succeeded.
    const receipts = new Map(result.items.map((item) => [item.id, item]));
    if (result.items.length !== files.length || receipts.size !== files.length)
        throw new ApiError("invalid_response", 200, true);
    return files.map((file) => {
        const receipt = receipts.get(file.id);
        if (!receipt) throw new ApiError("invalid_response", 200, true);
        return { ...receipt, path: file.path, rootId: file.rootId };
    });
}

export type Results = ReturnType<typeof batchResults>;
