-- Only groups with interrupted journals wait for filesystem reconciliation.
-- Recomputed from the durable journals at every monitor startup.
ALTER TABLE roots ADD COLUMN reconciling INTEGER NOT NULL DEFAULT 0 CHECK(reconciling IN (0,1));
