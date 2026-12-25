-- Offline imports have exactly one immutable input. A partial database
-- cannot boot a monitor. A complete import remains paused for review.
CREATE TABLE legacy_import (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    digest TEXT NOT NULL,
    manifest TEXT NOT NULL CHECK(json_valid(manifest)),
    original_pause INTEGER NOT NULL CHECK(original_pause IN (0,1)),
    phase TEXT NOT NULL CHECK(phase IN ('files','jobs','archive','complete')),
    checkpoint TEXT NOT NULL DEFAULT '',
    started_at INTEGER NOT NULL,
    completed_at INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE TRIGGER legacy_manifest_immutable
BEFORE UPDATE OF digest,manifest,original_pause ON legacy_import
BEGIN SELECT RAISE(ABORT,'immutable_import_manifest'); END;
CREATE TRIGGER legacy_manifest_required BEFORE DELETE ON legacy_import
BEGIN SELECT RAISE(ABORT,'immutable_import_manifest'); END;
CREATE TRIGGER legacy_import_incomplete BEFORE INSERT ON settings
WHEN EXISTS(SELECT 1 FROM legacy_import WHERE phase!='complete')
BEGIN SELECT RAISE(ABORT,'incomplete_legacy_import'); END;
CREATE TRIGGER legacy_review_pause BEFORE UPDATE OF paused ON settings
WHEN NEW.paused=0 AND EXISTS(SELECT 1 FROM legacy_import)
BEGIN SELECT RAISE(ABORT,'legacy_review_required'); END;

-- Original exports retain gaps and phase-specific payloads without giving
-- historical metadata any authority to modify media or grant a lease.
CREATE TABLE legacy_records (
    collection TEXT NOT NULL CHECK(collection IN ('settings','files','jobs')),
    source_id TEXT NOT NULL,
    digest TEXT NOT NULL,
    document TEXT NOT NULL CHECK(json_valid(document)),
    PRIMARY KEY(collection,source_id)
) STRICT, WITHOUT ROWID;
CREATE TRIGGER legacy_records_immutable BEFORE UPDATE ON legacy_records
BEGIN SELECT RAISE(ABORT,'immutable_legacy_record'); END;
CREATE TRIGGER legacy_records_required BEFORE DELETE ON legacy_records
BEGIN SELECT RAISE(ABORT,'immutable_legacy_record'); END;

-- v1 embedded results have no job ID. Preserve their original position and
-- any retained ID without inventing a v2 attempt, job or publication.
CREATE TABLE legacy_results (
    id TEXT PRIMARY KEY,
    file_id TEXT NOT NULL REFERENCES files(id),
    ordinal INTEGER NOT NULL,
    retained_id TEXT NOT NULL DEFAULT '',
    profile_id TEXT NOT NULL,
    status TEXT NOT NULL,
    reason TEXT NOT NULL,
    original_bytes INTEGER NOT NULL CHECK(original_bytes>=0),
    output_bytes INTEGER NOT NULL CHECK(output_bytes>=0),
    path TEXT NOT NULL,
    recorded_at INTEGER NOT NULL,
    UNIQUE(file_id,ordinal)
) STRICT;
CREATE INDEX legacy_results_by_file ON legacy_results(file_id,recorded_at);
CREATE VIEW result_history AS
    SELECT id,file_id,job_id,profile_id,status,reason,original_bytes,output_bytes,path,recorded_at,reversed_at
    FROM results
    UNION ALL
    SELECT id,file_id,NULL,profile_id,status,reason,original_bytes,output_bytes,path,recorded_at,0
    FROM legacy_results;
