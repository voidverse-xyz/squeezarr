-- The live catalog changes on replacement, rollback or re-scan. Job history
-- must keep describing the input that was actually inspected at that time.
ALTER TABLE jobs ADD COLUMN input_codec TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN input_width INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN input_height INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN input_duration_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN input_bytes INTEGER NOT NULL DEFAULT 0;

-- Do not guess the metadata of an older generation or a legacy import.
UPDATE jobs AS j
SET (input_codec,input_width,input_height,input_duration_ms,input_bytes) =
    (f.codec,f.width,f.height,f.duration_ms,f.bytes)
FROM files AS f
WHERE j.file_id=f.id AND j.generation=f.generation
    AND (j.plan IS NOT NULL OR (j.kind='probe' AND f.facts IS NOT NULL))
    AND NOT EXISTS (SELECT 1 FROM legacy_import);

CREATE TRIGGER capture_job_input AFTER INSERT ON jobs
WHEN NEW.file_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM legacy_import)
BEGIN
    UPDATE jobs SET (input_codec,input_width,input_height,input_duration_ms,input_bytes) =
        (SELECT codec,width,height,duration_ms,bytes FROM files WHERE id=NEW.file_id)
    WHERE id=NEW.id;
END;
