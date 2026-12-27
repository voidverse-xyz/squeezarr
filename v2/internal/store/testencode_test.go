package store

import (
	"encoding/json"
	"errors"
	"testing"

	"squeezarr/v2/internal/media"
)

func TestTrialFences(t *testing.T) {
	for _, which := range []string{"failed", "cancelled", "restart"} {
		t.Run(which, func(t *testing.T) {
			ctx := t.Context()
			db := setup(t)
			seed(t, db, 2)
			page, err := db.Files(ctx, Filter{})
			require(t, err)
			file := page.Items[0]
			if _, err := db.TestSource(ctx, file.ID, file.Revision); !errors.Is(err, ErrConflict) {
				t.Fatal("active queue admitted test", err)
			}
			require(t, db.SetPaused(ctx, true))
			source, err := db.TestSource(ctx, file.ID, file.Revision)
			require(t, err)
			p := media.Builtins()[0]
			plan := media.Plan{ProfileID: p.ID, OutputMode: media.Overwrite, Encoder: "libx265"}
			offer := Offer{WorkerID: "local"}
			if _, err := db.BeginTest(ctx, source, file.Revision, p, plan, offer); !errors.Is(err, ErrConflict) {
				t.Fatal("overwrite admitted", err)
			}
			plan.OutputMode = media.Adjacent
			require(t, db.SetPaused(ctx, false))
			require(t, db.SetPaused(ctx, true))
			if _, err := db.BeginTest(ctx, source, file.Revision, p, plan, offer); !errors.Is(err, ErrStale) {
				t.Fatal("stale admission", err)
			}
			source, err = db.TestSource(ctx, file.ID, file.Revision)
			require(t, err)
			task, err := db.BeginTest(ctx, source, file.Revision, p, plan, offer)
			require(t, err)
			require(t, db.Authorize(ctx, task))
			for _, kind := range []Kind{Probe, Transcode, Scan} {
				if other, err := db.Claim(ctx, kind, "peer"); err != nil || other != nil {
					t.Fatal("unrelated claim", other, err)
				}
			}
			if err := db.SetPaused(ctx, false); !errors.Is(err, ErrPending) {
				t.Fatal("resume allowed", err)
			}
			switch which {
			case "restart":
				raw, err := json.Marshal(Defaults())
				require(t, err)
				require(t, db.Start(ctx, testRoots, raw))
				for _, r := range testRoots {
					check(t, db, r.ID, "")
				}
			case "cancelled":
				results, err := db.Batch(ctx, []Selection{{ID: file.ID, Revision: file.Revision + 1}}, "stop", nil)
				require(t, err)
				require(t, results[0])
				if err := db.SetPaused(ctx, false); !errors.Is(err, ErrPending) {
					t.Fatal("premature resume during cleanup", err)
				}
				require(t, db.FinishTest(ctx, task))
			default:
				require(t, db.FailTest(ctx, task, "test_failed"))
				require(t, db.FinishTest(ctx, task))
			}
			require(t, db.SetPaused(ctx, false))
			if err := db.Current(ctx, task); !errors.Is(err, ErrStale) {
				t.Fatal("test still current", err)
			}
			if other, err := db.Claim(ctx, Transcode, "peer"); err != nil || other != nil {
				t.Fatal("test requeued", other, err)
			}
			if next, err := db.Claim(ctx, Probe, "local"); err != nil || next == nil {
				t.Fatal("unrelated queued job lost", err)
			}
		})
	}
}
