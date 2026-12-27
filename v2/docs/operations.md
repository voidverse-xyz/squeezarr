# Operating a v2 test installation

Use only a disposable library and a separate local catalog. Test the exact filesystem and runtime before allowing writes. Keep other writers out of the library. The monitor cannot coordinate arbitrary external applications that ignore its locks.

For existing render node settings and direct Home LAN delivery, see the [home LAN guide](home-lan.md). The following configuration describes the separate shared-spool deployment.

## A read-only dashboard

Run from the v2 directory. Supply configuration through a private environment or a protected Compose environment file outside the checkout. Do not put credentials in shell arguments, source, screenshots or logs.

1. Choose an existing test library with its own small regular file named `.squeezarr-root`. Its one line must match `SQUEEZARR_ROOT_MARKER`. Enroll a unique value on the actual mounted filesystem. Leave the underlying mount point empty. The monitor never creates a missing marker or media directory.
2. Set `SQUEEZARR_MEDIA_DIR` to the absolute host directory, `SQUEEZARR_PASSWORD` to a private admin password and `SQUEEZARR_RUNNER_TOKEN` to a different random secret. Use a separate worker secret even when running locally.
3. Build and start the isolated monitor. Compose binds the UI to host loopback port 3010 by default. The container listens on port 3000. The media bind is read-only and publication is disabled.

```sh
docker compose -p squeezarr-v2-review -f compose.yaml build monitor
docker compose -p squeezarr-v2-review -f compose.yaml up -d --no-build monitor
docker compose -p squeezarr-v2-review -f compose.yaml ps
```

Check the marker, folder health and local worker in the dashboard. New installations start paused. Resume permits discovery and probes. Matching encode plans can remain queued while publication is disabled. Pause before changing the publication policy. A restart preserves the existing pause choice.

To stop and retain the review catalog and scratch volumes, use the same project and file.

```sh
docker compose -p squeezarr-v2-review -f compose.yaml down
```

An empty admin password is accepted only with explicit `SQUEEZARR_PASSWORDLESS=true`. **Anyone who can reach that port then has administrative privileges.** A nonempty password takes precedence. Password sessions expire after 12 hours and do not survive a restart. An explicit logout revokes the session. Five failed attempts from one peer block further login attempts for the rest of the 15-minute window. A shared proxy may group clients under its address.

## Runtime configuration

The tables describe the binary. A Compose file passes only the variables listed under its service. Use a private override for extra paths or settings. Keep UID and GID 1000, an unprivileged process, dropped capabilities and the read-only application filesystem. Verify permissions on each mount before starting.

| Setting                                           | Purpose                                                                                                                                                 |
| ------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `PORT`, `NODE_NAME`                               | Container port and worker label. The defaults are 3000 and the hostname. `SQUEEZARR_HOST_PORT` controls the host binding in Compose.                    |
| `CONFIG_DIR`, `FRONTEND_DIR`                      | Local state in `/config` and static client in `/app/web`. Only the monitor owns the catalog.                                                            |
| `DATA_DIR`, `SQUEEZARR_ROOT_MARKER`               | Single physical root and expected marker. The logical ID is `media` and the virtual prefix is `/data`.                                                  |
| `SQUEEZARR_ROOTS`                                 | Optional JSON array of 1 to 64 nonoverlapping root definitions. Overrides the single-root settings.                                                     |
| `SQUEEZARR_PUBLICATION`                           | `disabled` by default. `adjacent` permits new adjacent outputs. `controlled` also permits verified replacement, rollback and local deletion.         |
| `SQUEEZARR_RETENTION_DAYS`                        | 0 to 3650 days. Zero removes the original backup after successful replacement and commit. Positive values permit rollback before the recorded deadline. |
| `SQUEEZARR_LOCAL_SLOTS`, `SQUEEZARR_WORKER_SLOTS` | Local encode slots from 0 to 16 and remote slots from 1 to 16. Both default to 1. The monitor always needs functioning local verification tools.        |
| `SQUEEZARR_SCRATCH_DIR`                           | Private local encode directory, default `/scratch`. Keep it outside media and configuration.                                                            |
| `SQUEEZARR_SPOOL_DIR`                             | Monitor spool parent `/spools` or worker-private directory `/spool`.                                                                                    |
| `FFMPEG_PATH`, `FFPROBE_PATH`                     | Absolute trusted executables. The image supplies both in `/usr/bin`.                                                                                    |
| `SQUEEZARR_TLS_CERT`, `SQUEEZARR_TLS_KEY`         | Pair of absolute paths to mounted certificate chain and private key for direct monitor TLS.                                                             |
| `SQUEEZARR_RUNNER_URL`, `SQUEEZARR_WORKER_ID`     | A WebSocket URL selects worker-only mode and requires a stable ID. A worker cannot enable publication.                                                  |
| `SQUEEZARR_VERSION`, `SQUEEZARR_IMAGE`            | Compose build version and local image name. Assign the same unique build version to monitor and workers.                                                |

