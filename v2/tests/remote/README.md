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

With `--home`, the monitor enrolls the disposable root once. The workers use `HOST_IP`, `MONITOR_PORT`, `NODE_NAME` and the worker token. Each worker has an independent copy of the enrolled bytes, with different device or inode identities. One input mount is writable and the other is read-only. The monitor has no worker spool mounts. It receives each result over the worker connection, stages it in private scratch, and verifies it before publication. Use `--image` to select an existing local image.

The test interrupts the first worker during encoding, checks source and spool integrity, then retries through the second worker. It verifies frame count, HEVC codec, original SHA-256, cleanup and output exclusion on a second scan. Cleanup checks ownership labels before removing only the test's objects. Budget several minutes for real FFmpeg preflight, encoding and verification.

The default run sends SIGTERM. The crash run sends SIGKILL during an active encode and adds an unsigned file to the dead worker's private spool. On fresh enrollment, the worker must retire exactly its own abandoned partial and report the unsigned file for review. The crash test needs Linux file birth times, extended user attributes and advisory directory locks on that volume. A filesystem without ownership metadata can still use live cleanup. In that case the worker preserves abandoned files after a crash.

The fallback run checks that the sandbox reports blocked hardware access. A QSV-only profile must receive zero assignments while an independent scan completes. The harness then explicitly enables a compatible software plan, verifies the fallback flag on both attempts and checks the 10-bit HEVC output. This test needs no graphics device. Combine `--fallback` and `--crash` to exercise both paths together.

Keep at least 1.25 GiB free while testing. The harness stops and cleans up its own resources if free space on the local root filesystem drops below this threshold.
