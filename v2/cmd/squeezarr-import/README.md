# Offline v1 import and activation

Use a stopped, consistent Squeezarr 5.0.1 export in an isolated lab. Keep the source read-only. The command reads `settings.json`, `files.json` and `jobs.json` from one directory. Use relaxed MongoDB JSON, either one document per line or arrays. Whole-number timestamps and byte sizes are parsed exactly. BSON dumps, canonical numeric wrappers and a connection to MongoDB are outside this tool's scope.

Build the command from the v2 Go module with CGO enabled. Run it as an unprivileged account with no network and no media mounts. Use a separate private temporary directory with enough local space for the converted database and archived export. In the runtime container, override the entrypoint with `/app/squeezarr-import`. Mount the exports and mappings read-only. Provide a writable local volume owned by UID 1000 for `TMPDIR` and a fresh private directory for the review database. A small `/tmp` tmpfs can fill during a large rehearsal.

## Prepare the mapping

Run `squeezarr mappings` separately with the enrolled monitor mounts. Verify that the intended libraries are mounted before enrolling them. A single library uses `/data`. For split libraries, enroll `/data/movies` and `/data/tv` individually. Only the explicit `squeezarr enroll` command creates marker files.

```sh
(umask 077 && set -C && squeezarr mappings > "$MAPPING_FILE")
```

Keep this file private. Each JSON array entry has a stable `id`, an absolute legacy prefix in `path`, a v2 `virtualPath` and an enrollment `marker`. Optional `name` and `group` default to the ID. If the v1 container used different mount paths, adjust only `path` to match the export. The longest matching path component prefix wins. The importer never opens a mapped directory.

## Rehearse and review

```sh
squeezarr-import -source "$EXPORT_DIR" -roots "$MAPPING_FILE"
```

The default run rehearses conversion in a temporary database and reports counts, byte totals, eligibility changes and `manifestSha256`. It discards that temporary database on exit. Use `-private-review` only in a private terminal to see profile text, identifiers and sample discrepancies. Never post that output to shared logs.

Review all warnings, including JavaScript-to-Go regular expression differences and gaps in historical job references. Missing probes are counted separately. Historical matches are estimates and confer no authority to replace media. Resolve blockers in the owning legacy version and take a new consistent export. Repeat the rehearsal after any input change.

An interrupted V1 overwrite can leave a temporary file that V1 also indexed as an ignored input. The importer archives that record only when a failed overwrite job proves ownership by source path, job ID, generation and exact scratch filename. Its original document and completed probe remain in the archive. The temporary path stays excluded from discovery. A missing or conflicting owner, an active reference or independent output history blocks the import. No file on the share is removed.

For reconciliation, `fileStatus` counts all exported file records. Subtract `archiveOnlyFiles` to obtain the number of source files in the dashboard. Add `archiveOnlyBytes` to `bytes` to recover the total reported by V1. Both archive-only fields are omitted when zero. The `archiveOnlyJobs` count includes completed probes of these entries and historical global scans that cannot be assigned to one root.

For a separate review copy, choose a new directory under an existing local parent, or an empty directory with mode 0700. Use the reviewed `manifestSha256` value as `REVIEWED_SHA256`.

```sh
squeezarr-import -source "$EXPORT_DIR" -roots "$MAPPING_FILE" \
    -apply -target "$REVIEW_DIR" -manifest "$REVIEWED_SHA256"
```

A retry must use the same export bytes, conversion and mappings. The importer compares every archived document, root binding, file, job, embedded result and output exclusion against the reviewed projection. The manifest sidecar and transactional checkpoints protect partial targets. Preserve partial copies for investigation if a mismatch occurs. A partial import blocks monitor startup.

A completed import is paused for review. Pending jobs stay held, historical records stay archived and legacy metadata remains unverified. To inspect the dashboard, use the review directory as the v2 configuration directory, the same enrolled roots and `SQUEEZARR_PUBLICATION=disabled`. Review mode blocks worker connections and processing.

## Activate a verified review copy

Keep v1 and its workers stopped. Preserve the original database, frozen export and independent media backups. Stop the review monitor before running the importer again. Activation requires the same reviewed digest, export and mappings.

```sh
squeezarr-import -source "$EXPORT_DIR" -roots "$MAPPING_FILE" \
    -activate -target "$REVIEW_DIR" -manifest "$REVIEWED_SHA256"
```

Require a successful exit and `"verified": true`. Activation takes the installation lock and rechecks the complete catalog before releasing review mode in one transaction. `unresolved_media_ownership` blocks activation for a missing historical output path, a changed historical source path, inconsistent cancellation or a job with unaccounted output paths. Resolve these in v1 and repeat with a new export and target. An `already_activated` response means the target has already passed this step. Never edit the database or remove markers to bypass a check.

Start v2 on the same directory, preserving both `squeezarr-v2.db` and `squeezarr-import.json`. Root IDs, storage groups, virtual paths and enrollment markers must still match. A restored backup stays in review mode and cannot be activated with this command.

Processing starts **paused** even when v1 was running. Held jobs become superseded and pending or queued files become stopped. Review the converted profiles and root health before resuming. Keep publication disabled for the first test. A fresh scan records identities for imported files without replaying v1 work. Requeue selected files after the scan to obtain fresh probes. A profile edit may also reconsider observed ignored files. New discoveries follow normal v2 processing. Historical output exclusions stay reserved and v1 results never authorize deletion, manual replacement or rollback.
