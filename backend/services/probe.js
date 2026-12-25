import { execFile } from "child_process";
import path from "path";
import * as db from "../database/index.js";
import * as settings from "./settings.js";
import * as event from "./event.js";
import * as jobService from "./job.js";
import * as logging from "./logging.js";
import * as processing from "./processing.js";
import * as serverConfig from "../utilities/config.js";
import { matchesPattern } from "./pattern.js";
import { FFPROBE_TIMEOUT_MS, VERIFY_MEDIA_TIMEOUT_MS } from "../utilities/constants.js";
import { COLLECTION, FILE_STATUS, JOB_TYPE } from "shared/domain.js";

export const FFPROBE_TIMEOUT_DIAGNOSTIC = "ffprobe_timeout";

// Keep the process primitive injectable so timeout behavior and all ordinary execFile failures are
// deterministic in tests. The timeout applies through stdout collection and SIGKILL guarantees a
// probe cannot ignore the deadline.
export function probeMedia(
    filePath,
    {
        executable = serverConfig.ffprobePath,
        timeoutMs = FFPROBE_TIMEOUT_MS,
        execFileImpl = execFile,
        countFrames = false,
        signal,
    } = {},
) {
    const args = [
        "-v",
        countFrames ? "error" : "quiet",
        ...(countFrames ? ["-count_frames"] : []),
        "-print_format",
        "json",
        "-show_streams",
        "-show_format",
        filePath,
    ];
    return new Promise((resolve, reject) => {
        execFileImpl(
            executable,
            args,
            { timeout: timeoutMs, killSignal: "SIGKILL", ...(signal ? { signal } : {}) },
            (error, stdout, stderr) => {
                if (error) {
                    if (error.killed && error.signal === "SIGKILL") {
                        const timeoutError = new Error(FFPROBE_TIMEOUT_DIAGNOSTIC);
                        timeoutError.code = "FFPROBE_TIMEOUT";
                        timeoutError.cause = error;
                        reject(timeoutError);
                        return;
                    }
                    reject(error);
                    return;
                }
                resolve({ stdout, stderr });
            },
        );
    });
}

// Counting decoded frames catches truncated files whose headers still advertise full duration.
async function decodeMedia(filePath, signal) {
    signal?.throwIfAborted();
    const { stdout, stderr } = await probeMedia(filePath, {
        countFrames: true,
        timeoutMs: VERIFY_MEDIA_TIMEOUT_MS,
        signal,
    });
    if (stderr.trim()) throw new Error(`Media decode failed: ${stderr.slice(-500)}`);
    const media = JSON.parse(stdout);
    const streams = media.streams || [];
    const video = streams.filter((stream) => stream.codec_type === "video" && stream.disposition?.attached_pic !== 1);
    const audio = streams.filter((stream) => stream.codec_type === "audio");
    const subtitles = streams.filter((stream) => stream.codec_type === "subtitle");
    if (!video.length || [...video, ...audio].some((stream) => !(Number(stream.nb_read_frames) > 0))) {
        throw new Error("Media has an empty or undecodable stream");
    }
    return { video, audio, subtitles, duration: Number(media.format?.duration) };
}

function frameRate(stream) {
    const [n, d] = (stream.avg_frame_rate || "").split("/").map(Number);
    return n > 0 && d > 0 ? n / d : null;
}

export async function verifyTranscode(sourcePath, outputPath, signal) {
    const source = await decodeMedia(sourcePath, signal);
    const output = await decodeMedia(outputPath, signal);
    if (
        output.video.length < source.video.length ||
        output.audio.length < source.audio.length ||
        output.subtitles.length < source.subtitles.length
    )
        throw new Error("Transcode lost media streams");
    if (
        source.duration > 0 &&
        (!(output.duration > 0) || Math.abs(source.duration - output.duration) > Math.max(0.5, source.duration * 0.005))
    ) {
        throw new Error("Transcode duration differs from source");
    }
    for (const [index, original] of source.video.entries()) {
        const encoded = output.video[index];
        const inputRate = frameRate(original);
        const outputRate = frameRate(encoded);
        const expected = Number(original.nb_read_frames) * (inputRate && outputRate ? outputRate / inputRate : 1);
        if (Number(encoded.nb_read_frames) + 1 < expected) throw new Error("Transcode has missing video frames");
    }
}

// Only explicit SDR metadata qualifies. Avoid converting cover art, alternate video
// streams, untagged sources, or contradictory HDR metadata on an SDR-tagged stream.
export function isSdrH264(media) {
    if (!Array.isArray(media?.streams)) return false;
    const videos = media.streams.filter((s) => s?.codec_type === "video");
    if (videos.length !== 1) return false;
    const [v] = videos;
    return (
        v.codec_name === "h264" &&
        v.pix_fmt === "yuv420p" &&
        v.color_transfer === "bt709" &&
        !v.disposition?.attached_pic &&
        (!v.color_primaries || v.color_primaries === "bt709") &&
        (!v.color_space || v.color_space === "bt709") &&
        (v.side_data_list ?? []).every((data) => data.side_data_type === "Display Matrix")
    );
}

