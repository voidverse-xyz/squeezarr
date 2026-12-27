import { z } from "zod";

// Strict browser CSP also forbids testing for support for dynamic code generation.
z.config({ jitless: true });

export const envelope = z.object({ success: z.boolean(), output: z.string(), data: z.unknown() });
export const session = z.object({
    passwordless: z.boolean(),
    authenticated: z.boolean(),
    expiresAt: z.number().optional(),
});
export const login = z.object({ token: z.string().min(1), expiresAt: z.number() });

const bytes = z.string().regex(/^-?\d+$/);
const list = z.array(z.string());
const metric = z.number().nullish();

export const root = z.object({
    id: z.string(),
    name: z.string(),
    path: z.string(),
    status: z.enum(["unchecked", "healthy", "held", "recovering"]),
    reason: z.string(),
    checkedAt: z.number(),
    availableBytes: bytes,
    files: z.number(),
});

const encoderFormat = z.object({
    backend: z.string(),
    encoder: z.string(),
    bitDepth: z.literal([8, 10]),
    pixelFormat: z.string(),
    profile: z.string().optional(),
});

const device = z.object({
    id: z.string(),
    vendor: z.string(),
    model: z.string().optional(),
    driver: z.string().optional(),
    limit: z.number().int().positive(),
    formats: z.array(encoderFormat).nullish(),
    errors: list.nullish(),
});

const telemetry = z.object({
    id: z.string(),
    gpuPercent: metric,
    videoPercent: metric,
    memoryBytes: bytes.nullish(),
    memoryLimitBytes: bytes.nullish(),
});

export const worker = z.object({
    id: z.string(),
    name: z.string(),
    status: z.string(),
    paused: z.boolean(),
    version: z.string(),
    lastSeen: z.number(),
    cpuPercent: metric,
    platform: z.string().optional(),
    architecture: z.string().optional(),
    hostname: z.string().optional(),
    cores: metric,
    load: metric,
    uptimeSeconds: metric,
    connectedAt: metric,
    telemetry: z.array(telemetry).nullish(),
    sessions: z.record(z.string(), z.number().int().nonnegative()).nullish(),
    gpuAvailable: z.boolean().optional(),
    gpuPercent: metric,
    gpuMemoryBytes: bytes.nullish(),
    gpuMemoryLimitBytes: bytes.nullish(),
    recoveredScratch: metric,
    unresolvedScratch: metric,
    scratchRecovery: z.boolean().optional(),
    memoryBytes: bytes.nullish(),
    memoryLimitBytes: bytes.nullish(),
    availableBytes: bytes.nullish(),
    slots: metric,
    busy: metric,
    capabilities: z
        .object({
            landlockAbi: z.number(),
            ffmpegVersion: z.string(),
            ffprobeVersion: z.string(),
            encoders: list.nullish(),
            hardwareStatus: z.string(),
            devices: z.array(device).nullish(),
            software: z.array(encoderFormat).nullish(),
        })
        .optional(),
});

export const system = z.object({
    version: z.string(),
    reviewOnly: z.boolean(),
    paused: z.boolean(),
    roots: z.array(root),
    workers: z.array(worker),
    counts: z.record(z.string(), z.number()),
    bytes,
    savedBytes: bytes,
    changeBytes: bytes,
    replacements: z.number().int().nonnegative(),
    retainedBytes: bytes.optional(),
    adjacentBytes: bytes.optional(),
    originalBytes: bytes.optional(),
    activeJobs: z.number(),
    publication: z.enum(["disabled", "adjacent", "controlled"]).optional(),
    retentionDays: z.number().optional(),
});

function page<T extends z.ZodType>(item: T) {
    return z.object({ items: z.array(item), nextCursor: z.string().nullish(), total: z.number() });
}

export const file = z.object({
    id: z.string(),
    rootId: z.string(),
    path: z.string(),
    status: z.string(),
    reason: z.string(),
    bytes,
    addedAt: z.number(),
    codec: z.string(),
    width: z.number(),
    height: z.number(),
    durationMs: z.number(),
    color: z.string(),
    retentionUntil: z.number().int().nonnegative(),
    revision: z.number(),
    actions: list.nullish(),
});

