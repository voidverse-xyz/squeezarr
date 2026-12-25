-- Preview totals are valid until the next change to the data being matched.
-- Queue progress and heartbeat updates have no effect on match results.
CREATE TABLE catalog_version (
    singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
    revision INTEGER NOT NULL
) STRICT;
INSERT INTO catalog_version VALUES(1,1);
CREATE TRIGGER catalog_insert AFTER INSERT ON files
BEGIN UPDATE catalog_version SET revision=revision+1; END;
CREATE TRIGGER catalog_update AFTER UPDATE OF path,facts,removed_at ON files
BEGIN UPDATE catalog_version SET revision=revision+1; END;
CREATE TRIGGER catalog_delete AFTER DELETE ON files
BEGIN UPDATE catalog_version SET revision=revision+1; END;
