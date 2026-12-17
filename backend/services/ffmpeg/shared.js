// Helpers shared by the two halves of a transcode (prepare + finalize).
import path from "node:path";
import { lstat, link, rename, unlink } from "node:fs/promises";
import * as db from "../../database/index.js";
import { COLLECTION } from "shared/domain.js";

// Apply a shallow patch to a file doc. Keeps every status transition readable as "set these
// fields on the file". Thin files-scoped alias for db.patch.
export async function patchFile(fileId, patch) {
    await db.patch(COLLECTION.files, fileId, patch);
}

// Look up a transcode setting by id within the stored settings config.
export function resolveSetting(config, settingId) {
    return config.transcodeSettings?.find((s) => s.id === settingId);
}

export function buildBackupPath(file, jobId) {
    const { dir, name, ext } = path.parse(file.path);
    return path.join(dir, `.${name}.transcodebak.${jobId}${ext}`);
}

export async function mediaIdentity(filePath) {
    const info = await lstat(filePath, { bigint: true });
    if (!info.isFile()) throw new Error("Expected a regular media file");
    return {
        device: String(info.dev),
        inode: String(info.ino),
        size: Number(info.size),
        mtime: String(info.mtimeNs),
        ctime: String(info.ctimeNs),
    };
}

// Creating links and moving files change ctime. Ignore only that field for our own journaled moves.
function matchesIdentity(actual, expected, moved) {
    return (
        expected &&
        actual.device === expected.device &&
        actual.inode === expected.inode &&
        actual.size === expected.size &&
        actual.mtime === expected.mtime &&
        (moved || actual.ctime === expected.ctime)
    );
}

export async function requireIdentity(filePath, expected, code, moved = false) {
    let actual;
    try {
        actual = await mediaIdentity(filePath);
    } catch (cause) {
        throw Object.assign(new Error(code, { cause }), { code });
    }
    if (!matchesIdentity(actual, expected, moved)) throw Object.assign(new Error(code), { code });
    return actual;
}

export async function installReplacement(journal) {
    const { sourcePath, tempPath, backupPath, sourceIdentity, outputIdentity } = journal;
    await requireIdentity(tempPath, outputIdentity, "output_changed");
    if (matchesIdentity(outputIdentity, sourceIdentity, true)) throw new Error("Source and output share an inode");
    // Reserve the backup name exclusively and verify hard-link support before moving any media.
    await link(tempPath, backupPath);
    await requireIdentity(sourcePath, sourceIdentity, "source_changed");
    await rename(sourcePath, backupPath);
    await requireIdentity(backupPath, sourceIdentity, "source_changed", true);
    // Never overwrite an external file that appeared after we moved the source.
    await link(tempPath, sourcePath);
    await requireIdentity(sourcePath, outputIdentity, "output_changed", true);
}

async function identityIfPresent(filePath) {
    try {
        return await mediaIdentity(filePath);
    } catch (error) {
        if (error.code === "ENOENT") return null;
        throw error;
    }
}

// Keep both links until the database commit. A recovery conflict keeps the journal and
// backup intact, so startup cannot silently overwrite a newer file or erase its only copy.
export async function reconcileReplacement(journal, action) {
    const { sourcePath, backupPath, tempPath, sourceIdentity, outputIdentity } = journal;
    const backup = await identityIfPresent(backupPath);
    if (action === "roll-forward") {
        await requireIdentity(sourcePath, outputIdentity, "output_changed", true);
        if (await identityIfPresent(tempPath)) {
            await requireIdentity(tempPath, outputIdentity, "output_changed", true);
            await unlink(tempPath);
        }
        if (backup) {
            await requireIdentity(backupPath, sourceIdentity, "source_changed", true);
            await unlink(backupPath);
        }
        return;
    }
    if (!backup) return false;
    if (matchesIdentity(backup, outputIdentity, true)) {
        await requireIdentity(tempPath, outputIdentity, "output_changed", true);
        await unlink(backupPath);
        return true;
    }
    const current = await identityIfPresent(sourcePath);
    if (current) {
        await requireIdentity(backupPath, sourceIdentity, "source_changed", true);
        if (matchesIdentity(current, backup, true)) {
            await unlink(backupPath);
            return true;
        }
        await requireIdentity(sourcePath, outputIdentity, "output_changed", true);
        await requireIdentity(tempPath, outputIdentity, "output_changed", true);
        await unlink(sourcePath);
    }
    await link(backupPath, sourcePath);
    await unlink(backupPath);
    return true;
}