export async function getMatchingSettings(transcodeSettings, filePath, media) {
    const fileExtension = path.extname(filePath).slice(1).toLowerCase();
    const matching = [];

    // Evaluate in source order so equal-priority profiles retain their createdAt ordering after
    // the stable sort, while each user regex runs outside the monitor event loop.
    for (const setting of transcodeSettings) {
        if (setting.enabled === false) continue;
        if (setting.requireSdrH264 && !isSdrH264(media)) continue;
        if (setting.fileExtensions?.length > 0 && !setting.fileExtensions.includes(fileExtension)) continue;
        if (await matchesPattern(filePath, setting.matchPattern)) matching.push(setting);
    }

    return matching.sort((a, b) => {
        const priorityA = a.priority ?? 999;
        const priorityB = b.priority ?? 999;
        return priorityA !== priorityB ? priorityA - priorityB : (a.createdAt || 0) - (b.createdAt || 0);
    });
}

export async function handleProbeFile(job) {
    const { fileId } = job.payload;
    let claimed = false;
    let claimedFile = null;
    await processing.updateFileLifecycle(fileId, (file) => {
        if (
            !file ||
            file.status !== FILE_STATUS.pending ||
            (file.activeProbeJobId && file.activeProbeJobId !== job.jobId)
        ) {
            return file;
        }
        claimed = true;
        claimedFile = file;
        return { ...file, activeProbeJobId: job.jobId };
    });
    if (!claimed) {
        return;
    }

    logging.log("probe", `probing ${claimedFile.path}`);
    const config = await settings.get();

    try {
        const { stdout } = await probeMedia(claimedFile.path);
        const ffprobeData = JSON.parse(stdout);

        // Stop/requeue can supersede a slow probe. Only this probe generation may publish output.
        let stillOwner = false;
        await processing.updateFileLifecycle(fileId, (file) => {
            if (file?.activeProbeJobId !== job.jobId || file.status !== FILE_STATUS.pending) {
                return file;
            }
            stillOwner = true;
            return { ...file, ffprobeData, status: FILE_STATUS.queued };
        });
        if (!stillOwner) {
            return;
        }

        const matchingSettings = await getMatchingSettings(
            config.transcodeSettings || [],
            claimedFile.path,
            ffprobeData,
        );
        if (matchingSettings.length === 0) {
            await processing.updateFileLifecycle(fileId, (file) => {
                if (file?.activeProbeJobId !== job.jobId) {
                    return file;
                }
                if (file.status !== FILE_STATUS.queued) {
                    return { ...file, activeProbeJobId: null };
                }
                return { ...file, status: FILE_STATUS.ignored, activeProbeJobId: null };
            });
            logging.log("probe", `${claimedFile.path} → ignored (no matching transcode settings)`);
            return;
        }

        for (const setting of matchingSettings) {
            const current = await db.get(COLLECTION.files, fileId);
            if (current?.activeProbeJobId !== job.jobId || current.status !== FILE_STATUS.queued) {
                break;
            }
            await event.enqueue(JOB_TYPE.TRANSCODE_FILE, {
                fileId,
                settingId: setting.id,
                probeJobId: job.jobId,
            });
        }
        let published = false;
        await processing.updateFileLifecycle(fileId, (file) => {
            if (file?.activeProbeJobId !== job.jobId) {
                return file;
            }
            published = file.status === FILE_STATUS.queued;
            return { ...file, activeProbeJobId: null };
        });
        if (!published) {
            // A stop may have landed between the final owner check and enqueue. Fence any job
            // created in that tiny window before returning from the superseded probe.
            await jobService.failProbeGeneration(fileId, job.jobId, "Probe generation superseded");
            return;
        }
        logging.log("probe", `${claimedFile.path} → queued ${matchingSettings.length} transcode job(s)`);
    } catch (error) {
        let failedOwner = false;
        await processing.updateFileLifecycle(fileId, (file) => {
            if (file?.activeProbeJobId !== job.jobId) {
                return file;
            }
            if (file.status !== FILE_STATUS.pending) {
                return { ...file, activeProbeJobId: null };
            }
            failedOwner = true;
            return {
                ...file,
                status: FILE_STATUS.failed,
                errorMessage: `Probe failed: ${error.code === "FFPROBE_TIMEOUT" ? FFPROBE_TIMEOUT_DIAGNOSTIC : error.message}`,
                activeProbeJobId: null,
            };
        });
        if (failedOwner) {
            logging.error("probe", `failed for ${claimedFile.path}: ${error.message}`);
        }
    }
}
