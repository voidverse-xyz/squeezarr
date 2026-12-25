# Proposed storage, API and worker contracts

[Architecture](architecture.md) · [Baseline](baseline.md) · [Test gates](delivery.md)

## Database

One monitor holds an exclusive installation lock and owns a local SQLite file under the persistent configuration directory. Refuse network-backed database storage and a second active monitor. Use a single writer queue, short transactions, bounded read connections, foreign keys on every connection, WAL with `synchronous=FULL`, a bounded busy timeout and monitored checkpoints. No SQL transaction remains open while waiting on media or workers. Confirm the embedded SQLite runtime has the WAL-reset fix, using 3.51.3 or later on the proposed release line. See [WAL constraints and fixes — https://www.sqlite.org/wal.html](https://www.sqlite.org/wal.html), [transactions — https://www.sqlite.org/lang_transaction.html](https://www.sqlite.org/lang_transaction.html) and [synchronization — https://www.sqlite.org/pragma.html](https://www.sqlite.org/pragma.html).

The following is a logical schema. IDs are opaque stable strings, times are UTC epoch milliseconds, counters and byte sizes are 64-bit integers. Restrict JSON to versioned, validated payloads such as full probe reports, profile plans and structured evidence. Promote searchable values to typed columns. Use foreign keys with restricted deletion and a unique namespace for imported legacy IDs.

| Records                                      | Keys, ownership and required fields                                                                                                                                                                                                                                                                  |
| -------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `schema_migrations`, `imports`, `legacy_ids` | Version, checksum, application build and applied time. Import ID, source digest and counts. Unique source kind plus legacy ID maps to one destination ID per import.                                                                                                                                 |
| `settings`, `roots`                          | Singleton editable revision, pause and separate pause revision, scan extensions and interval, concurrency, retention and safety limits. Root ID, virtual prefix, local path alias, group, case policy, enrollment fingerprint and health epoch. Sensitive host paths stay in operator configuration. |
| `profiles`, `profile_versions`               | ID, built-in marker, name, enabled, priority, effective revision, creation order, immutable rule/plan/expected streams and validator version. Unique profile ID plus revision. Retain retired revisions referenced by attempts.                                                                      |
| `scans`, `files`                             | Root, scan generation, cursor, follow-up, counts, completeness, warnings. File ID, root, relative path and collision key, generation, current version, raw status, stop marker, added/processed times and revision. Unique live root plus normalized path.                                           |
| `file_versions`, `streams`, `decisions`      | File/version, identity, digest, size, observation epoch, container, bitrate, duration and raw probe. Stream facts indexed by version and track. Decision per version and profile revision, matched/excluded/unknown, reason and evidence.                                                            |
| `jobs`, `attempts`                           | Job ID, deduplication key, kind, file/version or scan, run generation, profile revision, priority, created/due times, state, cancel marker and reason. Attempt ID, job and sequence, current session and lease, expiry, stage, policy snapshot, progress, timing, cause and outcome.                 |
| `workers`, `worker_roots`, `health_scopes`   | Stable worker ID, pause, configured capacity, latest capabilities and last seen. Root alias and successful challenge epoch per worker. Scoped state, cause, failure window, next test time, successes, trial owner and revision. Live connections remain ephemeral.                                  |
| `artifacts`, `publications`                  | Owner, root, unique reserved relative name, role, expected and observed identities, size, writer settlement, state and expiry. Operation ID, file, attempt or manual action, old/new versions, stage, backup, phase, decision and cleanup. Persist exclusions through retries and restart.           |
| `results`, `events`, `totals`                | Immutable result per attempt or imported history entry including retained ID, input/output sizes, filter, time and artifact. Monotonic event sequence, codes and scoped references. Transactional counters for current, saved, retained and staged bytes with rebuild from authoritative records.    |
| `commands`, `bulk_items`                     | Unique principal plus idempotency key, request hash, operation ID, state and response. Bulk selection binds file ID, expected revision, action and per-item outcome. No credential material.                                                                                                         |

### Constraints and transitions

Use [partial uniqueness — https://www.sqlite.org/partialindex.html](https://www.sqlite.org/partialindex.html) for active ownership. These illustrative constraints express the minimum invariants. Mark an attempt settled only when its authority is revoked and filesystem effects are safely isolated.

```sql
CREATE UNIQUE INDEX one_live_intent ON jobs(dedupe_key) WHERE finished_at IS NULL;
CREATE UNIQUE INDEX one_current_attempt ON attempts(job_id) WHERE settled_at IS NULL;
CREATE UNIQUE INDEX one_file_owner ON attempts(file_id)
    WHERE file_id IS NOT NULL AND settled_at IS NULL;
CREATE UNIQUE INDEX one_publication ON publications(file_id) WHERE closed_at IS NULL;
CREATE UNIQUE INDEX one_path_owner ON artifacts(root_id, path_key) WHERE released_at IS NULL;
CREATE INDEX dispatch_order ON jobs(state, priority, due_at, created_at, id);
CREATE INDEX library_page ON files(status, added_at DESC, id DESC);
CREATE INDEX recent_events ON events(scope_id, seq DESC);
```

- Encode dedupe tuples unambiguously. Scan uses root. Probe uses file version and run generation. Transcode adds profile ID and revision. Ordinary scans reuse an existing terminal decision for the same fingerprint. Only an explicit retry or relevant new version creates fresh eligibility. Keep a unique history key per generation to prevent completed work being recreated concurrently.
- Serialize the file command, mutation of its job and append of its event in one transaction. Check live source and artifact paths against each other under the same writer before reservations. Include manual publication, deletion and rollback in the same exclusion checks as scheduler claims. A file with unsettled publication cannot be assigned.
- Claim with a checked state update and insert attempt, lease, reservations and history together. On result, require current job state, generation, worker session, lease ID, attempt, expiry and path reservation to match. Zero affected rows means stale. Keep a completed receipt for duplicate acknowledgements. Commit result, file projection, counters and event once.
- Persist milestones immediately. Coalesce ordinary progress writes to at most one per active attempt every five seconds. Store detailed terminal history independently of live metrics. Prune bounded telemetry and expired command receipts only after settlement. Unresolved evidence, imported history, retained copies and stops survive pruning.
- Query projected columns with keyset pagination on a stable sort tuple ending in ID. Index supported filters, root/path, history by file and current worker leases. Use a search index for text where scale requires it. Inspect plans on the 50,000-file fixture. Keep raw probes and complete histories on detail endpoints.

## HTTP operations

The existing route inventory comes from `backend/routes/index.js:23–32`, its eight resource routers and `shared/response.js`. Legacy paths below are relative to `/api`. Proposed paths are relative to `/api/v2`. Preserve legacy status and envelope semantics in a compatibility adapter for bounded operations. Only health, liveness, session negotiation and login/logout bypass the general admin middleware. Protected operations require the existing bearer-session model or explicitly enabled full passwordless access. Validate session state on logout. Remote workers authenticate independently.

| Legacy operation                                                            | Proposed operation and contract                                                                                                                                                                                                                                                   |
| --------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `GET /health`                                                               | `GET /health` returns 200 or 503 with coarse readiness. Add `GET /live` for process health and protected `GET /system` for detailed component, storage and processing capacity. A storage hold must leave diagnostics accessible.                                                 |
| `POST /auth/login`, `GET /auth/session`, `POST /auth/logout`                | Same suffixes. Password body only for login. Preserve 12 h session expiry, revocation and invalidation on restart. Five failed attempts per client per 15 minutes, 429 with retry time. Passwordless session exposes mode without returning a secret.                             |
| `GET /files?status&page&limit`                                              | `GET /files` supports status/bucket, root, text, codec, profile, sort and cursor. `GET /files/{id}` includes current version, reasons, operation and permitted actions. Page results, streams and history separately.                                                             |
| `POST /files/stop`, `POST /files/requeue`                                   | `POST /files/{id}/stop` or `/requeue` with expected revision. Return an operation ID and settlement status. Preserve stop precedence.                                                                                                                                             |
| `POST /files/delete`, `POST /files/output`, `POST /files/replace`           | `POST /files/{id}/delete`, `POST /results/{id}/delete-output` or `/replace`. Translate legacy file ID and setting/retained ID to one exact result. Require a confirmed scope and revalidation. Add `POST /publications/{id}/rollback` when an original is retained.               |
| `GET /jobs?limit`                                                           | `GET /jobs`, `GET /jobs/{id}`, `GET /jobs/{id}/attempts`. Filter by kind, status, reason, worker, time or file. Include priority, due time, stage, retry count and evidence. `PATCH /jobs/{id}` edits waiting priority only.                                                      |
| `GET /runners`, `POST /runners/pause`                                       | `GET /workers`, `PUT /workers/{id}/pause` with a boolean. Include last contact, health, metrics, mappings and capability reasons. `POST /workers/{id}/check` and `POST /roots/{id}/check` request preflight.                                                                      |
| `GET /settings`, `PUT /settings`                                            | Preserve complete revisioned read/save. Return applied revision or current snapshot on conflict. Include built-in toggles and custom profiles. `POST /profiles/preview` validates a draft and pages decisions at a fixed revision. Legacy writes cannot erase unsupported fields. |
| `GET /actions/processing`, `POST /actions/processing`, `POST /actions/scan` | `GET /processing`, `PUT /processing` with literal paused boolean and `POST /scans` with optional root ID. Return scan ID, coalesced indicator and follow-up state.                                                                                                                |
| `GET /stats`                                                                | `GET /stats` returns counters and trends. `GET /stats/replacements` pages details. Preserve original-size estimate as current source bytes plus replaced input minus output. Show physical retained-copy costs independently.                                                     |
| New                                                                         | `GET /events` streams changes. `GET /logs` provides paged search. `POST /bulk/preview` snapshots a selection. `POST /bulk` executes the confirmed selection. `GET /operations/{id}` reports reconciliation and per-item progress.                                                 |

The current `/stats` sends every conversion. Requiring an unbounded response conflicts with the large-library goal. Keep legacy totals and indicate explicit pagination for large histories. Document this compatibility change. Preserve old UI routes and mapping. Never silently truncate or downgrade rich configurations. Return a clear upgrade-required response if a legacy action cannot express a safe confirmation or new policy.

### Request semantics

- Validate exact fields and ranges. Reject unknown operation fields, malformed booleans, unsupported sort keys, oversized bodies and unsafe paths. Proposed limits are 1 MiB JSON, page size 50 by default and 200 maximum, and at most 500 explicit IDs per bulk command. Larger selections use an expiring server-side snapshot. Scope cursors to filters, sort, revision and caller. Return a restart hint for expired cursors.
- Require `Idempotency-Key` on commands and `If-Match` for mutable resources. Bind to actor, route, target and normalized request. Repeated matching commands return the original receipt. A mismatched payload conflicts. Retain receipts for at least 24 h and until settlement. On timeout query the operation or reconcile fresh state before another action. Never replay an ambiguous destructive write automatically.
- Use 200 for synchronous success, 202 for accepted work, 400 for invalid syntax, 401/403 for authorization, 404 for unknown IDs, 409 for ownership or revision conflict, 413 for size, 422 for invalid policy, 429 for throttling and 503 for unavailable dependencies. Return stable localized codes, scope, retryability and correlation ID. Avoid stack traces, raw tool output and credentials.
- A confirmation binds action, exact target IDs and versions, plan hash, counts, affected bytes and expiry. Skip changed members with explicit reasons. Offer bulk stop and requeue first. Require separate confirmation for destructive operations. Record partial completion.
- Enforce same-origin browser operations, explicit JSON content type, host validation and origin checks for mutations, including passwordless mode. Passwordless grants full network-reachable admin privileges. Warn clearly on activation. Keep secrets in operator-managed environment or secret files. Require encrypted transport across untrusted links. Rate-limit authentication, commands and expensive previews independently.

Example accepted stop for a currently owned job on a passwordless lab monitor. A later operation lookup establishes settlement.

```http
POST /api/v2/files/file-7/stop HTTP/1.1
Host: monitor.example
Content-Type: application/json
If-Match: "17"
Idempotency-Key: synthetic-stop-7

{}
```

```json
{
    "success": true,
    "output": "stop_requested",
    "data": { "operationId": "op-8", "state": "cancelling", "revision": 18 }
}
```

Example paged response for an unavailable root. All wire-level byte counters are decimal strings to preserve exact values.

```json
{
    "success": true,
    "output": "files_listed",
    "data": {
        "items": [
            {
                "id": "file-7",
                "status": "queued",
                "bytes": "4398046511104",
                "hold": { "scope": "root-3", "code": "source_visibility_lost", "retryable": true }
            }
        ],
        "nextCursor": null,
        "sequence": 42
    }
}
```

Read the initial page and event sequence consistently. Subscribe via authenticated streaming fetch from that sequence. Events include sequence, schema version, kind, resource ID, revision, stage and bounded progress. Discard duplicates. Refresh the visible scope after a gap, expired sequence or reconnect. Use bounded send queues and a five-second polling fallback with stale indicators. Browser memory tracks the visible page and selected details only.

## Worker protocol

Use `/ws/runner/v2` on the same listener with TLS for remote connections and an independent bearer header. Allow a local private transport. Never put tokens in URLs, logs or error events. Reject legacy raw-command frames, incompatible major versions, duplicate active identities and expired sessions. See [OWASP WebSocket guidance — https://cheatsheetseries.owasp.org/cheatsheets/WebSocket_Security_Cheat_Sheet.html](https://cheatsheetseries.owasp.org/cheatsheets/WebSocket_Security_Cheat_Sheet.html).

| Direction        | Messages and fields                                                                                                                                                                                                            |
| ---------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Worker → monitor | `hello` supplies stable ID, build, supported protocol range, limits, capabilities and mapping IDs. `heartbeat` includes sequence, active lease IDs, CPU, memory, device, free space and capacity.                              |
| Monitor ↔ worker | `welcome` fixes protocol, session epoch and heartbeat interval. `challenge` and `proof` verify enrolled storage and scratch using random nonces, role IDs and digests. `ready` follows successful preflight.                   |
| Monitor → worker | `offer` binds job, attempt, lease, session, TTL, version, root ID, relative source, digest, allocated scratch ID, typed plan and capability requirements. `renew`, `cancel`, `drain` and `receipt` include ownership evidence. |
| Worker → monitor | `ack` or `decline` with reason, `progress` with frame, FPS, speed, media time and bytes, `result` with exit category, closed scratch ID, size and digest, or `cancelled` with process settlement.                              |

Validate envelopes and message-specific schemas before use. Limit control messages to 256 KiB, bound telemetry to one update per second per slot and serialize lease decisions. A heartbeat cannot renew an expired or revoked lease. Expired workers stop execution locally. A reconnect uses a new session with bounded exponential backoff. Progress is advisory. Results never name a destination, instruct the monitor to delete a file or bypass independent verification. The old runner protocol is intentionally incompatible.
