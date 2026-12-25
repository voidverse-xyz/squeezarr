-- A job's execution details belong to its last attempt. Start each with clean
-- counters so a retry never inherits another worker's reported progress.
ALTER TABLE jobs ADD COLUMN worker_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN fps REAL NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN speed REAL NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN eta_seconds INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN fallback TEXT CHECK(json_valid(fallback));
ALTER TABLE attempts ADD COLUMN fallback INTEGER NOT NULL DEFAULT 0;
ALTER TABLE attempts ADD COLUMN retryable INTEGER NOT NULL DEFAULT 0;
CREATE INDEX jobs_by_file ON jobs(file_id, generation) WHERE finished_at=0;

-- Keep one record per transaction. Blocks further changes to this file even
-- after a restart or a cancelled request until reconciliation is complete.
CREATE TABLE publications (
    id TEXT PRIMARY KEY,
    file_id TEXT NOT NULL REFERENCES files(id),
    job_id TEXT NOT NULL REFERENCES jobs(id),
    lease TEXT NOT NULL REFERENCES attempts(lease),
    phase TEXT NOT NULL,
    journal TEXT NOT NULL CHECK(json_valid(journal)),
    claimed INTEGER NOT NULL DEFAULT 0,
    committed_at INTEGER NOT NULL DEFAULT 0,
    settled_at INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    reversed_by TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE UNIQUE INDEX one_publication ON publications(file_id) WHERE settled_at=0;
CREATE INDEX publications_by_job ON publications(job_id);
CREATE INDEX retention ON publications(expires_at) WHERE expires_at>0;

CREATE TABLE results (
    id TEXT PRIMARY KEY,
    file_id TEXT NOT NULL REFERENCES files(id),
    job_id TEXT NOT NULL REFERENCES jobs(id),
    profile_id TEXT NOT NULL,
    status TEXT NOT NULL,
    reason TEXT NOT NULL,
    original_bytes INTEGER NOT NULL,
    output_bytes INTEGER NOT NULL,
    path TEXT NOT NULL DEFAULT '',
    recorded_at INTEGER NOT NULL,
    reversed_at INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX results_by_file ON results(file_id, recorded_at);
