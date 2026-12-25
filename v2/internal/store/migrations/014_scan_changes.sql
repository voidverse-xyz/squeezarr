-- A scan can buffer a directory entry while a publisher or remover changes
-- the same name. Keep that name fenced through the end of this scan attempt,
-- even after its journal settles or its output reservation is released.
CREATE TABLE scan_changes (
    scan_id TEXT NOT NULL REFERENCES jobs(id),
    path TEXT NOT NULL,
    PRIMARY KEY (scan_id,path)
) STRICT, WITHOUT ROWID;

CREATE TRIGGER scan_publication AFTER UPDATE OF settled_at ON publications
WHEN OLD.settled_at=0 AND NEW.settled_at>0
BEGIN
    INSERT OR IGNORE INTO scan_changes
    SELECT j.id,f.path FROM files f JOIN jobs j ON j.root_id=f.root_id
    WHERE f.id=NEW.file_id AND j.kind='scan' AND j.finished_at=0 AND j.status='running';
END;

CREATE TRIGGER scan_removal AFTER UPDATE OF settled_at ON removals
WHEN OLD.settled_at=0 AND NEW.settled_at>0
BEGIN
    INSERT OR IGNORE INTO scan_changes
    SELECT id,NEW.source FROM jobs WHERE root_id=NEW.root_id
    AND kind='scan' AND finished_at=0 AND status='running';
END;

CREATE TRIGGER scan_artifact AFTER UPDATE OF released_at ON artifacts
WHEN OLD.released_at=0 AND NEW.released_at>0
BEGIN
    INSERT OR IGNORE INTO scan_changes
    SELECT id,OLD.path FROM jobs WHERE root_id=OLD.root_id
    AND kind='scan' AND finished_at=0 AND status='running';
END;

CREATE TRIGGER scan_drain AFTER UPDATE OF status ON jobs
WHEN OLD.kind='scan' AND OLD.status='running' AND NEW.status!='running'
BEGIN
    DELETE FROM scan_changes WHERE scan_id=OLD.id;
END;

-- File actions and retention checks must remain bounded as history grows.
CREATE INDEX publications_by_file ON publications(file_id);
