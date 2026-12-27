# Verification guide

See the [synthetic verification record](validation.md) for the latest results. Run from the v2 directory on an isolated Linux Docker engine. Use a dedicated local image tag and synthetic fixtures only. Never provide production environment files, media, catalog paths, ports or credentials. Run the stages in sequence on small hosts. Allow several GiB of free disk for image layers and compiler caches. The longer Python labs stop below 1,280 MiB of free space on the host root filesystem.

See [Balanced HEVC — Compatibility & Quality](balanced-hevc.md) for the paused single-file comparison, monitor verification gates, migration and Jellyfin playback checks.

## 1. Build and check

```sh
docker build -f Containerfile -t squeezarr-v2:lab .
docker build -f Containerfile --target checks -t squeezarr-v2:checks .
docker run --rm --network none --cap-drop ALL --security-opt no-new-privileges squeezarr-v2:checks
```

The optional target checks Go formatting, runs vet, compiles the Go test packages with the race detector and checks TypeScript, Prettier, web tests and the production web build. The final command executes the compiled Go tests, including opt-in FFmpeg and sandbox tests, under the runtime UID. Check all 13 package results. A separate large offline rehearsal is opt-in because of its disk and memory cost.

```sh
docker run --rm --network none --cap-drop ALL --security-opt no-new-privileges \
  -e SQUEEZARR_TEST_IMPORT_VOLUME=1 --entrypoint /checks/squeezarr-import.test \
  squeezarr-v2:checks -test.v -test.run TestLargeOfflineRehearsal -test.timeout=10m
```

The regular suite simulates different vendors and GPU limits. It exercises sandbox policy in disposable children, CPU output and fallback with synthetic media, and scheduler and worker rejection of incompatible devices. Simulation cannot establish driver compatibility.

