package publication

import (
	"errors"
	"slices"
	"testing"
)

var interrupted = errors.New("simulated interruption")

func (f *fixture) interrupt(phase string, after bool) {
	f.before, f.after = nil, nil
	fail := func(j Journal) error {
		if j.Phase == phase {
			return interrupted
		}
		return nil
	}
	if after {
		f.after = fail
	} else {
		f.before = fail
	}
}

func (f *fixture) restart() Journal {
	f.t.Helper()
	f.before, f.after = nil, nil
	j, err := f.publisher.Reconcile(f.t.Context(), f.durable)
	if err != nil {
		f.t.Fatalf("restart at %s: %v", f.durable.Phase, err)
	}
	if j != f.durable {
		f.t.Fatal("recovery state not persisted")
	}
	if j.Phase != RolledBack && j.Phase != Clean {
		f.t.Fatal("nonterminal recovery")
	}
	writes := len(f.phases)
	repeated, err := f.publisher.Reconcile(f.t.Context(), f.durable)
	if err != nil || j != repeated || writes != len(f.phases) {
		f.t.Fatal("recovery is not idempotent")
	}
	return j
}

// Each mutation has a durable intent and a subsequent observation. Interrupt
// both sides of each database acknowledgment, including when the filesystem
// is already ahead of the durable record.
func TestInterruptEveryPhase(t *testing.T) {
	for _, mode := range []string{Zero, Retain, "adjacent"} {
		phases := []string{Reserved, Staged, Claimed, MovingOriginal, BackedUp, Promoting, Published, Committed, Clean}
		if mode == Zero {
			phases = slices.Insert(phases, len(phases)-1, RemovingBackup)
		}
		if mode == "adjacent" {
			phases = slices.Delete(phases, 3, 5)
		}
		for _, phase := range phases {
			for _, where := range []string{"before", "after"} {
				t.Run(mode+"/"+phase+"/"+where, func(t *testing.T) {
					f := newFixture(t)
					if mode == "adjacent" {
						f.adjacent()
					} else {
						f.request.Retention = mode
					}
					f.interrupt(phase, where == "after")
					ctx := t.Context()
					j, err := f.publisher.Prepare(ctx, f.request, f.encoded)
					if err == nil {
						j, err = f.publisher.Commit(ctx, j)
					}
					if !errors.Is(err, interrupted) {
						t.Fatalf("expected interruption, got %v", err)
					}
					if f.durable.ID == "" {
						if phase != Reserved || where != "before" {
							t.Fatal("unexpected missing record")
						}
						f.missing(j.Stage)
						f.check(j.Source, originalData)
						return
					}
					if phase == Staged && where == "before" {
						// Creation without identity persistence cannot justify unlinking.
						if _, err := f.publisher.Reconcile(ctx, f.durable); !errors.Is(err, ErrConflict) {
							t.Fatal(err)
						}
						f.check(j.Stage, encodedData)
						f.check(j.Source, originalData)
						return
					}
					committed := slices.Contains(f.phases, Committed)
					j = f.restart()
					if committed {
						if j.Phase != Clean {
							t.Fatal("rolled back a committed file")
						}
						f.check(j.Destination, encodedData)
						f.missing(j.Stage)
						switch mode {
						case Zero:
							f.missing(j.Backup)
						case Retain:
							f.check(j.Backup, originalData)
						default:
							f.check(j.Source, originalData)
						}
					} else {
						if j.Phase != RolledBack {
							t.Fatal("accepted an uncommitted output")
						}
						f.check(j.Source, originalData)
						if mode == "adjacent" {
							f.missing(j.Destination)
						} else {
							f.missing(j.Backup)
						}
					}
				})
			}
		}
	}
}

func TestInterruptRollback(t *testing.T) {
	for _, phase := range []string{Withdrawing, Restoring, RolledBack} {
		for _, where := range []string{"before", "after"} {
			t.Run(phase+"/"+where, func(t *testing.T) {
				f := newFixture(t)
				ctx := t.Context()
				j := f.stage()
				f.interrupt(Committed, false)
				if _, err := f.publisher.Commit(ctx, j); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				f.check(j.Source, encodedData)
				f.check(j.Backup, originalData)
				f.interrupt(phase, where == "after")
				if _, err := f.publisher.Reconcile(ctx, f.durable); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				recovered := f.restart()
				if recovered.Phase != RolledBack {
					t.Fatal("committed a precommit rollback")
				}
				f.check(j.Source, originalData)
				f.check(j.Stage, encodedData)
				f.missing(j.Backup)
			})
		}
	}
}

func TestInterruptedAbort(t *testing.T) {
	for _, phase := range []string{RemovingStage, RolledBack} {
		for _, where := range []string{"before", "after"} {
			t.Run(phase+"/"+where, func(t *testing.T) {
				f := newFixture(t)
				j := f.stage()
				f.interrupt(phase, where == "after")
				if _, err := f.publisher.Abort(t.Context(), j); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				f.restart()
				f.check(j.Source, originalData)
				f.missing(j.Stage)
			})
		}
	}
}

func TestInterruptedReversalPreservesBothVersions(t *testing.T) {
	for _, phase := range []string{Claimed, BackedUp, Published, Committed} {
		t.Run(phase, func(t *testing.T) {
			f := newFixture(t)
			prior := f.complete()
			f.interrupt(phase, false)
			if _, err := f.publisher.Reverse(t.Context(), prior); !errors.Is(err, interrupted) {
				t.Fatal(err)
			}
			j := f.restart()
			if j.Phase != RolledBack {
				t.Fatal(j.Phase)
			}
			f.check(prior.Source, encodedData)
			f.check(prior.Backup, originalData)
			f.missing(j.Backup)
		})
	}
}
