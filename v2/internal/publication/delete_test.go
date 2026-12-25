package publication

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
)

type deletionFixture struct {
	*fixture
	remover    Remover
	plan       RemovalPlan
	latest     RemovalJournal
	failBefore string
	failAfter  string
}

func deletionTest(t *testing.T) *deletionFixture {
	t.Helper()
	f := newFixture(t)
	f.adjacent()
	first := f.complete()
	second := f.complete()
	f.write("library/unrelated", "keep")
	d := &deletionFixture{fixture: f}
	d.plan = RemovalPlan{
		RootID: first.RootID, DirectoryID: first.DirectoryID, Source: first.Source, Original: first.Original,
		Items: []RemovalItem{
			{ResultID: first.ID, Path: first.Destination, Proof: first.Output},
			{ResultID: second.ID, Path: second.Destination, Proof: second.Output},
			{Path: first.Source, Proof: first.Original},
		},
		Vacant: []string{first.Stage, second.Stage},
	}
	d.remover = Remover{Root: f.publisher.Root, Controlled: true, Save: func(ctx context.Context, j RemovalJournal) error {
		point := fmt.Sprintf("%s/%d", j.Phase, j.Index)
		if point == d.failBefore {
			return interrupted
		}
		d.latest = j
		if point == d.failAfter {
			return interrupted
		}
		return nil
	}}
	return d
}

func (d *deletionFixture) restart() {
	d.t.Helper()
	d.failBefore, d.failAfter = "", ""
	if d.latest.ID == "" {
		return
	}
	j, err := d.remover.Reconcile(d.t.Context(), d.latest)
	if err != nil {
		d.t.Fatalf("restart from %s/%d: %v", d.latest.Phase, d.latest.Index, err)
	}
	if j.Phase != RemovalClean && j.Phase != RemovalRolledBack {
		d.t.Fatal(j.Phase)
	}
	if _, err := d.remover.Reconcile(d.t.Context(), d.latest); err != nil {
		d.t.Fatal(err)
	}
}

func (d *deletionFixture) checkScope(removed bool) {
	d.t.Helper()
	for i, item := range d.plan.Items {
		if removed {
			d.missing(item.Path)
		} else if item.ResultID == "" {
			d.check(item.Path, originalData)
		} else {
			d.check(item.Path, encodedData)
		}
		if d.latest.ID != "" {
			d.missing(d.latest.private(i))
		}
	}
	d.check("library/unrelated", "keep")
}

func TestRemovalPreviewAndOneSelectedOutput(t *testing.T) {
	d := deletionTest(t)
	ctx := t.Context()
	second := d.plan.Items[1]
	d.plan.ResultID = second.ResultID
	d.plan.Items = []RemovalItem{second}
	d.plan.Original.Digest = ""
	d.plan.Original.Stable = ""
	checked, err := d.remover.Inspect(ctx, d.plan)
	if err != nil {
		t.Fatal(err)
	}
	if d.latest.ID != "" || !validProof(checked.Original) {
		t.Fatal("preview did not bind source proof")
	}
	j, err := d.remover.Remove(ctx, d.plan)
	if err != nil || j.Phase != RemovalClean {
		t.Fatalf("%s %v", j.Phase, err)
	}
	d.missing(second.Path)
	d.check("library/movie.hevc.mkv", encodedData)
	d.check(d.plan.Source, originalData)
	d.check("library/unrelated", "keep")
}

func TestRemovalInterruptions(t *testing.T) {
	for _, step := range []string{
		"prepared/0", "withdrawing/0", "withdrawing/1", "withdrawing/2", "committed/0",
		"unlinking/0", "unlinking/1", "unlinking/2", "clean/0",
	} {
		for _, when := range []string{"before", "after"} {
			t.Run(step+"/"+when, func(t *testing.T) {
				d := deletionTest(t)
				if when == "before" {
					d.failBefore = step
				} else {
					d.failAfter = step
				}
				if _, err := d.remover.Remove(t.Context(), d.plan); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				committed := slices.Contains([]string{RemovalCommitted, RemovalErasing, RemovalClean}, d.latest.Phase)
				d.restart()
				d.checkScope(committed)
			})
		}
	}
}

func TestRemovalInterruptedRollback(t *testing.T) {
	for _, step := range []string{"restoring/2", "restoring/1", "restoring/0", "rolled_back/0"} {
		for _, when := range []string{"before", "after"} {
			t.Run(step+"/"+when, func(t *testing.T) {
				d := deletionTest(t)
				d.failBefore = "committed/0"
				if _, err := d.remover.Remove(t.Context(), d.plan); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				d.failBefore = ""
				if when == "before" {
					d.failBefore = step
				} else {
					d.failAfter = step
				}
				if _, err := d.remover.Reconcile(t.Context(), d.latest); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				d.restart()
				d.checkScope(false)
			})
		}
	}
}

func TestRemovalConflictPreservesEverySurvivingCopy(t *testing.T) {
	for _, step := range []string{"withdrawing/2", "committed/0", "unlinking/0"} {
		t.Run(step, func(t *testing.T) {
			d := deletionTest(t)
			d.failAfter = step
			if _, err := d.remover.Remove(t.Context(), d.plan); !errors.Is(err, interrupted) {
				t.Fatal(err)
			}
			d.failAfter = ""
			collision := d.plan.Items[0].Path
			d.write(collision, "unrelated occupant")
			if _, err := d.remover.Reconcile(t.Context(), d.latest); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			d.check(collision, "unrelated occupant")
			d.check(d.latest.private(0), encodedData)
			d.check(d.latest.private(1), encodedData)
		})
	}
}

func TestRemovalPreflightRejectsAmbiguousScope(t *testing.T) {
	for _, mutate := range []struct {
		name   string
		change func(*deletionFixture)
	}{
		{"uncontrolled", func(d *deletionFixture) { d.remover.Controlled = false }},
		{"different mount", func(d *deletionFixture) { d.plan.DirectoryID = "another" }},
		{"source digest", func(d *deletionFixture) {
			d.plan.Original.Digest = d.plan.Items[0].Proof.Digest
			d.plan.Items[2].Proof = d.plan.Original
		}},
		{"result digest", func(d *deletionFixture) { d.plan.Items[0].Proof.Digest = d.plan.Original.Digest }},
		{"duplicate", func(d *deletionFixture) { d.plan.Items[0] = d.plan.Items[1] }},
		{"reserved occupied", func(d *deletionFixture) { d.write(d.plan.Vacant[0], "orphan") }},
		{"aliased output", func(d *deletionFixture) {
			if err := os.Link(d.path(d.plan.Items[0].Path), d.path("alias")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(mutate.name, func(t *testing.T) {
			d := deletionTest(t)
			mutate.change(d)
			if _, err := d.remover.Remove(t.Context(), d.plan); err == nil {
				t.Fatal("accepted ambiguous removal")
			}
			if d.latest.ID != "" {
				t.Fatal("persisted a removal before verification")
			}
			d.checkScope(false)
		})
	}
}
