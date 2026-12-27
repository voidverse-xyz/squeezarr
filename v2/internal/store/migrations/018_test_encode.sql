-- A test keeps the pause fence through worker cleanup, even if Stop already
-- retired its lease. A terminal test can never become a queued encode.
ALTER TABLE jobs ADD COLUMN test_state TEXT NOT NULL DEFAULT ''
    CHECK(test_state IN ('','active','finished'))
    CHECK(test_state='' OR (kind='transcode' AND manual_result='' AND
        json_extract(plan,'$.outputMode') IS 'adjacent'));
CREATE UNIQUE INDEX active_test ON jobs(test_state) WHERE test_state='active';
DROP INDEX one_active_intent;
CREATE UNIQUE INDEX one_active_intent ON jobs(file_id,kind,generation,profile_id)
    WHERE finished_at=0 AND test_state='';
