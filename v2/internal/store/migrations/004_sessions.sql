ALTER TABLE attempts ADD COLUMN worker_session TEXT NOT NULL DEFAULT '';
ALTER TABLE publications ADD COLUMN journal_hash TEXT NOT NULL DEFAULT '';
