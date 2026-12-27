# Test V2 on a trusted home network

One monitor serves the dashboard and render nodes on the same port. Upgrade the monitor and all render nodes to the **same V2 image**. Keep the original monitor address, published port, worker token, node names and container media paths. V1 workers cannot join V2.

Use an isolated catalog and synthetic media first. Keep the original database and its image for rollback. The monitor defaults to read-only media with publication disabled. Home LAN workers need writable media mounts to create temporary files. The [two-worker test](../tests/remote/README.md) exercises actual encoding with disposable media.

## 1. Distribute one image

Run from the V2 directory. Give each build a unique version. On the monitor, build and save the local image once.

```sh
docker build -f Containerfile --build-arg VERSION="$BUILD_VERSION" -t "$SQUEEZARR_IMAGE" .
docker image save -o "$IMAGE_ARCHIVE" "$SQUEEZARR_IMAGE"
```

Transfer the archive privately and run `docker image load -i "$IMAGE_ARCHIVE"` on each compatible worker host. Compare the image IDs with `docker image inspect --format '{{.Id}}' "$SQUEEZARR_IMAGE"`. Both templates use local images only.

## 2. Enroll the test libraries once

The monitor and workers must see the same source bytes and hidden `.squeezarr-root` file per library. Verify the intended filesystems are mounted before enrollment. Run this command only on the monitor, with two disposable test directories writable by UID 1000. It adds a different marker in each directory and preserves valid existing markers.

```sh
docker run --rm --pull never --network none --read-only --cap-drop ALL \
  --security-opt no-new-privileges \
  --mount "type=bind,src=$SQUEEZARR_MOVIES_DIR,dst=/data/movies" \
  --mount "type=bind,src=$SQUEEZARR_TV_DIR,dst=/data/tv" \
  "$SQUEEZARR_IMAGE" enroll /data/movies /data/tv
```

For a single existing `/data` bind, mount just that directory and run `enroll /data`. Use one layout consistently. A marker at `/data` takes precedence over split roots. Do not create a second enrollment on another client. Both sides must see the same shared directories. Independent copies with identical markers cannot deliver a render. Keep the catalog tied to that library. Start a new catalog for different media.

## 3. Start the monitor

Keep private environment files outside the checkout. Each host needs `SQUEEZARR_IMAGE`, `SQUEEZARR_RUNNER_TOKEN`, `SQUEEZARR_MOVIES_DIR` and `SQUEEZARR_TV_DIR`. Paths refer to local host mounts and may differ across machines. The [monitor template](../compose.home.yaml) binds loopback by default. Set `SQUEEZARR_BIND_ADDRESS` to its private LAN address for remote workers. Set `SQUEEZARR_HOST_PORT` to the existing port, default 3002. Supply a separate `SQUEEZARR_PASSWORD`, or explicitly select `SQUEEZARR_PASSWORDLESS=true` with the password unset.

```sh
docker compose --env-file "$MONITOR_ENV" -f compose.home.yaml up -d --no-build --pull never --wait
```

**Every client that can reach a passwordless dashboard has admin access.** Home mode uses unencrypted worker WebSockets on a trusted private network. Anyone observing that connection could read the worker token or job metadata. Keep the listener off public networks, port forwards and untrusted proxies. The plaintext worker checks the private or loopback address it dials, ignores proxy variables and rejects redirects. The monitor checks the connecting peer. NAT or a proxy can hide the actual sender.

## 4. Connect each render node

Keep `HOST_IP` as the private monitor address or LAN hostname without a scheme or port. Set `MONITOR_PORT` to the **published** port and `NODE_NAME` to a stable, unique name. The [worker template](../compose.home.worker.yaml) defaults to 3002. An existing worker configuration that omits the port retains the binary default of 3000. Workers need only the worker token. Never distribute the monitor admin password.

```sh
docker compose --env-file "$WORKER_ENV" -f compose.home.worker.yaml up -d --no-build --pull never --wait
```