### Multiple roots and independent workers

Use the same logical ID, virtual prefix and marker on every participant. Host and container paths may differ. For example, a monitor can see a synthetic movie tree at `/input/movies` and the worker can map that same root to `/reader/film`. The following example is the monitor's JSON. Choose a private marker for each test root.

```json
[
    {
        "id": "movies",
        "name": "Movies",
        "group": "lab-volume",
        "path": "/input/movies",
        "virtualPath": "/data/movies",
        "marker": "synthetic-movies"
    }
]
```

A group represents a common storage failure domain. Give all roots on one dependent share the same group. Keep independent devices in different groups. Root IDs are bound to their virtual prefixes and markers. Changing the physical path still requires proof of enrollment. Do not reuse an ID for a different library.

For a shared-spool worker, use [compose.worker.yaml](../compose.worker.yaml). Set its URL to `wss://monitor.example/ws/runner/v2`, replace the hostname with the isolated TLS endpoint, and provide a stable worker ID and the monitor's runner token. Both peers must support the same protocol and version. The monitor requires TLS on the incoming WebSocket, including the last hop behind a proxy. Plain worker WebSockets require `SQUEEZARR_INSECURE_WORKERS=true` and are reserved for isolated tests. Setting `HOST_IP` selects Home LAN delivery to the assigned temporary path beside the source. Omit it for shared spools.

- Mount the same enrolled media read-only on the worker. Its default physical path is `/input`. It gets no catalog, admin password or write access to originals.
- Set `SQUEEZARR_WORKER_SPOOL` to a private directory visible read-write to one worker. Give the monitor a read-only bind of that directory at `/spools/<worker-id>`. The standalone monitor file needs this extra mount and a reachable TLS listener for remote operation.
- Verify the worker challenge, mapped roots, slots, encoders and available space. The monitor identifies output objects itself. Only it can copy an accepted result to a destination. Space reservations cover outstanding work for each worker. Separate workers sharing a physical disk can still compete for the same free space.
- Heartbeats are sent every five seconds. A lost connection or stale assignment invalidates the result. Pause an unhealthy worker while investigating. Preserve any unidentified spool files for review.

## Processing and retention

Both supplied monitor templates default to `SQUEEZARR_PUBLICATION=disabled` and `SQUEEZARR_MEDIA_READ_ONLY=true`. Publication requires an explicit mode and a writable, enrolled media bind. Use the dedicated lab first.

