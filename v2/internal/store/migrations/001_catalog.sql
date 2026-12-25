-- Application state lives in a single local database. All wall times are in milliseconds.
CREATE TABLE settings (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    revision INTEGER NOT NULL DEFAULT 1,
    paused INTEGER NOT NULL DEFAULT 1 CHECK (paused IN (0,1)),
    admission INTEGER NOT NULL DEFAULT 0,
    config TEXT NOT NULL CHECK(json_valid(config))
) STRICT;

CREATE TABLE roots (
    id TEXT PRIMARY KEY,
    storage_group TEXT NOT NULL,
    binding TEXT NOT NULL,
    active INTEGER NOT NULL DEFAULT 1,
    epoch INTEGER NOT NULL DEFAULT 1,
    check_seq INTEGER NOT NULL DEFAULT 0,
    trial INTEGER NOT NULL DEFAULT 0,
    checked INTEGER NOT NULL DEFAULT 0,
    checked_at INTEGER NOT NULL DEFAULT 0,
    held_reason TEXT NOT NULL DEFAULT '',
    successful_check INTEGER NOT NULL DEFAULT 0,
    available INTEGER NOT NULL DEFAULT 0,
    follow_up INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE files (
    id TEXT PRIMARY KEY,
    root_id TEXT NOT NULL REFERENCES roots(id),
    path TEXT NOT NULL,
    identity TEXT NOT NULL,
    bytes INTEGER NOT NULL CHECK (bytes >= 0),
    status TEXT NOT NULL CHECK (status IN ('pending','queued','processing','transcoded','replaced','failed','rejected','stopped','ignored')),
    reason TEXT NOT NULL DEFAULT '',
    revision INTEGER NOT NULL DEFAULT 1,
    generation INTEGER NOT NULL DEFAULT 1,
    added_at INTEGER NOT NULL,
    last_scan TEXT NOT NULL DEFAULT '',
    facts TEXT CHECK(json_valid(facts)),
    codec TEXT NOT NULL DEFAULT '',
    width INTEGER NOT NULL DEFAULT 0,
    height INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    color TEXT NOT NULL DEFAULT '',
    UNIQUE(root_id, path)
) STRICT;
CREATE INDEX files_newest ON files(added_at,id);
CREATE INDEX files_status ON files(status,added_at,id);
CREATE INDEX files_size ON files(bytes,id);
CREATE INDEX files_path ON files(path,id);

CREATE TABLE jobs (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('scan','probe','transcode')),
    root_id TEXT NOT NULL REFERENCES roots(id),
    file_id TEXT REFERENCES files(id),
    generation INTEGER NOT NULL DEFAULT 0,
    profile_id TEXT NOT NULL DEFAULT '',
    profile_revision INTEGER NOT NULL DEFAULT 0,
    plan TEXT CHECK(json_valid(plan)),
    priority INTEGER NOT NULL DEFAULT 10,
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending','running','held','waiting','succeeded','failed','cancelled','superseded','rejected')),
    reason TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    due_at INTEGER NOT NULL DEFAULT 0,
    started_at INTEGER NOT NULL DEFAULT 0,
    finished_at INTEGER NOT NULL DEFAULT 0,
    attempts INTEGER NOT NULL DEFAULT 0,
    progress REAL,
    lease TEXT,
    CHECK ((kind = 'scan') = (file_id IS NULL)),
    CHECK ((status = 'running') = (lease IS NOT NULL)),
    CHECK ((finished_at = 0) = (status IN ('pending','running','held','waiting')))
) STRICT;
CREATE UNIQUE INDEX one_scan ON jobs(root_id) WHERE kind='scan' AND finished_at=0;
CREATE UNIQUE INDEX one_active_intent ON jobs(file_id,kind,generation,profile_id) WHERE finished_at=0;
CREATE UNIQUE INDEX one_file_owner ON jobs(file_id) WHERE status='running';
CREATE INDEX dispatch ON jobs(kind,priority,created_at,id) WHERE finished_at=0;
CREATE INDEX job_page ON jobs(created_at,id);
CREATE INDEX job_status ON jobs(status,created_at,id);

CREATE TABLE attempts (
    lease TEXT PRIMARY KEY,
    job_id TEXT NOT NULL REFERENCES jobs(id),
    worker_id TEXT NOT NULL,
    epoch INTEGER NOT NULL,
    admission INTEGER NOT NULL,
    started_at INTEGER NOT NULL,
    finished_at INTEGER NOT NULL DEFAULT 0,
    outcome TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE UNIQUE INDEX active_attempt ON attempts(job_id) WHERE finished_at=0;

CREATE TABLE events (
    seq INTEGER PRIMARY KEY,
    level TEXT NOT NULL,
    code TEXT NOT NULL,
    root_id TEXT NOT NULL DEFAULT '',
    subject TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX by_scope ON events(root_id,seq);

CREATE TABLE workers (
    id TEXT PRIMARY KEY,
    paused INTEGER NOT NULL DEFAULT 0,
    name TEXT NOT NULL,
    version TEXT NOT NULL,
    last_seen INTEGER NOT NULL
) STRICT;

CREATE TABLE artifacts (
    id TEXT PRIMARY KEY,
    root_id TEXT NOT NULL REFERENCES roots(id),
    file_id TEXT NOT NULL REFERENCES files(id),
    path TEXT NOT NULL,
    role TEXT NOT NULL,
    identity TEXT NOT NULL DEFAULT '',
    released_at INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE UNIQUE INDEX reserved_name ON artifacts(root_id,path) WHERE released_at=0;
