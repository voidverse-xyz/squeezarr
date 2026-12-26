-- An import stays in review until the offline importer reconciles the
-- complete catalog against the frozen source and the operator's manifest.
ALTER TABLE legacy_import ADD COLUMN activated_at INTEGER NOT NULL DEFAULT 0 CHECK(activated_at>=0);
CREATE VIEW legacy_review AS SELECT singleton FROM legacy_import WHERE activated_at=0;
CREATE INDEX artifacts_by_file ON artifacts(file_id,role);

CREATE TRIGGER legacy_activate_once BEFORE UPDATE OF activated_at ON legacy_import
WHEN OLD.activated_at!=0 OR NEW.activated_at=0 OR OLD.phase!='complete' OR OLD.checkpoint!=''
  OR NOT EXISTS(SELECT 1 FROM settings WHERE paused=1 AND revision=1)
  OR EXISTS(SELECT 1 FROM jobs WHERE finished_at=0)
BEGIN SELECT RAISE(ABORT,'activation_blocked'); END;

DROP TRIGGER legacy_review_pause;
CREATE TRIGGER legacy_review_pause BEFORE UPDATE OF paused ON settings
WHEN NEW.paused=0 AND EXISTS(SELECT 1 FROM legacy_review)
BEGIN SELECT RAISE(ABORT,'legacy_review_required'); END;

-- Preserve v1 history exactly, but capture input facts for new v2 jobs.
DROP TRIGGER capture_job_input;
CREATE TRIGGER capture_job_input AFTER INSERT ON jobs
WHEN NEW.file_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM legacy_review)
BEGIN
    UPDATE jobs SET (input_codec,input_width,input_height,input_duration_ms,input_bytes) =
        (SELECT codec,width,height,duration_ms,bytes FROM files WHERE id=NEW.file_id)
    WHERE id=NEW.id;
END;