Review the default H.265 + AAC adjacent rule before adding another profile. For the strict policies, disable any broader matching rule, preview both templates, and verify the virtual prefixes. Movies use HEVC 10-bit CRF 20 and TV uses CRF 22. Both use the slow preset, copy other streams and require confirmed SDR H.264 MKVs and a smaller verified result. Unknown or conflicting metadata must stay excluded. For optional hardware profiles see [hardware encoding](#hardware-encoding).

- **Pause** stops new assignments. An active job can finish. Stop individual work before its irreversible publication boundary. Requeue requires current source evidence. A held scan needs an explicit rescan once its cause is fixed.
- **Replacement** checks the exact input and candidate, then records intent, protects the old copy, publishes without clobbering another occupant and commits the result. A manual replacement uses a fresh copy of a verified adjacent result. The adjacent copy remains separate.
- **Rollback** requires a paused queue, a current retained pair and no unfinished work for the file. The restored source stays stopped. The displaced encode remains protected until the original expiry. A past deadline does not release the requeue or deletion guard until cleanup succeeds. Maintenance can continue while processing is paused.
- **Deletion** requires a supported local filesystem, controlled mode and a pause. Inspect the exact list of names and sizes. A confirmation expires in five minutes, authorizes only that version and scope, and cannot be reused. A source removal includes tracked outputs. Removal of one output preserves the source. Deletion and expired backups require independent backups for recovery.
- **Space accounting** separates current source bytes, signed historical change, adjacent files, retained copies and verified savings after cleanup. A planned reduction is not necessarily space returned to the filesystem. Byte totals travel as decimal strings and display in powers of 1024 from B through PB.

See [Balanced HEVC — Compatibility & Quality](balanced-hevc.md) for the paused single-file comparison, monitor verification gates, migration and Jellyfin playback checks.

### Hardware encoding

Upgrade the monitor and every worker together using the same build. The URL stays `/ws/runner/v2`. Both peers require frame version 3 and the `squeezarr.runner.v3` WebSocket subprotocol. Older peers cannot receive assignments. Back up the stopped catalog before upgrading. Migration 016 adds device, backend, encoder and exact selected plan to each new transcode attempt. Old attempts retain their original evidence.

CPU-only hosts use the base Compose files unchanged. For hardware, keep UID 1000, dropped capabilities, no new privileges and the normal container security profile. Linux Landlock ABI 5 or newer is required for hardware access. Expose devices only to workers that need them. On a monitor with local slots, apply the corresponding device, group and environment settings to its monitor service. Leave GPU access off a verification-only monitor.

| Backend | Device and host requirements | Encoders tested |
| --- | --- | --- |
| VA-API | AMD Radeon with amdgpu, Intel with i915 or xe, or another supported DRM render node. Install host kernel drivers and firmware. The runtime includes Mesa and, on amd64, Intel iHD and i965. | H.264, HEVC, AV1, VP9 |
| Intel Quick Sync | Intel integrated or Arc graphics with i915 or xe. The amd64 image includes oneVPL and the Intel GPU runtime. | H.264, HEVC, AV1, VP9 |
| NVENC | Supported NVIDIA driver, configured [NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/docker-specialized.html), compute and video libraries, and utility support for measurements. | H.264, HEVC, AV1 |

For DRM, list the host's render nodes and select the one belonging to the GPU. The following example prepares the worker environment for [compose.vaapi.yaml](../compose.vaapi.yaml).

```sh
ls -l /dev/dri/by-path/*-render /dev/dri/renderD*
export SQUEEZARR_RENDER_NODE=/dev/dri/renderD129  # substitute the actual node
export SQUEEZARR_RENDER_GID=$(stat -c %g "$SQUEEZARR_RENDER_NODE")
```

Map each additional approved render node at the same container path and add its numeric group if different. Device numbers may differ by machine. The older [AMD overlay](../compose.amd.yaml) retains its previous default mapping for existing installations. For NVIDIA, [compose.nvidia.yaml](../compose.nvidia.yaml) requests all exposed GPUs. To restrict the container, replace `count: all` with `device_ids` listing the permitted GPU UUIDs. The worker needs the selected GPU, NVIDIA control and UVM nodes, and matching driver GPU information under `/proc/driver/nvidia/gpus`. Never use a privileged container or bind all of `/dev`.

**Workers** lists the discovered devices and successful trials. During startup the worker tries each supported encoder at 8 bits and, except H.264, 10 bits. Each trial uses the job sandbox, then decodes two frames and checks codec, pixel format, profile and depth. Driver support varies by model and distribution. A failed trial or missing runtime leaves that combination unavailable. CPU verification remains independent. Discovery is limited to 16 devices per worker. Each hardware trial has a four-second timeout within a shared 25-second GPU budget and the 45-second startup budget. Check individual failures before relying on a GPU. Recreate the worker after driver or mapping changes.

Expand **Hardware checks that failed** on the device in **Workers**. Each failed trial identifies the encoder, bit depth and localized reason. A device-wide failure can also indicate lack of access, insufficient isolation or exhaustion of the shared probe budget. Monitor and worker versions must match. A worker sends only validated codes, such as `hevc_vaapi:10:hevc_sps_conflict`. Unknown reasons, duplicate trials and claims of both success and failure for one format fail enrollment.

| Reported condition | Action |
| --- | --- |
| Device access or isolation | Confirm the selected render node, effective worker groups, Landlock ABI and normal seccomp policy. Keep other nodes inaccessible. |
| Encoder initialization, timeout or missing tool | Verify the mapped GPU supports that format, check driver and image versions, then repeat isolated checks without competing jobs. |
| HEVC header conflict, invalid SPS, decoder, format or frame failure | Leave the failed format unavailable. Run the [physical fixture suite](testing.md#amd-physical-regression) with the same build. Never bypass verification or rely on a player remux to repair the file. |
| Storage or output limit | Check private scratch availability and the output budget. Preserve the source and use normal journal recovery. |

On AMD with `amdgpu`, HEVC uses a [video pipe and restricted remuxer](balanced-hevc.md#how-the-worker-constructs-the-output). Allow for a second reader of mixed-track sources and an extra FFmpeg process per active HEVC slot. The selected GPU, profile policy and slot accounting stay the same. Optional CPU metadata and DRM enumeration probes can fail even when the sandboxed encode succeeds. The physical checks required no permission expansion. Avoid adding access to unrelated DRM nodes or host metadata to suppress those warnings.

**Profiles** keeps custom options and the existing AMD template. For a portable profile select the output codec, bit depth and one policy. Universal profiles map every input stream, copy non-video streams and set the video format explicitly. The existing safeguards still reject unsafe cover-art conversion or incompatible output. Preview the rule and disable overlapping profiles before enabling it.

- **Auto** permits both GPU and CPU and prefers an available compatible GPU. Either is a primary assignment.
- **Hardware only** keeps the job queued until a verified device is available.
- **Prefer hardware with CPU fallback** explicitly authorizes a matching software plan. The attempt records when this happens.
- **CPU only** excludes hardware.
- **Specific backend** requires a verified implementation of that backend.
- **Specific GPU** pins the worker and device together. A missing device leaves the job queued.

Selection happens before each attempt. A busy GPU can result in immediate CPU selection only where the profile allows it. The GPU limit `SQUEEZARR_GPU_SLOTS` defaults to one per device (1–64). The worker slot count also limits total concurrency. Backends on one GPU share the same reservation, held through verification and settlement. Avoid mapping one physical GPU to multiple workers if it needs a single shared limit. Session counts track encoding, while utilization and VRAM show available device readings only. Missing readings are unknown. Check job attempts for the actual encoder, backend and device.

The monitor generates quality settings per encoder. VA-API H.264 and HEVC use QP, VA-API AV1 and VP9 and Intel Quick Sync use global quality, NVENC uses CQ, and the software presets use encoder-specific CRF. These numbers are not interchangeable. Advanced custom profiles can retain explicit compatible fallback flags. Never include hardware paths or filter expressions. Workers resolve the chosen ID locally, build the upload filter and restrict device access to the selected backend. Startup checks cover a small fixture. A specific resolution, source or driver can still fail during encoding, and the monitor independently verifies every output.

## SMB media

Use an isolated test folder first. Mount the SMB share on the Linux host, then bind the enrolled directory into the monitor. Squeezarr uses the mounted filesystem and never needs NAS credentials. Keep the SQLite catalog, monitor scratch and worker scratch on local disks. Budget space for the complete encode on scratch and for a second file alongside the original on the NAS.

1. Use SMB 3 with `cache=strict` or `cache=none`, byte-range locks and strict sync. Avoid `nobrl`, `nostrictsync` and loose caching. Use stable file IDs and the default one-second or shorter attribute and close timeouts. The monitor checks mount options and exercises exclusive creation, direct reads, file leases, locks, flushes, and no-replace renames before encoding. Unsupported operations or insufficient space can hold the whole storage group.
2. Home LAN workers must be able to create the assigned temporary file beside the source. Restrict original media changes with NAS permissions. Keep shared-spool worker media read-only. Give the monitor UID permission to read, create, rename and remove files in the test directory. Use a unique enrollment marker. Only one monitor should manage a share. Exclude other writers, including download clients and library organizers, during replacement. Locks cannot prevent all external directory changes. See [Linux file locking over SMB](https://man7.org/linux/man-pages/man2/flock.2.html).
3. Both monitor Compose files default to read-only media and disabled publication. For a first test, set these values in the monitor environment and recreate the monitor with the same Compose project.

   ```dotenv
   SQUEEZARR_MEDIA_READ_ONLY=false
   SQUEEZARR_PUBLICATION=adjacent
   ```

4. Confirm the original is unchanged and the new output plays correctly. To permit manual replacement or a profile configured for overwrite, select `SQUEEZARR_PUBLICATION=controlled`. Set `SQUEEZARR_RETENTION_DAYS` to a positive number for rollback. The default of zero removes the backup after the verified commit. Keep independent backups. Explicit deletion through the removal API remains disabled on SMB.

For Home LAN renders the worker copies its completed encode directly to the assigned private stage in the source directory. The monitor reads that file directly, checks the checksum and verifies the video before publication. For local and shared-spool encodes the monitor verifies private scratch before copying to the NAS. In both cases the writer flushes and closes the file before the monitor reopens it for direct reads. Size and SHA-256 must match the verified candidate. The monitor rechecks the source and stage before a no-replace move, then checks the installed bytes before committing. Replacement uses two moves, so the original pathname can briefly be absent. The journal and temporary backup protect that interval.

### Waiting for an SMB file lease

The monitor attempts the read lease immediately. During Home LAN adoption, stage inspection, commit, reversal, expiry and journal reconciliation, only an SMB `F_SETLEASE` failure with `EAGAIN` triggers backoff. The four waits are 1, 2, 4 and 8 seconds. This gives five attempts and at most 15 seconds of scheduled waiting per operation. Opening files, hashing them and waiting on the NAS can take longer. There is no fixed pre-commit sleep. Local files, failed advisory locks, broken leases, permission errors and failed filesystem mutations do not use this retry. The preflight challenge and monitor upload are never replayed by this policy.

During a wait the monitor releases the publication locks and handles. It reopens the enrolled directory on the same mount and repeats the applicable file proofs and checksums. A running job shows **Waiting for the SMB file lease**. Look for `smb_lease_wait` with the operation, job, attempt and delay, followed by `smb_lease_recovered`, `smb_lease_stopped` or `smb_lease_exhausted`. A wait can indicate an active writer. It does not identify which client or cache is responsible.

If acquisition times out or is cancelled with a durable staged journal, the original and stage remain in place. The monitor fences the storage group and defers reconciliation until fresh health checks pass. Reconciliation can retire a verified abandoned stage or restore a displaced original. It never resumes a forward commit. If reconciliation itself exhausts the lease budget, stop competing writers, preserve the journal and all media, and restart the monitor with the same enrollment and publication permissions to attempt recovery. Ambiguous changes still require review. A failure before adoption can leave an unjournaled private stage for inspection.

After a disconnect the monitor waits for two healthy samples at least ten seconds apart before retrying deferred recovery. It checks the durable journal against the enrolled directory and file proofs. An interrupted replacement rolls back before commit. A committed replacement resumes cleanup. Unverified partial uploads stay under their private `.squeezarr-*.stage` names and are excluded from scans. A retry starts from the source. Check available space before retrying repeatedly. If identities conflict or the mount changed, preserve all copies and inspect the journal before intervening. Never create a new enrollment marker to clear a hold.

## Offline backup and restore

Pause, drain, stop the monitor and fence every worker. Keep the old image and catalog unchanged. Run the matching binary as the catalog owner against local directories. Both output directories must be new and have existing private parents. The source may need writable SQLite sidecars. When working from immutable media, preserve the database and its sidecars together and use a separate offline copy.

```sh
squeezarr backup "$CATALOG_DIR" "$NEW_BACKUP_DIR"
squeezarr restore "$NEW_BACKUP_DIR" "$NEW_REVIEW_DIR"
```

The backup uses SQLite's backup API, checks integrity and publishes a manifest and snapshot together. Protect the manifest and backup independently. Startup also takes a snapshot before applying newer numbered migrations. A restore verifies the copied database and opens in review mode. Preserve the review marker and leave publication disabled. The database contains paths and history. A catalog snapshot does not contain media files.

For v1, follow the [offline import procedure](../cmd/squeezarr-import/README.md). Keep the frozen source and its original image, credentials and volume separate. For rollback, stop all new writers first. Reconcile every media change and unresolved journal with its owning version before considering an older database. A stale snapshot can otherwise cause repeat processing. No step here authorizes a cutover.
