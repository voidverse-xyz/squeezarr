# Offline v1 import rehearsal

Use a stopped, consistent Squeezarr 5.0.1 export in an isolated lab. Keep the source read-only. The command reads `settings.json`, `files.json` and `jobs.json` from one directory. Use relaxed MongoDB JSON, either one document per line or arrays. Whole-number timestamps and byte sizes are parsed exactly. BSON dumps, canonical numeric wrappers and a connection to MongoDB are outside this tool's scope.

Build the command from the v2 Go module with CGO enabled. Run it as an unprivileged account with no network and no media mounts. Use a separate private temporary directory with enough local space for the converted database and archived export. In the runtime container, override the entrypoint with `/app/squeezarr-import`. Mount the exports and mappings read-only. Provide a writable local volume owned by UID 1000 for `TMPDIR` and a fresh private directory for the review database. A small `/tmp` tmpfs can fill during a large rehearsal.

The private mappings file is a JSON array. Each item has a stable `id`, an absolute legacy prefix in `path`, a v2 `virtualPath` and an enrollment `marker`. Optional `name` and `group` default to the ID. The longest matching path component prefix wins. No mapped directory is opened. Keep the markers private.

```sh
squeezarr-import -source "$EXPORT_DIR" -roots "$MAPPING_FILE"
```

The default run rehearses conversion in a temporary database and reports counts, byte totals, eligibility changes and `manifestSha256`. It discards that temporary database on exit. Use `-private-review` only in a private terminal to see profile text, identifiers and sample discrepancies. Never post that output to shared logs.

Review all warnings, including JavaScript-to-Go regular expression differences and gaps in historical job references. Missing probes are counted separately. Historical matches are estimates and confer no authority to replace media. Resolve blockers in the owning legacy version and take a new consistent export. Repeat the rehearsal after any input change.

For an explicitly authorized lab copy, choose a new directory under an existing local parent, or an empty directory with mode 0700.

```sh
squeezarr-import -source "$EXPORT_DIR" -roots "$MAPPING_FILE" \
    -apply -target "$REVIEW_DIR" -manifest "$REVIEWED_SHA256"
```

A retry must use the same export bytes, conversion and mappings. The importer compares every archived document, root binding, file, job, embedded result and output exclusion against the reviewed projection. The manifest sidecar and transactional checkpoints protect partial targets. Preserve partial copies for investigation if a mismatch occurs. A partial import blocks monitor startup. A completed import is paused for review, with pending jobs held, historical records archived and legacy metadata unverified. No activation or cutover is performed. A separate reviewed migration is required to enable processing.
