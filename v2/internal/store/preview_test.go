package store

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/media"
)

func previewFixture(t *testing.T, count int) (*Store, []config.Root, media.Profile) {
	t.Helper()
	db := setup(t)
	facts, err := media.ParseProbe([]byte(`{
  "format":{"format_name":"matroska,webm","size":"40000000000","duration":"600"},
  "streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1920,"height":1080,
   "pix_fmt":"yuv420p","color_transfer":"bt709","avg_frame_rate":"24/1","disposition":{"attached_pic":0}}]
 }`))
	require(t, err)
	raw, err := json.Marshal(facts)
	require(t, err)
	_, err = db.db.Exec(`WITH RECURSIVE numbered(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbered WHERE n<?)
 INSERT INTO files(id,root_id,path,identity,bytes,status,added_at,facts) SELECT
 printf('f%05d',n),'movies',printf('movies/%05d.mkv',n),printf('i%d',n),40000000000,'ignored',n,?
 FROM numbered`, count, string(raw))
	require(t, err)
	roots := []config.Root{{ID: "movies", VirtualPath: "/data"}}
	candidate := media.ProductionProfiles()[0]
	candidate.Enabled = false
	return db, roots, candidate
}

func TestPreviewInvalidationAndOverwriteConflicts(t *testing.T) {
	db, roots, p := previewFixture(t, 3)
	ctx := t.Context()
	preview := func(want int64) PreviewPage {
		t.Helper()
		page, err := db.Preview(ctx, roots, p, Filter{Limit: 2})
		require(t, err)
		if page.Total != 3 || page.Matched != want || len(page.Items) != 2 || page.Next == "" {
			t.Fatal(page)
		}
		return page
	}
	previous := preview(3)
	_, err := db.db.Exec("UPDATE files SET facts=NULL WHERE id='f00002'")
	require(t, err)
	if _, err = db.Preview(ctx, roots, p, Filter{Cursor: previous.Next, Limit: 2}); !errors.Is(err, ErrFilter) {
		t.Fatal("mixed preview pages from two catalog revisions", err)
	}
	first := preview(2)
	if first.Items[1].Reasons[0] != "unprobed" {
		t.Fatal(first)
	}
	roots[0].VirtualPath = "/other"
	_ = preview(0)
	if _, err = db.Preview(ctx, roots, p, Filter{Cursor: first.Next, Limit: 2}); !errors.Is(err, ErrFilter) {
		t.Fatal("reused preview from another path mapping", err)
	}
	roots[0].VirtualPath = "/data"
	v := Defaults()
	other := p
	other.Enabled, other.ID, other.Name = true, "overlap", "Competing"
	v.Profiles = append(v.Profiles, other)
	_, err = db.SaveSettings(ctx, v)
	require(t, err)
	conflict := preview(0)
	if conflict.Items[0].Reasons[0] != "overwrite_conflict" {
		t.Fatal(conflict.Items)
	}
	p.ID = other.ID
	_ = preview(2)
}

func TestPreviewLargeLibrary(t *testing.T) {
	if testing.Short() {
		t.Skip("50,000 row preview")
	}
	db, roots, p := previewFixture(t, 50000)
	ctx := t.Context()
	totals, err := db.Totals(ctx)
	require(t, err)
	if totals.Original != 2_000_000_000_000_000 {
		t.Fatal(totals)
	}
	started := time.Now()
	first, err := db.Preview(ctx, roots, p, Filter{Limit: 50})
	require(t, err)
	initial := time.Since(started)
	started = time.Now()
	second, err := db.Preview(ctx, roots, p, Filter{Limit: 50, Cursor: first.Next})
	require(t, err)
	t.Logf("first preview %v, second page %v", initial, time.Since(started))
	if first.Total != 50000 || first.Matched != 50000 || first.Matched != second.Matched ||
		first.Total != second.Total || second.Next == "" || len(first.Items) != 50 || len(second.Items) != 50 ||
		first.Items[49].ID != "f00050" || second.Items[0].ID != "f00051" {
		t.Fatal("bad counts or unstable pagination", first.Total, first.Matched)
	}
	if len(db.preview.entries) != 1 {
		t.Fatal("unexpected cache churn")
	}
}
