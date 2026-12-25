-- Keep a conflicted expiry for review without starving other eligible roots.
ALTER TABLE publications ADD COLUMN retry_after INTEGER NOT NULL DEFAULT 0;
