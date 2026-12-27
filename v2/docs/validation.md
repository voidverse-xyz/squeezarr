# Synthetic verification record

Follow the [test guide](testing.md) to repeat the checks. All encoding, replacement, rollback and migration exercises used generated data.

## AMD VA-API packet headers

The isolated physical checks used an AMD VanGogh GPU (AMD Custom GPU 0405), amdgpu, Mesa 26.2.4, FFmpeg 8.1.2 and Landlock ABI 11. Rootless Podman exposed one render node. UID 1000 already had read and write access. The checks image ran with dropped capabilities, no network, a read-only root and a private tmpfs. No library or production catalog was mounted.

| Restricted preflight | Baseline at `3364cd5` | Packet-derived initialization |
| --- | --- | --- |
| H.264 8-bit | Pass | High, yuv420p |
| HEVC 8-bit | `hevc_sps_conflict` | Main, yuv420p |
| HEVC 10-bit | `hevc_sps_conflict` | Main 10, yuv420p10le |

A disposable build logged the error at the actual failed trial. Both HEVC tests decoded two 1080-line frames. The [source analysis and field comparison](balanced-hevc.md#why-amd-can-fail-even-with-correct-dimensions) explain why the strict same-ID digest rejected them. AV1 and VP9 remained unavailable at both depths and reported `hardware_init`.

### Header and permission experiments

- For the aligned 1080p surface, display height was 1080 and coded height was 1088. Direct output had different definitions for SPS 0 despite the correct crop. Direct NUT also retained conflicting initialization data. With tee/NUT the device supplied the configuration. Independent parsing initially found a trailing zero on just the final hvcC PPS. Passing the copied video through the FFmpeg HEVC parser without metadata edits made the parameter sets byte-identical.
- The synthetic MKV checks compare each hvcC VPS, SPS and PPS against every corresponding NAL in the length-prefixed packets. They require the headers before the first slice, follow PPS 0 to SPS 0 to VPS 0 and check the slice references. The short-GOP case carried four copies of each. Both hvc1 stream copies retained the three configuration NALs exactly and carried zero in-band copies. The suite checks the tag, color metadata, profile, pixel format, frame count, relative presentation timeline and SHA-256 of the decoded pixels after each remux.
- A disposable trace attributed the standalone permission message to an attempted read of `/proc/cpuinfo`. The libdrm `drmGetDevice2` path tries to enumerate `/dev/dri` in `xf86drm.c`. Allowing just that directory read removed the DRM warning. Adding the CPU metadata read removed the other warning. The extracted header hashes were unchanged for both depths in all three runs. Neither grant ships. The producer has no scratch descriptor and the CPU muxer has no GPU access.

A direct comparison of the two-frame QP 24 fixtures gave the following byte lengths at both depths. The exact VPS, SPS and PPS bytes in the corrected configuration match those in the baseline hardware packets. SHA-256 over all length-prefixed video packet data stayed identical across the change for each depth.

| Location | VPS | SPS | PPS |
| --- | ---: | ---: | ---: |
| Baseline initialization | 34 | 46 | 7 |
| Baseline packets | 34 | 44 | 6 |
| Corrected initialization | 34 | 44 | 6 |
| Corrected packets | 34 | 44 | 6 |

In a separate 36-frame 1080p motion test, the native encoder reported `has_b_frames=0`. Specifying `-bf:v 0` produced identical compressed video hashes and file sizes at both QPs and depths. The trial found no compression or quality difference from the override. Keep the driver defaults and retest timing on other hardware.

### Physical measurements

The fixtures use synthetic motion and fine detail, silent E-AC-3 5.1, subtitles, a chapter and an attachment. The original file hash was checked after each case. The 8-bit HEVC template and its explicit 10-bit variant retain the 25% savings, 0.94 mean and 0.88 worst-window SSIM gates. H.264 uses an independent test profile. The quality metric uses the existing reference comparison with black and freeze checks.

All 30 combinations passed. The 854 × 478 and 1280 × 720 variable-rate cases preserved 58 frames and the remaining fractional-rate cases preserved 72. HEVC used 896 × 480 for the nonstandard size, cropping 42 pixels on the right and 2 at the bottom. The 720p, 1440p and 2160p cases needed no cropping. The 1080p x265 CRF 22 control yielded 3,162,359 bytes with mean SSIM 0.99760 and worst window 0.99745.

| Display | Source bytes | Encoder | QP | Output bytes | Saved | Mean SSIM | Worst window |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 854 × 478 | 935,038 | Main | 26 | 685,978 | 26.6% | 0.99661 | 0.99642 |
| 854 × 478 | 935,038 | Main | 27 | 653,968 | 30.1% | 0.99617 | 0.99596 |
| 854 × 478 | 935,038 | Main 10 | 26 | 689,965 | 26.2% | 0.99648 | 0.99629 |
| 854 × 478 | 935,038 | Main 10 | 27 | 657,059 | 29.7% | 0.99607 | 0.99577 |
| 854 × 478 | 935,038 | H.264 | 26 | 570,502 | 39.0% | 0.99269 | 0.99200 |
| 854 × 478 | 935,038 | H.264 | 27 | 531,259 | 43.2% | 0.99156 | 0.99062 |
| 1280 × 720 | 1,771,825 | Main | 26 | 1,256,075 | 29.1% | 0.99708 | 0.99698 |
| 1280 × 720 | 1,771,825 | Main | 27 | 1,191,348 | 32.8% | 0.99673 | 0.99661 |
| 1280 × 720 | 1,771,825 | Main 10 | 26 | 1,259,104 | 28.9% | 0.99699 | 0.99690 |
| 1280 × 720 | 1,771,825 | Main 10 | 27 | 1,196,594 | 32.5% | 0.99660 | 0.99648 |
| 1280 × 720 | 1,771,825 | H.264 | 26 | 1,007,417 | 43.1% | 0.99426 | 0.99392 |
| 1280 × 720 | 1,771,825 | H.264 | 27 | 923,740 | 47.9% | 0.99319 | 0.99280 |
| 1920 × 1080 | 4,316,284 | Main | 26 | 2,824,563 | 34.6% | 0.99720 | 0.99715 |
| 1920 × 1080 | 4,316,284 | Main | 27 | 2,658,045 | 38.4% | 0.99684 | 0.99682 |
| 1920 × 1080 | 4,316,284 | Main 10 | 26 | 2,831,573 | 34.4% | 0.99705 | 0.99702 |
| 1920 × 1080 | 4,316,284 | Main 10 | 27 | 2,664,661 | 38.3% | 0.99673 | 0.99669 |
| 1920 × 1080 | 4,316,284 | H.264 | 26 | 2,195,726 | 49.1% | 0.99452 | 0.99438 |
| 1920 × 1080 | 4,316,284 | H.264 | 27 | 1,986,940 | 54.0% | 0.99370 | 0.99357 |
| 2560 × 1440 | 7,073,574 | Main | 26 | 5,233,662 | 26.0% | 0.99757 | 0.99748 |
| 2560 × 1440 | 7,073,574 | Main | 27 | 4,924,097 | 30.4% | 0.99728 | 0.99719 |
| 2560 × 1440 | 7,073,574 | Main 10 | 26 | 5,241,674 | 25.9% | 0.99754 | 0.99745 |
| 2560 × 1440 | 7,073,574 | Main 10 | 27 | 4,941,324 | 30.1% | 0.99722 | 0.99714 |
| 2560 × 1440 | 7,073,574 | H.264 | 26 | 3,655,743 | 48.3% | 0.99513 | 0.99502 |
| 2560 × 1440 | 7,073,574 | H.264 | 27 | 3,305,838 | 53.3% | 0.99415 | 0.99403 |
| 3840 × 2160 | 16,091,233 | Main | 26 | 11,591,529 | 28.0% | 0.99753 | 0.99748 |
| 3840 × 2160 | 16,091,233 | Main | 27 | 10,800,614 | 32.9% | 0.99721 | 0.99715 |
| 3840 × 2160 | 16,091,233 | Main 10 | 26 | 11,611,117 | 27.8% | 0.99749 | 0.99744 |
| 3840 × 2160 | 16,091,233 | Main 10 | 27 | 10,827,767 | 32.7% | 0.99714 | 0.99708 |
| 3840 × 2160 | 16,091,233 | H.264 | 26 | 7,937,126 | 50.7% | 0.99484 | 0.99475 |
| 3840 × 2160 | 16,091,233 | H.264 | 27 | 7,089,186 | 55.9% | 0.99380 | 0.99372 |

QP 27 reduced the HEVC size further at each resolution, with a small SSIM decrease. The lowest HEVC savings were 25.9% and the weakest window scored 0.99577. Neither result justifies changing the template defaults.

### Regression scope

Both the release and checks targets built from the V2 Containerfile. Go formatting, vet, the TypeScript check, production web build, Prettier and 61 web tests passed. All 13 race-enabled Go packages passed with 286 top-level tests passing. The four opt-in skips were three external SMB integration checks and the large offline import rehearsal. The remote spool recovery cases passed with private tmpfs. A separate run without a render device reported no GPUs and passed 30 focused tests across the engine, media, scheduler and remote packages. No live SMB fault or production worker was exercised.

Results are specific to these short patterns. Verify a longer disposable source on each driver, including seeking through multiple segments, metadata, subtitle and audio selection, and actual Jellyfin Web playback on Safari. Inspect the client mode and server remux log, check start, seek and resume, then visually inspect motion and dark scenes. Successful FFmpeg decoding cannot establish client compatibility. Other GPU families require their own physical trials.

## Balanced HEVC staging evidence

The [balanced profile guide](balanced-hevc.md) covers the failure analysis, limitations and physical trial. The following measurements come from synthetic fixtures on Linux amd64 with FFmpeg 8.1.2. They calibrate initial regression gates and cannot predict hardware quality or client playback.

- A three-second 1920 × 1080 H.264 High 23.976 fps BT.709 fixture with E-AC-3 5.1, subtitle, attachment and chapter passed the balanced checks using an explicit x265 CRF 22 software substitute. Size fell from 4,316,278 to 3,162,353 bytes (26.7%). Mean SSIM was 0.99760 and the weakest interval scored 0.99745.
- At 320 × 180 the detailed pattern scored 0.99669, a fade 0.99241, static bars 0.99961 and matching black 1.00000. A heavily degraded CRF 51 sample scored 0.82436 and failed. Substituted black and frozen output failed independent checks. A simulated two-hour timeline retained a two-second bad interval despite a mean above 0.99.
- The provisional 0.94 mean separates these good fixtures from the degraded one and is above the reported 0.9333 diagnostic sample. That earlier measurement compensated for wrong geometry and used different sampling. It cannot serve as a directly comparable baseline. The separate 0.88 short-window floor provides headroom for difficult scenes while catching severe localized loss. Review film grain, low light and fast motion before adopting either threshold.
- Synthetic HEVC configuration and in-band SPS conflicts were rejected. Valid fractional-rate and variable-cadence Main and Main 10 fixtures passed at 1080p, with additional 720p, 1440p, 2160p and 854 × 478 coverage. The HLS test concatenates an hvc1 initialization fragment and all generated media segments, then repeats the decoder and SPS checks. This does not exercise Jellyfin or Safari.
- The single-file test ran against an isolated paused catalog, preserved the original, recorded an override, and required a separate replacement command before seven-day retention and rollback. Chromium exercised simulated AMD device selection and request data. See the AMD results above for physical encoder coverage. Television playback still needs client testing.
- The Home LAN crash lab selected a CPU fallback explicitly, verified all 480 HEVC 10-bit frames, and checked CRF and reference evidence in history. The shared-spool crash lab also preserved the original. On this host, two pre-existing worker ledger tests fail on Docker overlay scratch. The remote race suite passes with a private tmpfs scratch directory. Test the actual worker spool filesystem separately.

## SMB publication

The [SMB checks](testing.md#optional-smb-integration-checks) ran in an isolated directory on a mounted SMB 3.1.1 share with strict caching. They covered adjacent output, automatic and manual replacement, rollback, retention, policy rejection, modified input, corrupt staged data, a late collision, partial transfer and a lost acknowledgment. The release binary independently encoded a 75-frame sample, replaced it through the API and restored the original SHA-256 with the file stopped.

The disconnect test injected a transport error after moving the original, hid the enrolled test marker and restored it. The monitor waited for two healthy samples before restoring the original. Actual NAS power loss, prolonged network partitions, independent modifying clients and other NAS implementations remain untested.

## Direct Home LAN delivery

The Home LAN lab used a shared writable test library, private render-node spools, zero monitor encoding slots and 1 MiB of monitor scratch. After the first worker was killed, the second worker completed a 480-frame encode. The monitor verified the output and the original checksum. A separate shared-spool run with read-only worker media also passed.

On a mounted SMB 3.1.1 test share, the worker copied a finished render beside the source. The temporary and published filenames identified the same inode. The monitor applied an overwrite policy, restored the original byte-for-byte on rollback, and removed only the stage when a savings threshold rejected another encode. These tests used separate containers on one host. Independent NAS clients and real link outages still need testing.

## Earlier Home LAN candidate

- All 13 Go test packages passed with the race detector, media fixtures and large import enabled. There were 591 passing tests and subtests with zero skips. Formatting, vet, TypeScript, production web build and 51 web tests passed.
- The [remote lab](../tests/remote/README.md) passed in shared-spool mode and in home mode with independent copies of each input. Home mode rejected an invalid token, recovered after a worker was killed and verified 480 frames of 10-bit HEVC on retry. The original bytes and unrelated scratch entry survived. The monitor and workers had no shared output mount.
- A separate Compose trial used two enrolled folders, private scratch, an internal network and zero local encode slots. Two scans, two probes and both remote encodes succeeded. The monitor verified adjacent HEVC results of 240 and 120 frames with unchanged original bytes.
- The [migration lab](../tests/migration/run.py) exported a stopped synthetic MongoDB snapshot, matched the reviewed digest, rejected wrong and repeated activation, and preserved a paused catalog, settings and history through restart.
- Chromium passed both authentication modes and the synthetic replacement, rollback and deletion flows. These runs used a single Linux Docker host. They do not validate a second physical host, a live legacy catalog or writes on network shares.

## Earlier development baseline

The following results describe the preceding `v2-dev` package, including the longer scale and soak exercises.

| Check             | Observed result                                                                                                                                                                                               |
| ----------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Go test target    | 12 test packages, 530 passing tests and subtests, zero skips with the race detector, real media tests and large import enabled                                                                                |
| Static checks     | Go formatting, vet, TypeScript, Prettier, static web build, OpenAPI route and projection tests passed                                                                                                         |
| Web unit tests    | 51 passed, zero skipped                                                                                                                                                                                       |
| Chromium          | Password and passwordless modes, 52 synthetic files, both languages, narrow and desktop layouts, network interruption, receipt recovery, sorting, batch conflicts, settings and worker controls passed        |
| Maintenance       | Verified adjacent output, manual replacement, byte-exact rollback, displaced-copy retention, cancelled preview, single-output deletion and source deletion passed                                             |
| Worker loss       | Invalid credentials were rejected. Both graceful disconnect and forced termination recovered via another worker. Each final result decoded to 480 HEVC frames and the source digest stayed unchanged.         |
| Codec fallback    | A QSV-only plan received no lease. Explicit software fallback produced 10-bit HEVC. The restricted engine reported 16 software encoders and blocked hardware device access.                                   |
| Backup and schema | Offline backup, outstanding WAL, integrity checks, failed restore, pre-upgrade snapshot and review-only startup passed. Upgrading the large synthetic review copy preserved totals and the write restriction. |
| Compose           | Configuration validation passed for the monitor, worker, synthetic lab, development watch and the limited-scratch, read-only and recovery overlays.                                                           |

The final repeat run used two CPU cores and a 1,000 MiB container limit for the race suite. All 145 files under `api` and `internal` in the checks image matched the working tree by SHA-256. The nine packaged files under `/app`, including the monitor, importer and dashboard, matched between the runtime and checks images. The Chromium rerun used the files from that runtime.

## Read-only mount experiment

The [burst lab](../tests/soak/burst.py) used 130 distinct paths containing copies of a generated H.264 MKV. A 32 MiB scratch limit allowed 130 probes and zero encode attempts. With scratch restored and the media mount still read-only, the first publication preflight stopped admission. The other 129 jobs had zero attempts. Two automatic marker checks did not reopen the group while writes remained unavailable.

After restoring write access to that test volume, all 130 adjacent results passed the monitor's verification. All 130 source digests matched the originals. The final scan found no generated sources and there were no failed jobs. The result was repeated on the final runtime. This models a storage permission failure. It does not explain the earlier production failures or reproduce SMB cache behavior.

## Recovery regressions

- Recreating a monitor changed the kernel mount ID and initially prevented rollback on an unchanged Docker volume. The journal now persists the enrolled directory identity. The live operation checks the mount ID separately. Two final runs covered both a reused mount ID and a changed one. Each restored the original digest and retained the displaced encode. An in-operation mount change still fails the ownership check.
- A delayed scan batch could undo a verified catalog identity after an overwrite or rediscover a withdrawn adjacent result. The regression tests buffer the old observation until settlement, verify the final identity and require exactly one follow-up scan.
- A read-only startup previously converted insufficient publication authority into a permanent conflict. The new tests hold the journal across restricted restarts and then settle under the authorized mode.
- A stopped job at the inspection, encoding or staged verification boundary left the source unchanged and the stage and scratch directories clear. The process-death tests cover four critical overwrite phases in addition to lost database acknowledgments.
- A browser refresh after source deletion could still request the retired detail URL. Three consecutive isolated maintenance runs passed after closing the detail view at confirmation. The full browser suite also passed on the final runtime.

## Catalog scale

The final run generated 50,000 file documents of 40,000,000,000 bytes each and 250,000 historical jobs. The importer rehearsed the conversion in 53.2 seconds and applied a separate paused review copy in 46.1 seconds. Both reported the same manifest. Chromium displayed 1.78 PB for 2,000,000,000,000,000 bytes and passed search and paging.

Each projection returned 1,050 distinct rows across 21 pages of 50. Warm page p95 was 6.8 ms for files and 5.8 ms for jobs in that run. These are loopback HTTP observations from a memory-backed temporary filesystem with synthetic metadata. They are not production latency targets. The test reads a bounded sample and checks the exact total separately.

## Sustained processing

Three isolated runs overlapped during development. Each used its own catalog and media, one CPU limit, a 550 MiB memory limit and no network. The builds are listed separately because fixes landed between runs. The scheduled windows include the interval after the last scheduled start. Each lab exits after its final cycle.

| Lab build                 | Window  | Cycle interval | Verified outputs | Simulated outages | Monitor restarts | Peak sampled monitor RSS | Peak sampled file descriptors |
| ------------------------- | ------- | -------------- | ---------------- | ----------------- | ---------------- | ------------------------ | ----------------------------- |
| Earlier development build | 150 min | 120 s          | 75               | 15                | 10               | 30.2 MiB                 | 13                            |
| After review fixes        | 115 min | 150 s          | 46               | 9                 | 6                | 29.3 MiB                 | 13                            |
| Final build               | 90 min  | 180 s          | 30               | 6                 | 4                | 28.0 MiB                 | 13                            |

All 151 cycles completed. The harness checked one new result and one successful encode attempt per cycle, 75 decoded HEVC frames, an unchanged source digest, no failed jobs, no leaked running jobs and one source in the catalog. The labs also checked duplicate scan coalescing and durable pause state. All three projects reported successful cleanup.

Memory and file descriptors were sampled on the monitor after settlement. These numbers exclude FFmpeg processes and do not estimate peak memory while encoding. The runs used a small repeated fixture. Use separate capacity testing for real movie-length files, simultaneous workers and long retention windows.

## Interpretation

This evidence covers the exercised software and local storage behavior. Release approval still requires the [outstanding parity and deployment checks](parity.md#release-gates).