export const priority = z.number().int().min(0).max(999);
export const job = z.object({
    revision: z.number().int().positive(),
    priority: priority.nullable(),
    canPrioritize: z.boolean(),
    dueAt: z.number().int().nonnegative(),
    stage: z.enum(["", "inspecting", "encoding", "transferring", "verifying", "quality", "publishing"]),
    manual: z.boolean().optional(),
    test: z.boolean().optional(),
    id: z.string(),
    kind: z.enum(["scan", "probe", "transcode"]),
    status: z.string(),
    rootId: z.string(),
    path: z.string(),
    reason: z.string(),
    createdAt: z.number(),
    startedAt: z.number(),
    finishedAt: z.number(),
    attempts: z.number(),
    progress: metric,
    workerId: z.string().optional(),
    profileId: z.string().optional(),
    profileName: z.string().optional(),
    codec: z.string().optional(),
    width: metric,
    height: metric,
    durationMs: metric,
    bytes: bytes.optional(),
    outputMode: z.string().optional(),
    speed: metric,
    fps: metric,
    etaSeconds: metric,
});

export const log = z.object({
    id: z.string(),
    level: z.string(),
    code: z.string(),
    rootId: z.string(),
    message: z.string(),
    createdAt: z.number(),
});

export const files = page(file);
export const jobs = page(job);
export const logs = page(log);

export const result = z.object({
    jobId: z.string().optional(),
    id: z.string().min(1),
    profileId: z.string(),
    status: z.enum(["replaced", "transcoded", "rejected", "failed"]),
    reason: z.string(),
    path: z.string(),
    originalBytes: bytes,
    outputBytes: bytes,
    recordedAt: z.number(),
    reversedAt: z.number(),
    expiresAt: z.number(),
    canRollback: z.boolean(),
    canDelete: z.boolean().optional(),
    canReplace: z.boolean().optional(),
    removedAt: z.number().optional(),
});

const facts = z.object({
    container: z.string(),
    bitDepth: z.number(),
    bitrate: z.number(),
    streams: z.array(
        z.object({
            type: z.string(),
            codec: z.string(),
            language: z.string(),
            bitDepth: z.number(),
            transfer: z.string(),
            color: z.string(),
        }),
    ),
});

const decision = z.object({ profileId: z.string(), matched: z.boolean(), reasons: list.nullish() });
const attempt = z.object({
    id: z.string(),
    jobId: z.string(),
    workerId: z.string(),
    startedAt: z.number(),
    finishedAt: z.number(),
    outcome: z.string(),
    reason: z.string(),
    fallback: z.boolean(),
    qualityControl: z.string().optional(),
    qualityValue: z.number().optional(),
    verification: z
        .object({
            meanSSIM: z.number(),
            worstSSIM: z.number(),
            samples: z
                .array(
                    z.object({
                        streamIndex: z.number().int().nonnegative().optional(),
                        timeMs: z.number(),
                        ssim: z.number(),
                        frames: z.number(),
                    }),
                )
                .nullish(),
            reason: z.string().optional(),
        })
        .nullish(),
    gpuId: z.string().optional(),
    backend: z.string().optional(),
    encoder: z.string().optional(),
});
export const attempts = page(attempt);

export const fileDetails = z.object({
    canDelete: z.boolean().optional(),
    file,
    results: z.array(result).max(50),
    nextCursor: z.string().min(1).max(16384).optional(),
    jobs: z.array(job).max(50),
    unsettled: z.boolean(),
    facts: facts.nullish(),
    decisions: z.array(decision).nullish(),
    attempts: z.array(attempt).max(50).nullish(),
});

const conversion = result.extend({ fileId: z.string(), rootId: z.string(), sourcePath: z.string() });
export const results = page(conversion);

export const replacement = z.object({ jobId: z.string().min(1) });
export const deletion = z.object({
    fileId: z.string().min(1),
    resultId: z.string(),
    revision: z.number().int().positive(),
    confirmation: z.string().min(1),
    expiresAt: z.number().int().positive(),
    items: z
        .array(
            z.object({
                role: z.enum(["source", "output"]),
                resultId: z.string(),
                path: z.string().min(1),
                bytes: z.string().regex(/^\d+$/),
            }),
        )
        .min(1),
});

export const batch = z.object({
    items: z.array(z.object({ id: z.string(), success: z.boolean(), output: z.string() })),
});

