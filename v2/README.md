# Squeezarr v2

A self-hosted media catalog and transcoding queue. One monitor serves the dashboard, schedules work, verifies every candidate and owns all changes to media. Local slots and separately deployed workers can encode in parallel.

**Development build for isolated testing.** The original application at the repository root remains runnable. Use a separate catalog and synthetic media. Follow the [home LAN guide](docs/home-lan.md) for the existing address, worker settings and split movie/TV mounts. Keep v1 stopped when reusing its port. Do not use this build on a live library. See the [parity register](docs/parity.md) for release blockers.

See [Balanced HEVC — Compatibility & Quality](docs/balanced-hevc.md) for the paused single-file comparison, monitor verification gates, migration and Jellyfin playback checks.

## Try a disposable encode

Run these commands from the directory containing this README. They require Linux, Docker with BuildKit and Compose v2, Python 3, and a kernel that supports the sandbox and file operations described in the [operations guide](docs/operations.md). The lab needs a local Docker engine. Leave several GiB free for image layers, compilation and fixtures.

```sh
docker build -f Containerfile -t squeezarr-v2:lab .
python3 tests/soak/run.py
python3 tests/soak/run.py --recovery
```

The first run generates a silent H.264 MKV and checks a 75-frame HEVC output, the original checksum, job ownership and duplicate scan prevention. The recovery run additionally tests replacement and rollback across a recreated monitor. Both start their own non-root, networkless Compose project with disposable volumes. Neither accepts a media path. Each run removes only its test project.

For dashboard testing, the [browser suite](tests/browser/README.md) creates a temporary catalog and opens Chromium. The [operations guide](docs/operations.md) also covers the standalone loopback dashboard, read-only enrollment, independent workers and recovery. See the [test guide](docs/testing.md) and [verification record](docs/validation.md) for commands and results.

## What happens to a file

1. The monitor checks each enrolled root and its marker. A new catalog starts paused. A startup scan and requests for the same root coalesce.
2. After resume, discovery batches eligible paths. The database excludes private files, tracked adjacent results and names touched by overlapping filesystem operations. A partial scan never proves a file disappeared.
3. A probe records stream facts and the profile decisions for that generation. Changes to matching rules reconsider ignored files. Explicit requeue requires a current file revision and a fresh source check.
4. The dispatcher checks the storage group, pause state, file ownership, worker session, codecs and scratch budget. An isolated FFmpeg process writes a private output. In Home LAN mode the worker copies the finished render to one monitor-assigned hidden file beside the source. The monitor verifies and publishes it. A lost worker has no right to publish.
5. The monitor rechecks the source, examines the staged output and enforces the plan and rejection rules. A journal records intent before filesystem changes. Adjacent outputs use collision-safe names. Controlled replacement adds a recoverable backup step.
6. Uncertain evidence blocks the affected storage group for review. A verified rollback leaves the restored source stopped. Positive retention protects the displaced copy until the original deadline and successful cleanup.

## Code map

| Location                                                                                      | Responsibility                                                                                           |
| --------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------- |
| [cmd/squeezarr](cmd/squeezarr)                                                                | Monitor, worker, health, offline backup and restore commands                                             |
| [internal/config](internal/config) and [internal/storage](internal/storage)                   | Environment validation, root enrollment, anchored file access and discovery                              |
| [internal/store](internal/store)                                                              | SQLite transactions, schema history, ownership, bounded queries, command receipts, event log and backups |
| [internal/scheduler](internal/scheduler)                                                      | Admission, pause, cancellation, retry and startup reconciliation                                         |
| [internal/media](internal/media) and [internal/engine](internal/engine)                       | Facts, matching, command plans, restricted child processes and verification                              |
| [internal/remote](internal/remote)                                                            | Authenticated worker sessions, capacity, assignments, metrics and private spool handling                 |
| [internal/publication](internal/publication)                                                  | Staging, exclusive moves, recovery, retention, rollback and removal                                      |
| [internal/httpapi](internal/httpapi) and [api/openapi.yaml](api/openapi.yaml)                 | Session handling, versioned REST contract and change notifications                                       |
| [web/src](web/src)                                                                            | React and TypeScript client, schemas, reusable components and English and Spanish text                   |
| [cmd/squeezarr-import](cmd/squeezarr-import/README.md) and [internal/legacy](internal/legacy) | Offline v1 export rehearsal, review and activation                                                       |

The Go process keeps coordination local and uses typed interfaces at executor and transport boundaries. SQLite fits the single-monitor ownership model and keeps queue and journal changes in one transaction. Static web assets ship in the same image. No external broker or database server is required.

## Integration boundaries

- Use the [v2 contract](api/openapi.yaml) for new clients. The [v1 compatibility guide](docs/compatibility.md) lists supported calls, response limits and commands requiring an upgrade.
- A fresh install preserves three built-in profiles. The enabled H.265 + AAC default writes adjacent outputs when publication is allowed. The strict Movies and TV templates are separately selected overwrite policies. Review every enabled rule before processing.
- The monitor can publish to [supported SMB 3 mounts](docs/operations.md#smb-media) and local Linux filesystems. Mounts are read-only by default in Compose. Keep the SQLite catalog and scratch storage local. Workers can opt into [verified VA-API, Intel Quick Sync and NVIDIA NVENC encoding](docs/operations.md#hardware-encoding) with portable codec and bit-depth profiles.
- Imported and restored catalogs open for review with processing disabled. The [import guide](cmd/squeezarr-import/README.md) covers separate offline activation of an independently verified v1 import. Activation preserves a pause and retires pending legacy work. Restored backups stay in review mode.
