-- The queued policy can resolve differently on a later attempt. Retain the
-- exact output plan used to verify an adjacent result for manual replacement.
ALTER TABLE attempts ADD COLUMN gpu_id TEXT NOT NULL DEFAULT '';
ALTER TABLE attempts ADD COLUMN backend TEXT NOT NULL DEFAULT '';
ALTER TABLE attempts ADD COLUMN encoder TEXT NOT NULL DEFAULT '';
ALTER TABLE attempts ADD COLUMN selected_plan TEXT CHECK(json_valid(selected_plan));
