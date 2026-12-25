-- Manual replacement references a previously verified adjacent result.
-- A queued request cannot become a normal encode after a restart.
ALTER TABLE jobs ADD COLUMN manual_result TEXT NOT NULL DEFAULT '';
CREATE INDEX manual_replacements ON jobs(manual_result) WHERE manual_result!='';
