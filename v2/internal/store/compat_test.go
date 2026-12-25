package store

import (
	"errors"
	"testing"
)

func TestCompatibilityBucketsAndPagedSavings(t *testing.T) {
	db := setup(t)
	ctx := t.Context()
	_, err := db.db.Exec(`INSERT INTO files(id,root_id,path,status,identity,bytes,added_at,removed_at) VALUES
      ('a','movies','a.mkv','transcoded','a',100,1,0),
      ('b','movies','b.mkv','replaced','b',60,2,0),
      ('c','movies','c.mkv','queued','c',20,3,0),
      ('d','movies','d.mkv','pending','d',10,4,0),
      ('gone','movies','gone.mkv','replaced','gone',500,5,50);
      INSERT INTO legacy_results(id,file_id,ordinal,profile_id,status,reason,original_bytes,output_bytes,path,recorded_at,retained_id) VALUES
      ('one','a',0,'profile','transcoded','',100,75,'a.output.mkv',10,'copy'),
      ('two','b',0,'profile','replaced','',120,90,'b.mkv',20,''),
      ('three','b',1,'profile','replaced','',90,60,'b.mkv',30,''),
      ('removed','gone',0,'profile','replaced','',1000,500,'gone.mkv',40,'')`)
	require(t, err)
	for status, n := range map[string]int64{"": 4, "done": 2, "queued": 2, "pending": 1, "transcoded": 1, "replaced": 1, "ignored": 0} {
		files, err := db.CompatFiles(ctx, CompatWindow{Page: 1, Limit: 50}, status)
		require(t, err)
		if files.Total != n || len(files.Items) != int(n) || files.Stats["done"] != 2 || files.Stats["queued"] != 2 || files.Stats["total"] != 4 {
			t.Fatalf("wrong %s bucket: %+v", status, files)
		}
		if status == "transcoded" {
			history := files.Items[0].Results
			if len(history) != 1 || history[0].Status != "done" || history[0].RetainedID != "copy" || history[0].Path != "a.output.mkv" {
				t.Fatal("v1 retained result missing")
			}
		}
	}
	totals, err := db.Totals(ctx)
	require(t, err)
	if totals.Replacements != 2 || totals.Counts["replaced"] != 1 || totals.Change != 60 || totals.Saved != 0 || totals.Original != 250 {
		t.Fatalf("historical changes conflated with verified savings: %+v", totals)
	}
	for i, when := range []int64{30, 20} {
		stats, err := db.CompatStats(ctx, CompatWindow{Page: i + 1, Limit: 1})
		require(t, err)
		if stats.Files != 4 || stats.Count != 2 || stats.Current != 190 || stats.Input != 210 || stats.Output != 150 ||
			stats.Saved != 60 || stats.Original != 250 || len(stats.Converted) != 1 || stats.Converted[0].CompletedAt != when || stats.HasMore != (i == 0) {
			t.Fatalf("incorrect replacement history: %+v", stats)
		}
	}
}

func TestCompatibilityNeverTruncatesOrRounds(t *testing.T) {
	db := setup(t)
	ctx := t.Context()
	_, err := db.db.Exec(`INSERT INTO files(id,root_id,path,status,identity,bytes,added_at)
        VALUES ('dense','movies','dense.mkv','transcoded','proof',8,1);
      WITH RECURSIVE rows(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM rows WHERE n<201)
      INSERT INTO legacy_results(id,file_id,ordinal,profile_id,status,reason,original_bytes,output_bytes,path,recorded_at)
      SELECT 'entry'||n,'dense',n,'profile','transcoded','',8,4,'result'||n,n FROM rows`)
	require(t, err)
	w := CompatWindow{Page: 1, Limit: 1}
	if _, err := db.CompatFiles(ctx, w, ""); !errors.Is(err, ErrCompatLimit) {
		t.Fatal("oversized history silently truncated", err)
	}
	_, err = db.db.Exec("UPDATE files SET bytes=? WHERE id='dense'", compatMaxBytes+1)
	require(t, err)
	if _, err := db.CompatStats(ctx, w); !errors.Is(err, ErrCompatLimit) {
		t.Fatal("unsafe integer conversion", err)
	}
	for _, bad := range []CompatWindow{{0, 50}, {-1, 2}, {1, 0}, {1, 201}} {
		if _, err := db.CompatJobs(ctx, bad); !errors.Is(err, ErrFilter) {
			t.Fatal(err)
		}
	}
}
