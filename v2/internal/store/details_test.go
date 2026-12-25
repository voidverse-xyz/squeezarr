package store

import (
	"errors"
	"os"
	"testing"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
)

func TestOlderAdjacentResultIsActionableOnItsOwnPage(t *testing.T) {
	ctx := t.Context()
	f := finishedMedia(t, media.Adjacent, publication.Zero)
	// Identical timestamps exercise the ID tie break across page boundaries.
	_, err := f.db.db.Exec(`WITH RECURSIVE entries(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM entries WHERE n<51)
    INSERT INTO legacy_results(id,file_id,ordinal,profile_id,status,reason,original_bytes,output_bytes,path,recorded_at)
    SELECT printf('old%02d',n),?,n,'prior','rejected','',99,100,'',? FROM entries`, f.fileID, f.db.now()+1)
	require(t, err)
	first, err := f.db.Details(ctx, f.fileID)
	require(t, err)
	if len(first.Results) != 50 || first.Next == "" || first.Results[49].ID != "old02" {
		t.Fatal("first result page lost its boundary")
	}
	if _, err := f.db.DetailsPage(ctx, "another", first.Next); !errors.Is(err, ErrFilter) {
		t.Fatal("accepted cursor for a different source", err)
	}
	page := func() Details {
		t.Helper()
		second, err := f.db.DetailsPage(ctx, f.fileID, first.Next)
		require(t, err)
		if len(second.Results) != 2 || second.Next != "" || second.Results[0].ID != "old01" || second.Results[1].ID != f.result.ID {
			t.Fatal("old result missing from second page")
		}
		return second
	}
	item := page().Results[1]
	if !item.CanDelete || !item.CanReplace {
		t.Fatal("missing maintenance actions", item)
	}
	require(t, f.db.SetPaused(ctx, false))
	if page().Results[1].CanDelete {
		t.Fatal("pages reused stale maintenance permission")
	}
	require(t, f.db.SetPaused(ctx, true))
	op := f.authorize(t, f.preview(t, item.ID))
	_, err = f.remover(op).Remove(ctx, op.Plan())
	require(t, err)
	if data, err := os.ReadFile(f.source); err != nil || string(data) != sourceBytes {
		t.Fatal("single result removal affected source", err)
	}
	if item = page().Results[1]; item.RemovedAt == 0 || item.CanReplace || item.CanDelete {
		t.Fatal("deleted result retained actions", item)
	}
}
