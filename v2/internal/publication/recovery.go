package publication

import (
	"context"

	"squeezarr/v2/internal/media"
)

// Abort retires a verified private stage when policy rejects the encode.
// A reservation with an unidentified partial file must be reviewed manually.
func (p Publisher) Abort(ctx context.Context, j Journal) (Journal, error) {
	switch j.Phase {
	case Reserved, Uploading, Staged, RemovingStage:
		return p.Reconcile(ctx, j)
	default:
		return j, ErrInvalid
	}
}

// Reconcile consumes the last *durable* journal. A mutation may have reached
// disk without the following database record. Only the two sides of the
// recorded intent are admissible. Missing evidence never authorizes a move.
func (p Publisher) Reconcile(ctx context.Context, j Journal) (Journal, error) {
	if err := p.validate(j); err != nil {
		return j, err
	}
	if j.Phase == Clean || j.Phase == RolledBack {
		return j, nil
	}
	return p.withJournal(ctx, j, "reconcile", p.reconcile)
}

func (p Publisher) reconcile(ctx context.Context, d *directory, j Journal) (Journal, error) {
	var err error
	switch j.Phase {
	case Committed, RemovingBackup:
		err = p.resumeCleanup(ctx, d, &j)
	case Reserved, Uploading, Staged, Claimed, RemovingStage:
		err = p.retire(ctx, d, &j)
	case MovingOriginal, BackedUp, Promoting, Published, Withdrawing, Restoring:
		err = p.restore(ctx, d, &j)
	default:
		err = ErrInvalid
	}
	return j, err
}

func (p Publisher) resumeCleanup(ctx context.Context, d *directory, j *Journal) error {
	output, err := d.selectFile(ctx, j.Destination, j.Output, true, false)
	if err != nil {
		return err
	}
	defer output.close()
	name := j.Source
	if j.Mode == media.Overwrite {
		name = j.Backup
	}
	if j.Phase == RemovingBackup {
		if j.Mode != media.Overwrite || (j.Retention != Zero && !j.Expired) {
			return ErrInvalid
		}
		missing, err := d.absent(name)
		if err != nil {
			return err
		}
		if missing {
			return p.finish(ctx, d, j, nil, output)
		}
	}
	original, err := d.selectFile(ctx, name, j.Original, j.Mode == media.Overwrite, false)
	if err != nil {
		return err
	}
	defer original.close()
	return p.finish(ctx, d, j, original, output)
}

// retire is only valid before the original has moved. Do not remove the
// previous journal's retained original when cancelling a reversal.
func (p Publisher) retire(ctx context.Context, d *directory, j *Journal) error {
	if j.Mode == media.Overwrite {
		if err := d.vacant(j.Backup); err != nil {
			return err
		}
	} else if err := d.vacant(j.Destination); err != nil {
		return err
	}
	original, err := d.selectFile(ctx, j.Source, j.Original, j.Mode == media.Overwrite, false)
	if err != nil {
		return err
	}
	defer original.close()
	if j.Phase == Uploading {
		// The exclusive stage may be incomplete. Keep its private name as
		// evidence and retry only from the revalidated, untouched original.
		return p.completeRollback(ctx, d, j, original)
	}
	absent, err := d.absent(j.Stage)
	if err != nil {
		return err
	}
	if absent {
		if j.Phase != Reserved && j.Phase != RemovingStage {
			return ErrConflict
		}
	} else {
		if j.Phase == Reserved {
			return ErrConflict
		}
		output, err := d.selectFile(ctx, j.Stage, j.Output, true, false)
		if err != nil {
			return err
		}
		defer output.close()
		if j.Reverses == "" {
			if j.Phase != RemovingStage {
				if err := p.record(ctx, j, RemovingStage); err != nil {
					return err
				}
			}
			if err := original.check(d, j.Source, false); err != nil {
				return err
			}
			if err := d.remove(ctx, output, j.Stage); err != nil {
				return err
			}
		}
	}
	return p.completeRollback(ctx, d, j, original)
}

func (p Publisher) completeRollback(ctx context.Context, d *directory, j *Journal, original *object) error {
	if err := d.fresh(); err != nil {
		return err
	}
	if err := original.check(d, j.Source, false); err != nil {
		return err
	}
	if err := d.file.Sync(); err != nil {
		return err
	}
	j.Original = original.proof
	return p.record(ctx, j, RolledBack)
}

// restore first identifies both copies, then withdraws an uncommitted output
// to its vacant private stage and restores a displaced original. The stage is
// retained as recovery evidence. No publication decision is made here.
func (p Publisher) restore(ctx context.Context, d *directory, j *Journal) error {
	overwrite := j.Mode == media.Overwrite
	originalName := j.Source
	originalMoved := false
	if overwrite {
		noBackup, err := d.absent(j.Backup)
		if err != nil {
			return err
		}
		if noBackup {
			switch j.Phase {
			case MovingOriginal:
				return p.retire(ctx, d, j)
			case Restoring:
				originalMoved = true
			default:
				return ErrConflict
			}
		} else {
			originalName = j.Backup
			originalMoved = j.Phase == MovingOriginal
		}
	} else if j.Phase == MovingOriginal || j.Phase == BackedUp || j.Phase == Restoring {
		return ErrInvalid
	}

	noStage, err := d.absent(j.Stage)
	if err != nil {
		return err
	}
	outputName := j.Stage
	outputMoved := j.Phase == Withdrawing
	if noStage {
		if j.Phase != Promoting && j.Phase != Published && j.Phase != Withdrawing {
			return ErrConflict
		}
		outputName = j.Destination
		outputMoved = j.Phase == Promoting
	} else {
		if j.Phase == Published {
			return ErrConflict
		}
		if originalName != j.Destination {
			if err := d.vacant(j.Destination); err != nil {
				return err
			}
		}
	}

	original, err := d.selectFile(ctx, originalName, j.Original, overwrite, originalMoved)
	if err != nil {
		return err
	}
	defer original.close()
	output, err := d.selectFile(ctx, outputName, j.Output, true, outputMoved)
	if err != nil {
		return err
	}
	defer output.close()
	j.Original = original.proof
	j.Output = output.proof

	if noStage {
		if j.Phase != Withdrawing {
			if err := p.record(ctx, j, Withdrawing); err != nil {
				return err
			}
		}
		if err := original.check(d, originalName, false); err != nil {
			return err
		}
		if err := d.move(ctx, output, j.Destination, j.Stage); err != nil {
			return err
		}
		j.Output = output.proof
	}
	if originalName == j.Backup {
		if j.Phase != Restoring {
			if err := p.record(ctx, j, Restoring); err != nil {
				return err
			}
		}
		if err := output.check(d, j.Stage, false); err != nil {
			return err
		}
		if err := d.move(ctx, original, j.Backup, j.Source); err != nil {
			return err
		}
	}
	if err := output.check(d, j.Stage, false); err != nil {
		return err
	}
	return p.completeRollback(ctx, d, j, original)
}
