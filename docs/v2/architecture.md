# Proposed architecture and lifecycles

[Review decisions](README.md) · [Contracts](contracts.md) · [Verification and rollout](delivery.md)

## Technology decisions

| Choice                                                                     | Fit, costs and what would change the decision                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| -------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Go on Linux for monitor and runners                                        | The hard parts are durable state transitions, process supervision, bounded parallel I/O and safe operations relative to directory handles. Use typed structs, explicit errors, contexts, standard HTTP, subprocess and SQL packages, plus a maintained WebSocket library and [Linux syscall bindings — https://pkg.go.dev/golang.org/x/sys/unix](https://pkg.go.dev/golang.org/x/sys/unix). This replaces working Node code and increases porting cost. A TypeScript backend would reuse tests but still needs a native boundary for descriptor-relative operations. Prove that boundary and cross-builds early. FFmpeg remains the primary encode cost. |
| Static React, TypeScript, Vite, Tailwind, existing identity and components | The current Next build exports a static client with two main authenticated pages. Keep the logo, dark palette, iconography, reusable controls and localization. Serve the compiled UI from the monitor, retain development proxying and use generated API types. No server-side frontend runtime. Test deep links to avoid repeating the route regression.                                                                                                                                                                                                                                                                                               |
| Local SQLite with Go `database/sql` and `mattn/go-sqlite3`                 | One monitor owns all durable writes. Atomic multi-row transitions and indexed queries remove much manual coordination. The driver adds a C build dependency and requires a tested image per architecture. Keeping Mongo simplifies import but retains separate daemon supervision. PostgreSQL adds another service. Revisit if measured write latency fails the scale gate after coalescing progress or if multiple active monitors become a requirement.                                                                                                                                                                                                |
| Existing FFmpeg and FFprobe, OpenAPI 3.1 and versioned JSON messages       | Keep real media inspection and the operator's flag vocabulary. Validate the contract on input and output, generate browser types, and run shared positive and negative fixtures in both languages. Use WebSocket for bidirectional worker control and an authenticated streaming HTTP response for browser updates. No broker, cache server or cloud dependency.                                                                                                                                                                                                                                                                                         |

One Docker image supports monitor and runner modes. A separate, temporary migration tool handles the legacy database. Keep GPL-3.0 licensing and review linked libraries and the shipped encoder build before distribution.

## Ownership

```mermaid
flowchart LR
    UI["Browser"] -->|HTTP and event stream| API
    subgraph Monitor
        API["Auth, API and static assets"] --> Ops["Application operations"]
        Ops --> Catalog["Discovery, probe and match"]
        Ops --> Queue["Scheduler and retry policy"]
        Queue --> Pool["Worker sessions and leases"]
        Catalog --> Store["Local SQLite"]
        Queue --> Store
        Pool --> Verify["Verify and publish"]
        Verify --> Store
        Store --> Events["History, logs and metrics"]
        Events --> API
        Health["Mount and capacity checks"] --> Queue
    end
    Pool -->|bounded local work| Local["Restricted local encoder"]
    Pool <-->|authenticated protocol| Remote["Runner-only container"]
    Media["Media roots"] -->|read only| Remote
    Media -->|read only| Local
    Remote --> Spool["Per-worker scratch"]
    Local --> Spool
    Spool --> Verify
    Verify -->|sole publisher| Media
```

- **Discovery** owns incremental directory walks and observations. **Analysis** normalizes probe output. **Profiles** compute deterministic matches, exclusions, render plans and expected outputs. Preview uses this exact evaluator without scheduling.
- **Scheduler** is the only issuer of work. The **pool** owns connections, messages and live telemetry. The **database** owns durable assignments. The monitor's **publisher** alone may promote, restore or remove tracked media. Remote workers have no database, administrative session or writable source mount.
- **HTTP and worker adapters** validate identity, scope, schemas, limits and protocol. Pass typed commands to operations. Domain rules depend on no HTTP handlers, raw SQL or process globals. Inject clocks, storage and subprocess boundaries where tests must force failures.
- **Observability** consumes committed events. Report queue age, hold scope and duration, attempts, throughput, stage latency, mount errors, free and reserved space, stale results, worker saturation and pending recovery. Search sanitized structured events by time, level, code, worker, file and job. Include next actions and the first cause even when cleanup fails.

## Bounded scheduling

```mermaid
stateDiagram-v2
    [*] --> Pending
    Pending --> Leased: eligibility and claim transaction
    Leased --> Running: current worker acknowledges
    Running --> Verifying: sealed output received
    Verifying --> Publishing: all checks pass and commit claimed
    Publishing --> Succeeded: durable publication
    Publishing --> Reconciling: outcome uncertain
    Reconciling --> Succeeded: committed pair verified
    Reconciling --> Held: rollback or conflict
    Leased --> Waiting: lost or expired
    Running --> Waiting: transient fault
    Verifying --> Waiting: transient read fault
    Waiting --> Pending: backoff and health pass
    Waiting --> Held: budget depleted or scope suspended
    Pending --> Held: unsafe dependency
    Held --> Pending: valid release and fresh admission
    Running --> Failed: confirmed permanent media failure
    Verifying --> Rejected: policy excludes output
    Verifying --> Failed: confirmed invalid media
    Pending --> Cancelled
    Leased --> Cancelling
    Running --> Cancelling
    Verifying --> Cancelling
    Cancelling --> Cancelled: authority revoked and effects isolated
    Running --> Succeeded: scan or probe completes
```

Monitor-only scan and probe jobs use the same claim and outcome logic without a remote socket. A held scope can make pending jobs effectively held through a join, without rewriting the whole backlog. The diagram omits shared edges. Every precommit stage may enter a hold on dependency failure or fail on a confirmed permanent error. Cancellation covers waiting and held work. Only publication recovery can resolve an uncertain commit. Rejected, failed, cancelled, superseded and succeeded jobs are terminal. A requeue creates a new generation and preserves the old record. At-least-once execution is acceptable. Each authorized attempt can publish at most once.

```mermaid
flowchart LR
    D["Observed version"] --> P["Pending probe"]
    P -->|no eligible profile| I["Ignored with reasons"]
    I -->|relevant revision or changed observation| P
    P --> Q["Queued"]
    Q --> R["Processing"]
    R -->|more profiles| Q
    R --> V["Verifying"]
    V --> A["Transcoded or rejected"]
    V --> C["Committing"]
    A -->|verified manual replacement| C
    C --> X["Replaced"]
    Q --> H["Infrastructure hold"]
    H -->|health checks| Q
    R --> F["Confirmed failure"]
    Q --> S["Stopped"]
    S -->|explicit requeue only| P
```

The file view projects current generation, job outcomes and any operation in progress. Preserve the nine legacy status values. Show separate stage, hold and recovery indicators, including a missing-source observation. Terminal selection follows the [baseline precedence](baseline.md). A visible prior result stays accessible while a new attempt is held. Preserve history across generations.

1. Stream a scan in bounded batches. Coalesce startup, manual and timer requests by root. If requested during a walk, persist one follow-up flag. A partial walk records a warning, schedules a health check and never marks unseen files removed. Recheck path ownership at ingestion. A new identity invalidates cached facts. Exclude staging roots and every reservation, backup, output and retired artifact.
2. Upsert one active probe per file version. Match enabled profiles by priority, creation time and stable ID. Generate unique work per version, run generation and profile revision. Process adjacent profiles serially for the same source. Run at most one successful overwrite per source version. Preview any conflicting overwrites and require a choice before activating ambiguous plans. Supersede old-source jobs after replacement.
3. Persist desired global and per-worker pause separately from health holds. Claim eligible work using explicit priority, aging and creation order with an ID tiebreak. Give waiting work a bounded turn across roots. Start with one scan per root, two monitor probes, one verification and one encode per worker, with operator-configurable slot, CPU, memory, GPU and per-storage limits. Check cancellation, pause, version, capacity and health again immediately before handoff. A pause drains existing assignments and blocks new ones.
4. The monitor records the attempt ID, random lease ID, worker session, source version, immutable plan and expiry before send. Require acknowledgement within 10 s. Heartbeat every 5 s, expire after 20 s without renewal. Use a monotonic live deadline. On restart invalidate old sessions. Reject stale progress, duplicate results and reconnected workers claiming old attempts. Separate an idle connection timeout from a configurable no-progress deadline. Confirm progress through machine-readable output, growing bytes or a new stage before declaring a stall.
5. On disconnect revoke the lease and isolate the old spool. A partitioned writer may still run. Never reuse its path. Only retry with new ownership after the old attempt cannot affect publication. A successful scratch transfer releases the encoder slot independently of bounded monitor verification. Apply backpressure when verification or reserved scratch space is saturated.

## Containment and worker admission

Group roots sharing a mount or server into an explicit storage group. Track health for the monitor root, shared storage group, worker, worker-to-root mapping, staging volume and encoder. A dispatch must pass every applicable gate. The same gate protects probe, verification, publication and cleanup. A storage error at any one of these stages revokes unsent work across the affected scope. Store last evidence, health epoch, retry budget and next check. After boot start every dependency unchecked. Run recovery before admitting jobs. A connected worker alone is insufficient evidence.

| Observation                                                                                                             | Immediate action                                                                                                                                                                          | Release rule                                                                                                                                                                                                                                                  |
| ----------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Missing sentinel, host down, I/O timeout, unexpected mount identity, read-only publication target or insufficient space | Block the affected group or volume in the same transaction as the first fault. Cancel unsent offers. Suspend publication, including accepted results. Keep ownership.                     | Fresh identity, capacity and permission tests followed by two successful checks 10 s apart and one limited trial. Wrong storage identity needs explicit correction.                                                                                           |
| First unexpected source `ENOENT`                                                                                        | Stop new starts on that root before returning to the dispatcher. Check root identity, parent, sentinel, a known sibling and the monitor's view. Count distinct missing sources per group. | If the root is healthy, retry the individual lookup and run a targeted complete scan. Confirmed absence becomes a missing observation with no delete. Two distinct unexpected misses in 60 s suspend the group and require a fresh full check before a trial. |
| Worker root mismatch, missing temporary output or lost worker                                                           | Hold that worker and mapping. Verify monitor visibility and spool health. Preserve other workers' assignments where safe. A failed cleanup remains outstanding.                           | Reauthenticate and retest that exact mapping. A closed, missing generation gets a new attempt only after safe isolation.                                                                                                                                      |
| Bad option, unavailable encoder or protocol mismatch                                                                    | Block the profile revision or worker with a specific error. Stop dispatching that invalid plan.                                                                                           | Corrected configuration, compatible handshake or explicitly permitted and tested fallback.                                                                                                                                                                    |
| Repeatable decode failure on healthy storage                                                                            | Isolate the affected input or result. Preserve source and evidence.                                                                                                                       | Explicit retry or changed source. A policy rejection is final for that attempt.                                                                                                                                                                               |
| Journal conflict, database I/O failure or uncertain rename                                                              | Stop publication. A database failure stops new work globally. Keep all candidate copies.                                                                                                  | Reconcile by identity under a healthy storage epoch. Ambiguity requires operator review.                                                                                                                                                                      |

Use at most three automatic job retries with 5, 10 and 20 s base delays and bounded jitter. Two infrastructure failures on distinct jobs in one scope within 60 s force suspension even if the individual fault classifications were inconclusive. Never spend a job retry while its scope is suspended. Persist holds across restarts. Health probes alone back off to a five-minute ceiling. The trial first exercises a disposable operation before one real job. A failed trial reopens the gate. Manual resume cannot bypass bad health or clear a user stop. Independent roots continue.

**Before any worker accepts work**

- Authenticate, negotiate compatible app and message versions, verify executable versions and run a short synthetic encode and decode for every requested software/hardware capability. Check actual bit depth, codec, device access, CPU quota, memory and free slots. Do not infer capability from a GPU utilization reading.
- Configure paths by stable root ID and relative components. Each host resolves its own allowlisted directory. Preserve a canonical virtual path for migrated regex rules. Reject absolute child paths, traversal, aliases into other roots and symlink escapes. Confirm root identity with a previously enrolled read-only sentinel. Never create a missing sentinel automatically at startup.
- The monitor creates a disposable random challenge under the enrolled root. The worker proves it can read it and creates a separately challenged response in its dedicated staging area. Verify both contents, freshness, cleanup and mapping. A worker must fail a source-write check against a disposable fixture. The monitor tests exclusive create, flush, rename without clobber, backup, replacement, restore and unlink on disposable entries in the target filesystem. Check actual target parents before commit. Repeat after reconnect, mount change, stale evidence or an error.
- Reserve staging and publication space per physical filesystem, including concurrent work and retained backups. Use conservative per-profile output limits, an operator reserve and continuous free-space checks. Throttle or stop on a breached budget. Never clear the last recoverable copy to free space.
- Sample CPU, memory, load, uptime, GPU usage and memory, frames, output time, speed and FPS. Use [FFmpeg progress output — https://ffmpeg.org/ffmpeg.html](https://ffmpeg.org/ffmpeg.html) and compute ETA from remaining duration and smoothed speed. Mark unknown or stale values explicitly. Show transfer and verification time separately.

**Isolation** — Remote runners have a read-only source volume and a separate writable spool inaccessible to other workers. The monitor copies from a bounded, opened spool object into a private same-filesystem stage and checks the bytes there. A writer can keep a descriptor open after a rename, so never publish a worker-writable inode directly. Recheck source version and a content digest across monitor and worker views. An authenticated worker can still supply poor-quality content. Admit only trusted workers and verify outputs independently.

For single-container operation use a restricted local subprocess with only a read handle to the selected source and a writable private scratch location. Close unrelated inherited descriptors, strip secrets, prohibit network inputs and restrict filesystem access before launching FFmpeg, including child processes. Prove kernel enforcement using [Landlock — https://docs.kernel.org/userspace-api/landlock.html](https://docs.kernel.org/userspace-api/landlock.html) and a minimal launcher. If the runtime cannot enforce isolation, disable local execution with an actionable message and offer the read-only runner container. A working local executor on each advertised single-container platform is a release gate.

**Stop and shutdown** — Persist cancellation and revoke admission for the generation first. Stop the probe, encoder, copy or verifier, signal the process group, wait for exit and escalate after a bounded grace period. Keep unresolved owners until isolated or reconciled. A stop acknowledged before commit prevents publication. A commit already claimed returns a conflict and its operation ID. Shutdown closes intake, disables timers, drains or fences active work, checkpoints journals and closes the store last. Target a 30 s application deadline within a 40 s container grace. A timeout never establishes completion.

## Profiles and verification

Match using the canonical directory and bounded regex, extension **and** probed container, video/audio codecs, dimensions, bit depth, color transfer/primaries/space and HDR side data, bitrate, bytes, duration, track languages and subtitle dispositions. Combine specified conditions with AND, alternatives within one field with OR and apply exclusions first. Distinguish unknown, absent, conflicting and unsupported facts. Default unknowns to skip when required. Explicitly allow unknown only on noncritical optional rules. Preserve existing patterns by differential tests against the old evaluator. A Go regex incompatibility must block the affected profile for review and never broaden its scope. Prefer efficient-codec exclusions for new profiles.

Preview shows paged matches, exclusions, conflicts, unknowns, exact reasons, projected actions and affected queue counts, with profile revision and library watermark. Reuse the same evaluator on save, scan and dispatch. On revision change reevaluate affected ignored and waiting files once, even without autoscan. Reprobe stale observations. Invalidate obsolete waiting jobs. An in-progress encode keeps its immutable plan. If an enabled rule changes or is disabled before commit, hold its output for review. Never requeue a stopped, failed or already-replaced generation automatically on a profile edit.

| Initial production policy | Movies                                                                             | TV                                 |
| ------------------------- | ---------------------------------------------------------------------------------- | ---------------------------------- |
| Canonical path            | `^/data/movies/`                                                                   | `^/data/tv/`                       |
| Target                    | libx265, HEVC 10-bit, CRF 20, slow                                                 | libx265, HEVC 10-bit, CRF 22, slow |
| Arguments                 | `-map 0 -c copy -c:v libx265 -crf 20 -preset slow -pix_fmt yuv420p10le -threads 2` | Same with `-crf 22`                |
| Acceptance                | Strictly smaller, mapped streams preserved, overwrite only after verification      | Same                               |

Require MKV with Matroska container, one H.264 video, 8-bit `yuv420p`, explicit BT.709 transfer, no attached pictures, no non-BT.709 primaries or color space when present, no side data except display matrix. Missing transfer, extra video, ambiguous HDR, HEVC and AV1 are excluded. Missing optional primaries or matrix alone match the existing strict predicate. Reject contradictory depth or HDR facts. Delete only the owned rejected output under the production policy. No implicit hardware substitution for either CRF profile. For opt-in hardware plans require a tested device, explicit quality settings and a separately validated fallback plan. Log the actual plan.

Parse custom arguments into typed option/value pairs. Validate stream selectors, ranges, enums, option combinations, encoder parameters, map counts and expected streams. Preserve the current option families in `backend/utilities/config.js:18–48` and operator extensions that have a reviewed grammar. Reject extra positionals, executable or path selection, extra inputs/outputs, protocols, file-loading options and unapproved filters. Build argv without a shell on the worker from the agreed plan. The worker chooses its own binary. Keep browser, worker and monitor validation fixtures synchronized.

**Acceptance sequence**

1. Require success from the current attempt, a closed output, stable identity, readable nonempty private copy and matching manifest. Repeat bounded reads with increasing waits across the measured cache interval. An unexplained discrepancy blocks promotion. A delay alone proves nothing.
2. Check source and output byte lengths. Evaluate the ordered filters and optional minimum absolute and percentage savings against exact integers. Both configured thresholds must pass. Distinguish retained rejection from verified acceptance.
3. Probe and fully decode both objects. Treat decoder errors, timeouts, unreadable tracks and inconclusive coverage as unsafe. Preserve at least the current duration check, absolute drift at most the greater of 0.5 s and 0.5% of source. For same-rate video compare decoded frame counts within one frame and first/last timestamps. For variable-rate or intentional rate conversion compare timestamp coverage against the explicit plan and reject gaps or uncertain coverage.
4. Compare each mapped track, codec, layout, language, dispositions, duration and expected packet content for copy streams, including subtitles. Verify video codec, pixel format, depth, resolution, color policy, required attachments and chapters. Check the actual recorded encoder plan for parameters such as CRF that an output probe cannot prove. Structural validation cannot certify subjective quality.
5. Recheck the source via anchored handle and pathname, content digest, metadata and current version, then recheck output identity and health. Track device and inode only within one mount epoch. Require fresh proof after remount. Never weaken checks to accept stale SMB attributes. Run the same path for manual replacement, including retained results.

## Publication and recovery

Use an enrolled Linux root, a held parent directory and no-follow relative operations. Reserve randomized private names with exclusive creation. Test [path resolution — https://man7.org/linux/man-pages/man2/openat2.2.html](https://man7.org/linux/man-pages/man2/openat2.2.html), [no-replace rename — https://man7.org/linux/man-pages/man2/rename.2.html](https://man7.org/linux/man-pages/man2/rename.2.html) and [file and directory synchronization — https://man7.org/linux/man-pages/man2/fsync.2.html](https://man7.org/linux/man-pages/man2/fsync.2.html) on each supported filesystem. Require a controlled directory with no competing namespace writers during publication. A path check alone cannot exclude concurrent external modification. If the required no-clobber, flush, stable identity or writer-exclusion guarantees cannot be established, block overwrite and explain the unmet requirement. Do not silently change the output mode.

```mermaid
sequenceDiagram
    participant M as Monitor
    participant D as Local database
    participant F as Media filesystem
    M->>F: Create exclusive private stage, copy, flush and verify
    M->>D: Claim commit and record paths, identities and intent
    M->>F: Move original to unused backup name, flush and verify
    M->>D: Record backup observed
    M->>F: Move verified stage into vacant source name, flush and verify
    M->>D: Commit version, result, history and retention atomically
    M->>F: Retain backup or remove exact owned backup when allowed
    M->>D: Mark cleanup complete
```

Write the staging reservation before creation. Persist each mutation intent **before** the filesystem call. Check the resulting identities after each call, including ambiguous timeouts. Write the committed decision and outcome in one database transaction. A crashed process can leave the filesystem one step ahead of the journal. Freeze that source and inspect all names before any retry. The two moves leave a short availability gap. Coordinating external library writers and validating actual SMB semantics are required before enabling this mode.

| Durable evidence and observed state                                                       | Recovery action                                                                                                                                                    |
| ----------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Precommit, original at source, owned stage only                                           | Keep original. Reverify the stage or retire it once writer settlement is known.                                                                                    |
| Precommit, original verified in backup, source absent on healthy storage                  | Restore backup by no-replace move. Verify identity and flush before releasing ownership.                                                                           |
| Precommit, verified output at source and original in backup                               | Move that exact output to a vacant recovery name, restore original without clobber, verify and retain evidence.                                                    |
| Committed, matching new source                                                            | Complete bookkeeping once. Keep the verified backup until retention expires, or schedule identity-checked cleanup for zero retention. Retry cleanup independently. |
| Unknown file, conflicting identity, missing proof, untrusted mount or inconsistent commit | Preserve every surviving copy and journal. Suspend this source or storage group. Require a recovery review.                                                        |

Adjacent output uses the same reservation and publication protocol without moving the source. On collision allocate a new numbered name for retained copies and never replace another owner's file. A precommit orphan remains quarantined until identified. For rollback with retained originals, verify both identities and use a new journaled reversal. Preserve the displaced encoded file until the reversal commits. After zero-retention cleanup restoration needs an external backup. Deletion of selected outputs or source plus tracked outputs requires a scoped confirmation, identity checks, a resumable per-item record and audit history. Never treat a directory outage as successful deletion.
