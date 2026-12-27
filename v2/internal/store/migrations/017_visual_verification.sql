-- Keep the existing stage CHECK and expose the more specific running
-- substage only until the next stage or status transition.
ALTER TABLE jobs ADD COLUMN detail_stage TEXT NOT NULL DEFAULT ''
    CHECK(detail_stage IN ('','transferring','quality'));
CREATE TRIGGER clear_detail_stage AFTER UPDATE OF status ON jobs
WHEN NEW.status<>OLD.status
BEGIN
    UPDATE jobs SET detail_stage='' WHERE id=NEW.id;
END;
ALTER TABLE attempts ADD COLUMN verification TEXT CHECK(json_valid(verification));
