# Balanced HEVC — Compatibility & Quality

Use this disabled template for controlled trials on a disposable library. It targets a single SDR H.264 8-bit 4:2:0 video in MKV. Transfer, primaries and matrix must all be BT.709. Unknown or conflicting color, HDR metadata, HLG, Dolby Vision, HEVC, AV1, extra video tracks and attached artwork are excluded. Ordinary copied attachments such as fonts, subtitles, chapters and surround audio remain subject to the preservation checks.

## Why the previous file passed

In the reported failure, the codec configuration and a packet both defined HEVC sequence parameter set (SPS) zero. One described 1920 × 1080, the other 1920 × 1088, with neither specifying a conformance crop. The earlier monitor compared the summary dimensions and counted frames. A decoder could output 1088 lines even though that summary and the source said 1080. Matching checksums only proved faithful transfer of the faulty encode.

The previous image used FFmpeg 7.1.6. Inspection of that Debian source package confirmed that the VA-API HEVC encoder aligned its surface using the minimum coding block. A hardware implementation can require larger surface alignment. FFmpeg and the driver can then disagree about the coded extent and whether to signal padding. The [upstream fix for Mesa AMD](https://ffmpeg.org/pipermail/ffmpeg-cvslog/2024-December/146543.html) accounts for the [alignment reported by VA-API](https://github.com/FFmpeg/FFmpeg/blob/n8.1.2/libavcodec/vaapi_encode.c) when [building the HEVC sequence header](https://github.com/FFmpeg/FFmpeg/blob/n8.1.2/libavcodec/vaapi_encode_h265.c). The new Ubuntu 26.10 runtime tested here supplied FFmpeg 8.1.2, libva 2.24.1 and Mesa 26.2.4. Record the exact versions on every worker. Distribution updates can change these packages.

This is a plausible mechanism for the reported discrepancy. Confirming the production driver path would require the actual worker and driver traces. The cause of Safari's black playback remains unconfirmed. A player or remuxer can handle conflicting parameter sets differently. The synthetic hvc1 remux removed the extra SPS with this build, whereas the reported Jellyfin path retained it. Do not use remuxing as a repair. Keep or recover the original through the existing verified backup procedure. No upgrade rescans or repairs earlier results automatically.

## Why AMD can fail even with correct dimensions

A diagnostic build at `3364cd5` rejected both 1920 × 1080 AMD HEVC trials with `hevc_sps_conflict` in `spsStream.consume`. Both versions of SPS 0 described 1920 × 1088 with a bottom offset of 4 in 4:2:0 crop units, giving 1080 visible lines. Both frames decoded. The exact-package source analysis and the synthetic trace explain the remaining disagreement.

| Field | FFmpeg initialization | AMD packets |
| --- | ---: | ---: |
| SPS length in bytes | 46 | 44 |
| `max_transform_hierarchy_depth_inter` | 0 | 4 |
| `max_transform_hierarchy_depth_intra` | 0 | 4 |
| `bitstream_restriction_flag` | 1 | 0 |

- FFmpeg 8.1.2 sets the global-header flag for muxers that require it in `fftools/ffmpeg_mux_init.c`. The VA-API encoder in `libavcodec/vaapi_encode.c` creates initialization data separately from the headers submitted for an IDR picture. `vaapi_encode_h265.c` uses the reported HEVC block capabilities for transform limits. `hw_base_encode_h265.c` writes the VUI restriction flag as 1.
- Mesa 26.2.4 regenerates the VPS, SPS and PPS in `radeon_vcn_enc_encode_hevc_header` in `src/gallium/drivers/radeonsi/mm/radeon_vcn_enc.c`. In `radeon_vcn_enc_1_2.c`, `radeon_enc_write_sps_hevc` sets both transform limits to `log2_diff_max_min_luma_coding_block_size + 1`. The SPS writer in `src/gallium/drivers/radeonsi/mm/radeon_bitstream.c` clears the restriction flag. These values match the packet headers written for the actual slices. Transform limits affect decoding, so equal dimensions alone cannot make two definitions interchangeable.

### How the worker constructs the output

Only `hevc_vaapi` on a selected AMD `amdgpu` device takes this path. Preflight uses the same pipeline with two raw 1080p frames. A real job resolves stream selectors against a bounded metadata probe. A restricted hardware encoder sends selected video through a single tee/NUT slave. Direct NUT also requested global headers on this runtime. Tee keeps the encoder in packet-header mode and NUT carries timestamps. Default timing uses passthrough and the demuxer time base. No B-frame setting changes.

A second restricted FFmpeg process reads the NUT packets and stream-copies video. FFmpeg derives initialization data from the complete device-generated parameter sets. The `hevc_metadata` bitstream filter runs without edits on these tracks so the last PPS in hvcC excludes an extra zero from Annex B framing. The muxer gets other tracks, chapters and metadata from the original file in the requested order. NUT cannot transport every subtitle or attachment codec. This costs another demux of the source for mixed media, but no second video encode or intermediate video file. Check bandwidth on network storage.

The encoder receives a read-only source and a bounded anonymous pipe, with a zero regular-file size limit. Only the non-GPU muxer receives the private scratch descriptor and its normal size limit. Both run under Landlock and seccomp. A failure cancels the sibling, closes pipe ends and waits for both process groups. The monitor still validates decoded frames, compares the complete SPS digest per ID and checks the existing publication gates. The [physical tests](validation.md#amd-va-api-packet-headers) additionally compare VPS, SPS, PPS and slice references directly in the original and remuxed fixtures.

## Encoding policy

The template uses hardware-only HEVC Main 8-bit, the input resolution, passthrough timestamps and the demuxer time base. It requires at least 25% savings and enables full reference scoring. A 30–50% reduction is a goal, never a prediction. An enabled copy of the template requests overwrite, which requires controlled publication. **Test this file** always creates a separate adjacent comparison on success. A failed comparison cannot be promoted.

| Encoder control | Accepted values | Existing default | Balanced starting point |
| --- | --- | --- | --- |
| VA-API H.264 or HEVC QP | 1–51 | 24 | 26 for HEVC |
| NVENC CQ | 1–51 | 25 | 25 |
| Intel Quick Sync global quality | 1–51 | 23 | 23 |
| Software x264 or x265 CRF | 0–51 | 20 or 22 | Software excluded by this template |

These controls use different scales. Compare one encoder at a time. To test AMD, select the exact worker and VA-API device. To pin an ongoing profile, select **Specific GPU**. A pinned or hardware-only policy waits for compatible hardware. Auto authorizes either GPU or CPU. Preferred explicitly permits fallback. Custom profiles and the older 10-bit templates remain available. The API accepts typed controls under `acceleration.quality`; generated flags are validated at both ends. The monitor reconstructs the exact selected plan from the source and profile before launch.

## Verification and cost

1. The worker preflight checks 1080-line HEVC for each GPU depth through the restricted encode and decode path. The monitor independently checks the actual source and candidate. A successful worker preflight is insufficient on its own.
2. During full decoding, the monitor streams frame evidence for every video track. It checks dimensions, aspect, pixel format, color, timestamps and counts. For BT.709 preservation profiles without a requested rate change it also compares relative presentation timestamps rounded to milliseconds, including variable cadence. Strict checks can reject harmless time-base rounding differences.
3. For HEVC, a separate packet scan inspects configuration and in-band SPS units. It derives display size from coded dimensions and chroma-dependent crop units. Properly signaled padding is accepted. Missing or malformed SPS data, changing geometry, or a different definition of the same SPS ID stop publication. This conservative rule can exclude legitimate dynamically reconfigured content. The monitor never removes a fixed number of rows or resizes to conceal a disagreement.
4. Container, track order, timestamps, dimensions, audio layout, packet hashes for copied streams, chapters, attachments, color, size and source identity must still pass. Reference comparison runs only after these structural checks. The monitor reads both files under the sandbox with no writable media handle. An additional decode of each input costs CPU time and NAS bandwidth.
5. A separate 64 × 36 grayscale check compares four aligned pairs per second. It looks for sustained black output against a bright reference or a stationary output during reference motion. It tolerates matching black, titles, fades and static reference scenes. Very brief faults and subtle motion can escape this heuristic.
6. When enabled, [FFmpeg SSIM](https://ffmpeg.org/ffmpeg-filters.html#ssim) compares full-resolution frames by nearest presentation time after normalizing start timestamps and pixel format. The monitor computes a frame-weighted mean and keeps the weakest two-second window in each of up to 20 timeline sections per encoded video track. Short videos under 40 seconds use one-second windows. A final partial window counts. Memory and stored evidence are bounded. The visual comparison supports up to eight re-encoded tracks. The runtime has no libvmaf filter.
7. The starting gates are 0.94 mean and 0.88 worst window. Both must pass. Setting a threshold to zero disables that score gate. Setting both to zero records scores while retaining mandatory checks. Omitting `verification` skips SSIM. Any required evidence that cannot be obtained blocks replacement. The journal claim rechecks the saved quality decision when scoring is configured.

The original and staged file remain subject to the checksum, lease, directory, storage epoch and commit checks. Rejection retires verified temporary files through the journal. Unidentified partial transfers and ambiguous failures retain their existing recovery protections. A successfully committed result can be rolled back only while the retained backup is available.

## Migration and controlled validation

1. Build the monitor and workers from the same revision. Use isolated media roots, local scratch and a separate catalog. Preserve an offline catalog backup and independent media backups. Startup creates a pre-upgrade snapshot. Migrations 017 and 018 add attempt evidence, stage details and the trial admission fence. No existing profile is opted into SSIM. Existing typed profiles with omitted controls retain prior defaults. Older attempts lack new evidence. Upgrade all nodes together because older workers may reject the new timing options. Keep the general queue paused.
2. Start with a writable, enrolled test directory, adjacent publication and a disposable H.264 MKV with confirmed BT.709. Use existing catalog entries or prepare an isolated fixture catalog. Wait for other work to finish. Check that the worker actually lists the intended HEVC 8-bit device. Run [physical GPU checks](testing.md#1-build-and-check) first.
3. Record the source checksum and stream metadata. Open the file, choose **Test this file**, select the balanced template, the exact worker and GPU, and QP 26. Repeat on the same original with QP 27. The override is per attempt. Successful comparison names are collision-safe. The original, installed settings and pause state must remain unchanged. A test cannot resume automatically after interruption.
4. Compare bytes, savings, encoder, device, settings, mean and weak windows. Inspect those timestamps plus faces, grain, motion, shadows, credits and gradients on the intended 65-inch television. Check the first frame, seeking, audio sync, subtitle switching and chapters. Test direct play and the actual Jellyfin Safari hvc1 fragmented MP4 path. Inspect the client playback report to distinguish remux from video transcoding. [HEVC support depends on the client](https://jellyfin.org/docs/general/clients/codec-support/). Some clients will need H.264 transcoding.
5. Reject the trial if any required client shows black frames or decoding failures, even with strong scores. Require a separate decision before any replacement. For an authorized rollback rehearsal only, use controlled publication and `SQUEEZARR_RETENTION_DAYS=7` on the disposable monitor. Zero retention removes the backup after commit. Resolve pending work on the selected file explicitly before choosing **Replace**. The monitor re-verifies the adjacent copy. Roll back while paused and compare the original checksum byte-for-byte. Never enable an overlapping overwrite rule or resume the library as part of this test.

The API command is `POST /api/v2/files/{id}/test` with the current quoted file revision in `If-Match` and the standard idempotency key. Use a worker-scoped device ID returned by the monitor. An empty device ID explicitly selects software and requires a compatible policy.

```json
{
    "template": true,
    "profileId": "balanced-hevc",
    "workerId": "render-node",
    "deviceId": "replace-with-discovered-id",
    "quality": {"vaapiQp": 27}
}
```

The response provides a job ID. Check its attempts and the file's results before retrying an uncertain command. The test command never authorizes replacement.
