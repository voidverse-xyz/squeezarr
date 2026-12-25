-- The revision protects operator edits across a lease change or retry.
-- Progress samples leave it unchanged.
ALTER TABLE jobs ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;
ALTER TABLE jobs ADD COLUMN stage TEXT NOT NULL DEFAULT ''
    CHECK(stage IN ('','inspecting','encoding','verifying','publishing'));

CREATE TRIGGER job_transition AFTER UPDATE OF status ON jobs
WHEN NEW.status<>OLD.status
BEGIN
    UPDATE jobs SET revision=revision+1,
        stage=CASE WHEN NEW.status='running' AND NEW.kind='transcode' THEN 'inspecting' ELSE '' END,
        due_at=CASE WHEN NEW.status='waiting' THEN NEW.due_at ELSE 0 END
    WHERE id=NEW.id;
END;