For [hardware encoding](operations.md#hardware-encoding), first configure the approved render node and its group. Add the VA-API override for AMD, Intel Quick Sync or other DRM workers. For NVIDIA use `compose.nvidia.yaml` in its place. Keep the same overrides on future recreations.

```sh
docker compose --env-file "$WORKER_ENV" -f compose.home.worker.yaml -f compose.vaapi.yaml up -d --no-build --pull never --wait
```

The monitor template selects `SQUEEZARR_HOME_LAN=true`. On a worker, `HOST_IP` selects this mode automatically. It constructs the V2 route `/ws/runner/v2` and derives a worker ID from the node name unless `SQUEEZARR_WORKER_ID` is set. The worker keeps a private writable `/spool`. A read-only container needs a local volume at that path. The Home LAN template mounts the movie and TV directories read-write. Older Home LAN workers and monitors must be upgraded together.

### How a render reaches the monitor

1. The monitor assigns an enrolled root, a relative source path, an encoding plan and a unique hidden path beside the source. Each attempt gets a different `.squeezarr-<id>.stage` name.
2. FFmpeg reads the source through a read-only descriptor and renders into private worker storage. Only after success does the worker exclusively create the assigned file and copy the render. It flushes and closes the file before reporting its size and SHA-256. WebSocket messages carry job metadata only. There is no video transfer fallback.
3. The monitor derives the path from its own lease, checks the source, reads the staged bytes, compares size and SHA-256, and verifies the video. It alone applies rejection, adjacent output, overwrite, retention and rollback policies. It checks the file again before publication.
4. The worker removes only its own local scratch. A failed or disconnected copy may leave an unverified hidden stage. Scans exclude it and retries use fresh names. Preserve such files until the associated attempt and any recovery journal have been reviewed.

Grant each trusted render node permission to read media and create new files in the relevant folders. Use NAS ACLs to deny modification and deletion of originals wherever supported. The application opens originals read-only, but a writable bind itself grants whatever the underlying NAS account permits. Ensure the monitor can read, lease, rename and clean up the worker-created file. Use compatible UID and permission mappings on each host. Keep enough local worker storage for concurrent renders. The monitor does not receive or store another full copy for these jobs. Local encoding and manual SMB replacement can still use monitor scratch. A disconnect invalidates the assignment.

For encrypted home mode, supply the monitor TLS certificate and key as described in [operations](operations.md). Give the worker `SQUEEZARR_HOME_LAN=true`, a trusted `wss://` endpoint in `SQUEEZARR_RUNNER_URL` and no `HOST_IP`. Use a private Compose override for those settings. The original V2 shared-spool option remains available with home mode off.

## 5. Check the result

1. Confirm one dashboard, a paused queue, both storage roots, the expected image version and an idle entry for each node under Workers.
2. With publication disabled, Resume permits scans and probes. Matching transcodes can stay queued. For a disposable write test, set `SQUEEZARR_MEDIA_READ_ONLY=false` and `SQUEEZARR_PUBLICATION=adjacent` on the monitor only. With local slots set to zero, encoding requires an eligible remote worker.
3. Confirm the worker ID on the completed job, an unchanged original and one new adjacent result. Rescan and check that the result never appears as an input. Pause again.
4. To roll back a test, stop the test workers and monitor with the same Compose files and project names. Keep their volumes. Restart the old version only with its own state and after reconciling any media changes.

**Limits.** The V1 MongoDB volume cannot serve as a V2 SQLite directory. Use the [offline import and activation guide](../cmd/squeezarr-import/README.md) for a separate catalog. For mounted shares, follow the [SMB checklist](operations.md#smb-media). The monitor settings apply to both media binds. Keep NFS read-only. Verify storage behavior and the actual worker network before considering a production change. The sandbox currently supports software encoding only.

## Export a stopped V1 snapshot

The [export helper](../tools/export-v1.mjs) runs with Node in the matching v1 image. For a disposable exercise with synthetic records only, run `python3 tests/migration/run.py --v1 "$V1_IMAGE" --v2 "$SQUEEZARR_IMAGE"` from the v2 directory. It creates its own volumes and tests through a second restart.

For a separately authorized rehearsal, first verify the frozen snapshot volume name, clean shutdown and matching image. The snapshot must contain `mongodb/WiredTiger` and an empty regular `mongodb/mongod.lock`. Keep an independent backup. Select a new empty output volume writable by UID 1000 and set `COPY_SIZE` large enough for the database and MongoDB's temporary files. Check that the host can spare that memory. From the v2 directory, run

```sh
docker run -i --rm --pull never --network none --read-only \
    --user 1000:1000 --cap-drop ALL --security-opt no-new-privileges \
    --no-healthcheck --tmpfs "/tmp:size=$COPY_SIZE,mode=1777" --tmpfs /data \
    --mount "type=volume,src=$FROZEN_VOLUME,dst=/snapshot,readonly" \
    --mount "type=volume,src=$EXPORT_VOLUME,dst=/config" \
    -w /server --entrypoint node "$V1_IMAGE" --input-type=module - < tools/export-v1.mjs
```

The helper opens a temporary copy, checks counts and source metadata, and writes the three files under `export/` in the output volume. A successful run prints the three counts. If it fails, inspect the snapshot and use a new output volume. Never remove the database lock or pass a partial directory to the importer. The JSON export contains private media paths and settings.

Next, follow the [mapping, review and activation steps](../cmd/squeezarr-import/README.md). The review catalog and the original database must stay separate.
