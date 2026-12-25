package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"squeezarr/v2/internal/media"
)

func TestPriorityPreservesOverwriteOrderAndAttemptHistory(t *testing.T) {
	ctx := t.Context()
	db := setup(t)
	seed(t, db, 1)
	probe, err := db.Claim(ctx, Probe, "local")
	require(t, err)
	plans := []Candidate{
		{Plan: media.Plan{ProfileID: "replace", OutputMode: media.Overwrite}, Priority: 45},
		{Plan: media.Plan{ProfileID: "first", OutputMode: media.Adjacent}, Priority: 20},
		{Plan: media.Plan{ProfileID: "second", OutputMode: media.Adjacent}, Priority: 90},
	}
	require(t, db.CompleteProbe(ctx, *probe, media.Facts{}, 1, plans, ""))
	page, err := db.Jobs(ctx, Filter{Status: "pending"})
	require(t, err)
	if len(page.Items) != 3 {
		t.Fatal("missing jobs", page)
	}
	for _, j := range page.Items {
		if !j.CanPrioritize || j.Priority == nil || j.Stage != "" {
			t.Fatal(j)
		}
		priority := map[string]int{"replace": 0, "first": 999, "second": 1}[j.ProfileID]
		for _, invalid := range []int{-1, 1000} {
			if _, err := db.Prioritize(ctx, j.ID, j.Revision, invalid); !errors.Is(err, ErrFilter) {
				t.Fatal(err)
			}
		}
		updated, err := db.Prioritize(ctx, j.ID, j.Revision, priority)
		require(t, err)
		if updated.Revision != j.Revision+1 || *updated.Priority != priority {
			t.Fatal(updated)
		}
		if _, err := db.Prioritize(ctx, j.ID, j.Revision, 12); !errors.Is(err, ErrConflict) {
			t.Fatal("accepted stale edit", err)
		}
	}
	task, err := db.Claim(ctx, Transcode, "local")
	require(t, err)
	if task == nil || task.ProfileID != "second" {
		t.Fatal("lost priority or bypassed adjacent outputs", task)
	}
	j, err := db.Job(ctx, task.ID)
	require(t, err)
	if j.CanPrioritize || j.Stage != "inspecting" {
		t.Fatal(j)
	}
	if _, err := db.Prioritize(ctx, task.ID, j.Revision, 1); !errors.Is(err, ErrConflict) {
		t.Fatal("edited running job", err)
	}
	require(t, db.Stage(ctx, *task, Encoding))
	require(t, db.Release(ctx, *task, "admission_changed"))
	next, err := db.Claim(ctx, Transcode, "peer")
	require(t, err)
	if next == nil || next.ID != task.ID {
		t.Fatal(next)
	}
	if err := db.Stage(ctx, *task, Publishing); !errors.Is(err, ErrStale) {
		t.Fatal("stale stage update", err)
	}
	require(t, db.Stage(ctx, *next, Verifying))
	j, err = db.Job(ctx, next.ID)
	require(t, err)
	if j.Stage != "verifying" || j.Attempts != 2 {
		t.Fatal(j)
	}
	require(t, db.Retry(ctx, *next, "worker_unavailable"))
	waiting, err := db.Job(ctx, next.ID)
	require(t, err)
	if waiting.Stage != "" || waiting.DueAt == 0 || !waiting.CanPrioritize {
		t.Fatal(waiting)
	}
	edited, err := db.Prioritize(ctx, next.ID, waiting.Revision, 0)
	require(t, err)
	if edited.DueAt != waiting.DueAt {
		t.Fatal("priority edit reset a retry deadline")
	}
	first, err := db.JobAttempts(ctx, task.ID, Filter{Limit: 1})
	require(t, err)
	if first.Total != 2 || len(first.Items) != 1 || first.Items[0].WorkerID != "peer" || first.Next == "" {
		t.Fatal(first)
	}
	second, err := db.JobAttempts(ctx, task.ID, Filter{Limit: 1, Cursor: first.Next})
	require(t, err)
	if second.Total != 2 || len(second.Items) != 1 || second.Items[0].WorkerID != "local" || second.Next != "" {
		t.Fatal(second)
	}
	if _, err := db.JobAttempts(ctx, probe.ID, Filter{Limit: 1, Cursor: first.Next}); !errors.Is(err, ErrFilter) {
		t.Fatal("cursor escaped its job", err)
	}
	raw, err := json.Marshal([]Page[Attempt]{first, second})
	require(t, err)
	if strings.Contains(string(raw), task.Lease) || strings.Contains(string(raw), next.Lease) {
		t.Fatal("disclosed private lease")
	}
}

func TestMixedAdjacentResultsSettleBeforeReplacement(t *testing.T) {
	ctx := t.Context()
	db := setup(t)
	seed(t, db, 1)
	probe, err := db.Claim(ctx, Probe, "local")
	require(t, err)
	require(t, db.CompleteProbe(ctx, *probe, media.Facts{}, 1, []Candidate{
		{Plan: media.Plan{ProfileID: "adjacent", OutputMode: media.Adjacent}, Priority: 20},
		{Plan: media.Plan{ProfileID: "replace", OutputMode: media.Overwrite}, Priority: 0},
	}, ""))
	one, err := db.Claim(ctx, Transcode, "local")
	require(t, err)
	if one == nil || one.ProfileID != "adjacent" {
		t.Fatal(one)
	}
	require(t, db.Reject(ctx, *one, "min_savings", 1))
	two, err := db.Claim(ctx, Transcode, "local")
	require(t, err)
	if two == nil || two.ProfileID != "replace" {
		t.Fatal(two)
	}
	require(t, db.Reject(ctx, *two, "equal_content", 1))
	d, err := db.Details(ctx, probe.FileID)
	require(t, err)
	if d.File.Status != "rejected" || len(d.Results) != 2 {
		t.Fatal("missing aggregate rejection", d)
	}
}