const rules = z
    .looseObject({
        containers: list,
        videoCodecs: list,
        excludeVideoCodecs: list,
        audioCodecs: list,
        colors: list,
        languages: list,
        subtitleLanguages: list,
        bitDepths: z.array(z.number()),
        excludePattern: z.string(),
        minWidth: z.number(),
        maxWidth: z.number(),
        minHeight: z.number(),
        maxHeight: z.number(),
        minBitrate: z.number(),
        maxBitrate: z.number(),
        minDurationMs: z.number(),
        maxDurationMs: z.number(),
        minBytes: bytes,
        maxBytes: bytes,
        minSavingsBytes: bytes,
        minSavingsPercent: z.number(),
        hasSubtitles: z.boolean(),
        forcedSubtitles: z.boolean(),
        allowUnknown: z.boolean(),
    })
    .partial();

const score = z.number().min(0).max(1);
export const verification = z.object({ minSSIM: score, minSampleSSIM: score });
const level = z.number().int().max(51);
export const quality = z
    .strictObject({
        vaapiQp: level.min(1),
        nvencCq: level.min(1),
        qsvQuality: level.min(1),
        x264Crf: level.min(0),
        x265Crf: level.min(0),
    })
    .partial();
export type Quality = z.infer<typeof quality>;
export const accelerationMode = z.enum(["auto", "hardware", "preferred", "cpu", "backend", "device"]);
export const outputCodec = z.enum(["h264", "hevc", "av1", "vp9"]);
export const backend = z.enum(["vaapi", "qsv", "nvenc"]);
export const acceleration = z
    .object({
        mode: accelerationMode,
        quality: quality.optional(),
        codec: outputCodec,
        bitDepth: z.literal([8, 10]),
        backend: backend.optional(),
        workerId: z
            .string()
            .regex(/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$/)
            .optional(),
        deviceId: z
            .string()
            .regex(/^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,95}$/)
            .optional(),
    })
    .refine(
        (value) =>
            (value.mode === "backend") === !!value.backend &&
            (value.mode === "device") === !!value.workerId &&
            (value.mode === "device") === !!value.deviceId &&
            !(value.codec === "h264" && value.bitDepth === 10) &&
            !(value.codec === "vp9" && value.backend === "nvenc"),
    );

export const profile = z.looseObject({
    id: z.string(),
    name: z.string(),
    enabled: z.boolean(),
    isDefault: z.boolean(),
    requireSdrH264: z.boolean(),
    priority: z.number(),
    createdAt: z.number(),
    fileExtensions: list,
    filters: list,
    matchPattern: z.string(),
    flags: z.string(),
    acceleration: acceleration.optional(),
    verification: verification.optional(),
    requireBT709: z.boolean().optional(),
    fallbackFlags: z.string().optional(),
    outputMode: z.enum(["adjacent", "overwrite"]),
    prefix: z.string(),
    suffix: z.string(),
    outputExtension: z.string(),
    deleteOnReject: z.boolean(),
    rules: rules.optional(),
});

export const settings = z.looseObject({
    revision: z.number(),
    videoExtensions: list,
    autoScanIntervalMinutes: z.number(),
    transcodeSettings: z.array(profile),
    templates: z.array(profile).optional(),
});

export const preview = page(
    z.object({
        id: z.string(),
        path: z.string(),
        matched: z.boolean(),
        reasons: list.nullish(),
    }),
).extend({ matched: z.number() });

export type System = z.infer<typeof system>;
export type Root = z.infer<typeof root>;
export type Device = z.infer<typeof device>;
export type EncoderFormat = z.infer<typeof encoderFormat>;
export type Worker = z.infer<typeof worker>;
export type MediaFile = z.infer<typeof file>;
export type Job = z.infer<typeof job>;
export type Log = z.infer<typeof log>;
export type Profile = z.infer<typeof profile>;
export type Settings = z.infer<typeof settings>;
export type Preview = z.infer<typeof preview>;
export type Batch = z.infer<typeof batch>;
export type Result = z.infer<typeof result>;
export type FileDetails = z.infer<typeof fileDetails>;
export type Conversion = z.infer<typeof conversion>;
export type Facts = z.infer<typeof facts>;
export type Decision = z.infer<typeof decision>;
export type Attempt = z.infer<typeof attempt>;
export type Deletion = z.infer<typeof deletion>;
