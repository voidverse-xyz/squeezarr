-- A pending receipt survives crashes. Until reconciliation, reject replays
-- rather than executing a command whose effect may already have committed.
CREATE TABLE commands (
    id TEXT PRIMARY KEY,
    digest TEXT NOT NULL,
    started_at INTEGER NOT NULL,
    status INTEGER,
    response BLOB
) STRICT;
CREATE INDEX command_age ON commands(started_at) WHERE status IS NOT NULL;
