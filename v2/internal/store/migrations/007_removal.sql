-- A removed file retains its historical ID. Final cleanup puts the catalog
-- row under a reserved internal name so a future discovery gets a new ID.
ALTER TABLE files ADD COLUMN removed_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE files ADD COLUMN removed_path TEXT NOT NULL DEFAULT '';
ALTER TABLE results ADD COLUMN removed_at INTEGER NOT NULL DEFAULT 0;

DROP VIEW result_history;
CREATE VIEW result_history AS
    SELECT id,file_id,job_id,profile_id,status,reason,original_bytes,output_bytes,path,recorded_at,reversed_at,removed_at
    FROM results
    UNION ALL
    SELECT id,file_id,NULL,profile_id,status,reason,original_bytes,output_bytes,path,recorded_at,0,0
    FROM legacy_results;

-- The confirmation itself is never stored. The preview binds it to the
-- exact file version, result selection, storage epoch and observed content.
CREATE TABLE removal_previews (
    token_hash TEXT PRIMARY KEY,
    file_id TEXT NOT NULL REFERENCES files(id),
    result_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    generation INTEGER NOT NULL,
    epoch INTEGER NOT NULL,
    admission INTEGER NOT NULL,
    manifest TEXT NOT NULL,
    expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX preview_expiry ON removal_previews(expires_at);

CREATE TABLE removals (
    id TEXT PRIMARY KEY,
    file_id TEXT NOT NULL REFERENCES files(id),
    root_id TEXT NOT NULL REFERENCES roots(id),
    source TEXT NOT NULL,
    result_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    generation INTEGER NOT NULL,
    phase TEXT NOT NULL,
    journal TEXT NOT NULL CHECK(json_valid(journal)),
    journal_hash TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    committed_at INTEGER NOT NULL DEFAULT 0,
    settled_at INTEGER NOT NULL DEFAULT 0,
    needs_review INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE UNIQUE INDEX one_removal ON removals(file_id) WHERE settled_at=0;
CREATE INDEX removal_recovery ON removals(id) WHERE settled_at=0;
CREATE INDEX removal_path ON removals(root_id,source) WHERE settled_at=0;
CREATE TRIGGER pause_during_removal BEFORE UPDATE OF paused ON settings
WHEN NEW.paused=0 AND EXISTS(SELECT 1 FROM removals WHERE settled_at=0)
BEGIN SELECT RAISE(ABORT,'removal_unsettled'); END;
