# Remote worker integration test

From the `v2` directory, build the current monitor and runner image locally and run the test with Python 3 and the Docker CLI.

```sh
docker build -f Containerfile -t squeezarr-v2:lab .
python3 tests/remote/run.py
python3 tests/remote/run.py --crash
python3 tests/remote/run.py --fallback
python3 tests/remote/run.py --home --fallback --crash
```

The harness uses the exact local image ID and never pulls an image. Each run creates an internal Docker network and fresh named volumes with unique labels. All services run as UID and GID 1000. The test publishes no ports and accepts no external media, credentials or mount configuration. The passwordless API and explicit unencrypted worker transport are confined to this isolated test.

It generates a silent 480-frame H.264 fixture, starts the paused monitor without local encoding slots, checks rejection of an invalid token and admits two workers. In the default shared-spool mode, each worker reads the media at `/input`, writes only to its own `/spool` and cannot access monitor state. The monitor reads both spools and publishes adjacent output into `/data`.

With `--home`, the monitor and both workers mount one shared synthetic library. The monitor has no worker spool mount, zero local encoding slots and only 1 MiB of scratch. The workers render in separate local spools and copy only to assigned temporary paths. The monitor verifies and publishes the file. The test checks that both workers see the published output, that no hidden stage remains and that the original is unchanged. Use `--image` to select an existing local image.

The test interrupts the first worker during encoding, checks source and spool integrity, then retries through the second worker. It verifies frame count, HEVC codec, original SHA-256, cleanup and output exclusion on a second scan. Cleanup checks ownership labels before removing only the test's objects. Budget several minutes for real FFmpeg preflight, encoding and verification.

The default run sends SIGTERM. The crash run sends SIGKILL during an active encode and adds an unsigned file to the dead worker's private spool. On fresh enrollment, the worker must retire exactly its own abandoned partial and report the unsigned file for review. The crash test needs Linux file birth times, extended user attributes and advisory directory locks on that volume. A filesystem without ownership metadata can still use live cleanup. In that case the worker preserves abandoned files after a crash.

The fallback run omits GPU devices and checks that the worker reports no supported render node. The shared-spool run uses a custom QSV profile. The Home LAN run uses universal hardware-only HEVC 10-bit. Both must receive zero assignments while an independent scan completes. The harness then explicitly enables a compatible software plan, verifies the fallback flag, software encoder, backend and empty GPU ID on both attempts and checks the 10-bit HEVC output. This test needs no graphics device. Combine `--fallback` and `--crash` to exercise both paths together.

Keep at least 1.25 GiB free while testing. The harness stops and cleans up its own resources if free space on the local root filesystem drops below this threshold.