For a physical DRM worker, set the [render node and numeric group](operations.md#hardware-encoding). Run the checks image with only the devices intended for this worker. Add `-e SQUEEZARR_TEST_AMD=1` on the previously verified AMD target to require H.264 and both HEVC depths and check device isolation. This also runs the [AMD physical regression](#amd-physical-regression) on the selected device.

```sh
docker run --rm --network none --cap-drop ALL --security-opt no-new-privileges \
  --device="$SQUEEZARR_RENDER_NODE:$SQUEEZARR_RENDER_NODE:rw" --group-add "$SQUEEZARR_RENDER_GID" \
  -e SQUEEZARR_TEST_GPU=1 --entrypoint /checks/engine.test squeezarr-v2:checks -test.v
```

### AMD physical regression

Use both opt-ins for the AMD run. This rootless Podman example uses the V2 directory as its build context. Set `SQUEEZARR_RENDER_NODE` to the single approved render device. The host user must already have read and write access. Use `--group-add keep-groups` with a supporting runtime if access depends on supplementary host groups. Check the effective container UID and device permissions. A node already accessible to UID 1000 needs no additional group.

```sh
podman build --jobs=1 --format=docker --target checks -f Containerfile -t localhost/squeezarr-v2:checks .
podman build --jobs=1 --format=docker --target release -f Containerfile -t localhost/squeezarr-v2:lab .
podman run --rm --network none --cap-drop ALL --security-opt no-new-privileges \
  --userns=keep-id --user=1000:1000 --read-only --tmpfs=/tmp:rw,nosuid,nodev,size=350m,mode=1777 \
  --device="$SQUEEZARR_RENDER_NODE:$SQUEEZARR_RENDER_NODE:rw" \
  -e SQUEEZARR_TEST_GPU=1 -e SQUEEZARR_TEST_AMD=1 localhost/squeezarr-v2:checks
```

`TestAMDMatrix` uses three-second H.264 High BT.709 motion fixtures at 24000/1001 with E-AC-3 5.1, subtitle, chapter, font attachment, title, language and disposition. The 1280 × 720 and 854 × 478 cases drop one frame in five without closing the time gaps. The other sizes are 1920 × 1080, 2560 × 1440 and 3840 × 2160. Each uses QP 26 and 27 for H.264 8-bit, HEVC Main and Main 10. The HEVC trials use the balanced thresholds and explicitly select the test depth. The installed template remains 8-bit. Allow several minutes on a small GPU.

Check every package for race warnings and failures. Inspect `TestPreflight` for the exact device and verified profiles. The HEVC checks read hvcC and length-prefixed packet NALs independently, check slice references, compare every decoded frame timeline, and verify source hashes, quality, copied packets and metadata. They repeat the header and decoded-pixel comparisons after video stream copy to hvc1 MP4 and all fragments of an fMP4 HLS playlist using `hevc_mp4toannexb`. `TestAMDVerifiedRender` forces repeated keyframes. No player or network service runs in this suite. Follow the [client checks](balanced-hevc.md#migration-and-controlled-validation) separately.

Run without the device and both opt-ins to check CPU-only behavior. Keep recovery tests intact. If a scratch filesystem produces worker ledger failures, record it and rerun with a fresh private tmpfs before attributing them to encoding.

### Other hardware

For NVIDIA replace the DRM device and group arguments with `--gpus all -e NVIDIA_DRIVER_CAPABILITIES=compute,video,utility` on an isolated test host. Check the reported IDs, drivers, codecs and depths against the intended hardware. The opt-in suite requires at least one verified encoder and checks every advertised hardware format against a synthetic movie with audio and subtitles. Confirm that software children still cannot open the mapped devices. Repeat with each worker separately, then run a mixed pool with a disposable library and exercise a pinned GPU, concurrent encodes, a missing GPU and explicit CPU fallback. Check the selected encoder and device in attempt history and compare source hashes before and after testing.

The offline rehearsal generates 50,000 historical results and output exclusions. The [browser scale test](../tests/browser/README.md) separately covers 250,000 jobs, an applied review copy and cursor navigation. Keep test binaries and browser tooling out of the release image.

For an interactive development session, use an enrolled synthetic folder and the private environment described in the [operations guide](operations.md). The optional [watch overlay](../compose.watch.yaml) rebuilds the binary and web bundle when Go, frontend or build inputs change. Use a separate Compose project and an unused loopback port.

```sh
docker compose -p squeezarr-v2-dev -f compose.yaml -f compose.watch.yaml up --build --watch monitor
```

## 2. Exercise monitor and worker failures

```sh
python3 tests/soak/run.py
python3 tests/soak/run.py --recovery
python3 tests/soak/burst.py
python3 tests/remote/run.py
python3 tests/remote/run.py --fallback --crash
python3 tests/remote/run.py --home --fallback --crash
python3 tests/migration/run.py --v1 "$V1_IMAGE" --v2 squeezarr-v2:lab
```

The monitor lab verifies the resolved configuration and volume identities before issuing commands. The recovery variant recreates only the monitor over the same disposable volumes. It requires the original SHA-256 after rollback, the restored file stopped and the displaced encode counted as retained.

The [backlog exercise](../tests/soak/burst.py) queues 130 generated H.264 MKVs with an undersized scratch mount. It restores scratch while keeping the library read-only. Only the first encode may take an attempt. The test observes two automatic health checks, restores the writable bind to that same disposable volume and waits for the queue to drain. It checks every original digest and verifies the final scan and result counts.

The [two-worker lab](../tests/remote/README.md) checks wrong-token rejection, read-only shared-spool media mounts, a private spool per worker, assignment interruption and retry. Its internal Docker network has no published port. The crash variant also checks that a stale partial with valid ownership is retired and an unrelated object survives. A fallback must be configured explicitly.

The home variant exercises legacy connection variables, a shared writable library, direct delivery, independent worker spools and a 1 MiB monitor scratch limit. The [migration lab](../tests/migration/run.py) needs a local matching V1 image. It seeds a disposable MongoDB, exports a frozen copy, compares the rehearsal and review copy, tests rejection of a wrong digest and repeated activation, then checks a paused restart with history preserved.

## 3. Test the UI and large catalogs

Follow the [browser instructions](../tests/browser/README.md). The expected outcome is clean runs with both authentication modes, a paused catalog, rejected stale commands and no unrelated filesystem changes. A failed command lookup must keep the receipt pending until the server confirms a settlement. Browser tests use test-only credentials and deliberately avoid printing response bodies or saving traces.

## 4. Monitor a sustained run

```sh
python3 tests/soak/run.py --minutes 150 --interval 120
```

The duration is a scheduling window. Cycles start at fixed offsets while the offset is inside that window. This example starts 75 cycles, with the last scheduled at minute 148. Every fifth cycle temporarily removes the marker and checks admission and recovery. Every seventh restarts the monitor. Each pass requires an unchanged source digest, exactly one new output, 75 decoded HEVC frames, a single successful attempt and no leaked running or failed jobs. Each line also reports disk headroom, resident memory and descriptor count.

The harness chooses a random project name and tears down only that project's containers and volumes. If the host stops mid-run, inspect the exact project and its mount labels before cleaning up. Preserve unexpected artifacts for investigation. Avoid global cleanup.

## Evidence and limits

| Scenario                               | Evidence                                                                                                                                                                                                                                                                                                                 |
| -------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Storage unavailable during work        | [Scheduler tests](../internal/scheduler/monitor_test.go) withdraw the marker during a probe. [Queue tests](../internal/store/jobs_test.go) exercise the burst and guard dispatch. A marker-only check cannot clear a failed publication challenge.                                                                       |
| Duplicate or stale scan results        | [Scan change tests](../internal/store/scan_changes_test.go) deliver a buffered name after overwrite and after adjacent rollback. Only one follow-up is allowed.                                                                                                                                                          |
| Verification and cancellation          | [Real engine cases](../internal/engine/integration_test.go) use restricted FFmpeg and FFprobe processes. [Pipeline cases](../internal/scheduler/interrupt_test.go) interrupt inspection, encoding and staged verification, and isolate a damaged file.                                                                   |
| Lost acknowledgments and process death | [Journal tests](../internal/store/publication_test.go) interrupt before and after phase persistence. [Process tests](../internal/store/process_test.go) kill the owning child at four critical overwrite boundaries. [Removal tests](../internal/store/delete_test.go) exercise interrupted cleanup and stale authority. |
| Retention and user actions             | [Rollback and expiry](../internal/store/retention_test.go) verify cleanup of the displaced copy only. [Paged history](../internal/store/details_test.go) checks old results and current maintenance permissions.                                                                                                         |
| Upgrade and restore                    | [Backup tests](../internal/store/backup_test.go) exercise pre-upgrade copies, outstanding WAL, interrupted restore, identity conflicts and schema checks. [Import tests](../internal/store/import_test.go) cover partial, resumed and review-only catalogs.                                                              |

A synthetic outage demonstrates behavior for the injected failure. It cannot identify the historical incident's cause or establish the behavior of an actual SMB client cache, power loss, storage firmware, a GPU driver or a remote host under load. The [parity register](parity.md) lists outstanding checks.

## Optional SMB integration checks

Choose a disposable, empty directory on a Linux SMB 3 mount. Set `SMB_TEST_DIR` to its absolute path. The test process creates and removes only its temporary subdirectories. Run the checks image built above with a private test bind. Do not use a real media or configuration directory.

```sh
docker run --rm --network none --cap-drop ALL --security-opt no-new-privileges \
  --mount "type=bind,src=${SMB_TEST_DIR:?select a disposable SMB directory},dst=/share" \
  -e SQUEEZARR_TEST_SMB_DIR=/share --entrypoint /bin/sh squeezarr-v2:checks -ec '
    /checks/publication.test -test.v -test.run "^TestSMB"
    /checks/scheduler.test -test.v -test.run "^TestRealProcessing$|^TestSMB"
  '
```

The checks cover actual FFmpeg transfers, corrupted output, changed sources, interrupted uploads, replacement and rollback. The reconnect case hides only the test marker and simulates a failed acknowledgment. It does not disconnect the host or power-cycle a NAS. Rehearse real network failures separately on disposable infrastructure.

### SMB lease regression

The normal race suite uses a virtual clock for backoff, cancellation and exhaustion. It also checks local writer exclusion, changed source and stage, missing enrollment, independent roots and permanent errors. The optional SMB command above adds two real contention cases.

- `TestSMBHomeLANLease` simulates the render handoff using a synthetic FFmpeg encode. A write descriptor on the original forces contention during automatic replacement. Check for the waiting reason without a storage epoch change, successful replacement after release and byte-identical retained rollback. The persistent case holds the writer through all five attempts, checks both files, models exhausted reconciliation and exercises restart admission.
- `TestSMBPublication/interrupted` interrupts an overwrite after moving the original, then holds its backup open for writing during reconciliation. Recovery must retry and restore the exact source.

For two-host acceptance, isolate an empty test directory on each share and use a fresh local catalog with matching monitor and worker images. Keep production libraries and configuration outside the test mounts. Use controlled replacement, positive retention and zero monitor encode slots. Record the source SHA-256, stream details, frame count and audio packet hashes. Run an uncontended job and a job with a temporary writer on the synthetic original after render delivery. Release the writer during backoff. Verify a single replacement, expected HEVC depth, unchanged frame count and audio, then pause the test queue and roll back. Compare the restored SHA-256 to the original. Repeat on each share and check for unexpected holds, private files and duplicate results.
