package publication

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

func newID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

// Prepare copies the encoded file into a fresh monitor-owned inode on the
// destination filesystem. The caller retains the encoded descriptor. It must
// provide an independently established content digest. Verify local stages
// via OpenStage. SMB requires verified scratch bytes before transfer.
func (p Publisher) Prepare(ctx context.Context, req Request, encoded *os.File) (Journal, error) {
	if encoded == nil {
		return Journal{}, ErrInvalid
	}
	flags, err := unix.FcntlInt(encoded.Fd(), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_RDONLY || flags&unix.O_PATH != 0 {
		return Journal{}, ErrInvalid
	}
	input, err := storage.Inspect(encoded)
	if err != nil {
		return Journal{}, err
	}
	if input.Identity == req.Identity {
		return Journal{}, ErrInvalid
	}
	return p.prepare(ctx, req, newID(), input.Bytes, encoded, nil)
}

// Adopt verifies an already delivered Home LAN render. Derive its name from
// the monitor's own attempt, never from a path supplied by a result.
func (p Publisher) Adopt(ctx context.Context, req Request, lease string, size int64) (Journal, error) {
	if lease == "" || req.Verified != nil {
		return Journal{}, ErrInvalid
	}
	var j Journal
	err := p.retryLease(ctx, "adopt", func(pin *directoryPin) error {
		var err error
		j, err = p.prepare(ctx, req, storage.RenderID(lease), size, nil, pin)
		return err
	})
	return j, err
}

func (p Publisher) prepare(ctx context.Context, req Request, id string, size int64, encoded *os.File, pin *directoryPin) (Journal, error) {
	j := Journal{
		ID: id, RootID: p.Root.ID, Source: req.Source, Mode: req.Plan.OutputMode,
		Extension: req.Plan.Extension, Prefix: req.Plan.Prefix, Suffix: req.Plan.Suffix,
	}
	j.Destination = j.target()
	j.Stage = privateName(j.Source, j.ID, "stage")
	if j.Mode == media.Overwrite {
		j.Retention = req.Retention
		j.Backup = privateName(j.Source, j.ID, "backup")
		if !p.Controlled {
			return j, ErrUncontrolled
		}
	}
	if err := j.checkNames(); err != nil {
		return j, err
	}
	if size <= 0 || req.Identity == "" || !validHex(req.SourceDigest, 32) || !validHex(req.OutputDigest, 32) ||
		p.Save == nil || p.Root.ID == "" {
		return j, ErrInvalid
	}
	j.Output = Proof{Digest: req.OutputDigest, Bytes: size}
	d, err := openDirectory(p.Root, filepath.Dir(j.Source))
	if err != nil {
		return j, err
	}
	defer d.close()
	if pin != nil {
		if err := pin.check(d); err != nil {
			return j, err
		}
	}
	if d.smb && encoded != nil && (req.Verified == nil || req.Verified.Digest != req.OutputDigest || req.Verified.Bytes != size) {
		return j, ErrInvalid
	}
	if err := d.lock(); err != nil {
		return j, err
	}
	j.DirectoryID = d.id
	source, err := d.selectFile(ctx, j.Source, Proof{Identity: req.Identity, Digest: req.SourceDigest}, false, false)
	if err != nil {
		return j, err
	}
	defer source.close()
	j.Original = source.proof
	if j.Mode == media.Adjacent {
		if err := p.allocate(ctx, d, &j); err != nil {
			return j, err
		}
	} else if err := d.vacant(j.Backup); err != nil {
		return j, err
	}
	if encoded == nil {
		stage, err := d.selectFile(ctx, j.Stage, j.Output, true, false)
		if err != nil {
			return j, err
		}
		defer stage.close()
		if stage.proof.Identity == source.proof.Identity {
			return j, ErrConflict
		}
		if err := d.fresh(); err != nil {
			return j, err
		}
		if err := source.check(d, j.Source, false); err != nil {
			return j, err
		}
		j.Output = stage.proof
		err = p.record(ctx, &j, Staged)
		return j, err
	}
	if err := d.vacant(j.Stage); err != nil {
		return j, err
	}
	if err := p.record(ctx, &j, Reserved); err != nil {
		return j, err
	}
	if err := d.fresh(); err != nil {
		return j, err
	}
	if err := source.check(d, j.Source, false); err != nil {
		return j, err
	}
	if err := p.stage(ctx, d, &j, encoded); err != nil {
		return j, err
	}
	if err := source.check(d, j.Source, false); err != nil {
		return j, err
	}
	if err := d.fresh(); err != nil {
		return j, err
	}
	err = p.record(ctx, &j, Staged)
	return j, err
}

func (p Publisher) stage(ctx context.Context, d *directory, j *Journal, encoded *os.File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := d.open(j.Stage, true)
	if err != nil {
		return err
	}
	if d.smb {
		// Record successful exclusive creation before sending any bytes. Recovery
		// never publishes or unlinks a transfer without a verified receipt.
		if err := p.record(ctx, j, Uploading); err != nil {
			file.Close()
			return err
		}
	}
	digest, err := CopyAndHash(ctx, encoded, file)
	if err == nil && digest != j.Output.Digest {
		err = ErrChanged
	}
	if err == nil {
		err = file.Sync()
	}
	var proof Proof
	if err == nil {
		proof, err = identify(file)
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if proof.Bytes != j.Output.Bytes {
		return ErrChanged
	}
	if err := d.file.Sync(); err != nil {
		return err
	}
	if d.smb {
		proof, err = d.closedProof(ctx, j.Stage, proof)
		if err != nil {
			return err
		}
	}
	proof.Digest = digest
	// The worker may still have a writer to encoded. Only the new inode is
	// verified and published. Never link, rename or trust that worker inode.
	copy, err := d.selectFile(ctx, j.Stage, proof, true, false)
	if err != nil {
		return err
	}
	defer copy.close()
	j.Output = copy.proof
	return nil
}

// OpenStage returns a read-only descriptor for independent media checks.
// Close it after verification. Commit repeats the content and identity checks.
func (p Publisher) OpenStage(ctx context.Context, j Journal) (*os.File, error) {
	if j.Phase != Staged {
		return nil, ErrInvalid
	}
	var file *os.File
	_, err := p.withJournal(ctx, j, "verify", func(ctx context.Context, d *directory, j Journal) (Journal, error) {
		output, err := d.selectFile(ctx, j.Stage, j.Output, true, false)
		if err == nil {
			file = output.file
		}
		return j, err
	})
	return file, err
}

// Commit only accepts an already verified stage. If an error occurs, reload
// the latest durable journal and call Reconcile. Never retry a move blindly.
func (p Publisher) Commit(ctx context.Context, j Journal) (Journal, error) {
	if j.Phase != Staged {
		return j, ErrInvalid
	}
	return p.withJournal(ctx, j, "commit", p.commit)
}

func (p Publisher) commit(ctx context.Context, d *directory, j Journal) (Journal, error) {
	overwrite := j.Mode == media.Overwrite
	original, err := d.selectFile(ctx, j.Source, j.Original, overwrite, false)
	if err != nil {
		return j, err
	}
	defer original.close()
	output, err := d.selectFile(ctx, j.Stage, j.Output, true, false)
	if err != nil {
		return j, err
	}
	defer output.close()

	if overwrite {
		if err := d.vacant(j.Backup); err != nil {
			return j, err
		}
	} else if err := p.allocate(ctx, d, &j); err != nil {
		return j, err
	}
	if err := p.record(ctx, &j, Claimed); err != nil {
		return j, err
	}
	originalName := j.Source
	if overwrite {
		if err := p.record(ctx, &j, MovingOriginal); err != nil {
			return j, err
		}
		if err := output.check(d, j.Stage, false); err != nil {
			return j, err
		}
		if err := d.move(ctx, original, j.Source, j.Backup); err != nil {
			return j, err
		}
		originalName = j.Backup
		j.Original = original.proof
		if err := p.record(ctx, &j, BackedUp); err != nil {
			return j, err
		}
	}
	if err := p.record(ctx, &j, Promoting); err != nil {
		return j, err
	}
	if err := original.check(d, originalName, false); err != nil {
		return j, err
	}
	if err := d.move(ctx, output, j.Stage, j.Destination); err != nil {
		return j, err
	}
	if d.smb {
		// Keep the original at its backup name until the installed bytes
		// match too. Never spend a full-file read between the two renames.
		if err := output.verifyBytes(ctx, d, j.Destination); err != nil {
			return j, err
		}
	}
	j.Output = output.proof
	if err := p.record(ctx, &j, Published); err != nil {
		return j, err
	}

	if err := d.fresh(); err != nil {
		return j, err
	}
	if err := original.check(d, originalName, false); err != nil {
		return j, err
	}
	if err := output.check(d, j.Destination, false); err != nil {
		return j, err
	}
	if err := p.record(ctx, &j, Committed); err != nil {
		return j, err
	}
	err = p.finish(ctx, d, &j, original, output)
	return j, err
}

// finish never rolls back a committed version. A cleanup error can be retried
// independently from durable evidence, including an already-unlinked backup.
func (p Publisher) finish(ctx context.Context, d *directory, j *Journal, original, output *object) error {
	if err := d.fresh(); err != nil {
		return err
	}
	if err := d.vacant(j.Stage); err != nil {
		return err
	}
	if err := output.check(d, j.Destination, false); err != nil {
		return err
	}
	if j.Mode == media.Overwrite && (j.Retention == Zero || j.Expired) {
		if d.smb {
			if err := output.verifyBytes(ctx, d, j.Destination); err != nil {
				return err
			}
		}
		if j.Phase == Committed {
			if err := p.record(ctx, j, RemovingBackup); err != nil {
				return err
			}
		}
		if err := output.check(d, j.Destination, false); err != nil {
			return err
		}
		if original != nil {
			if err := d.remove(ctx, original, j.Backup); err != nil {
				return err
			}
		} else if err := d.vacant(j.Backup); err != nil {
			return err
		}
	} else {
		name := j.Source
		if j.Mode == media.Overwrite {
			name = j.Backup
		}
		if err := original.check(d, name, false); err != nil {
			return err
		}
	}
	if err := d.file.Sync(); err != nil {
		return err
	}
	return p.record(ctx, j, Clean)
}

// Expire removes an exact retained backup only after the caller authorizes
// expiration. Save must exclude competing reversals and stale journal versions
// when persisting RemovingBackup. Reconcile resumes that intent after a crash.
func (p Publisher) Expire(ctx context.Context, j Journal) (Journal, error) {
	if !j.HasBackup() {
		return j, ErrInvalid
	}
	return p.withJournal(ctx, j, "expire", p.expire)
}

func (p Publisher) expire(ctx context.Context, d *directory, j Journal) (Journal, error) {
	output, err := d.selectFile(ctx, j.Destination, j.Output, true, false)
	if err != nil {
		return j, err
	}
	defer output.close()
	original, err := d.selectFile(ctx, j.Backup, j.Original, true, false)
	if err != nil {
		return j, err
	}
	defer original.close()
	if err := d.vacant(j.Stage); err != nil {
		return j, err
	}
	if err := d.fresh(); err != nil {
		return j, err
	}
	next := j
	next.Expired = true
	if err := p.record(ctx, &next, RemovingBackup); err != nil {
		return j, err
	}
	err = p.finish(ctx, d, &next, original, output)
	return next, err
}

// Reverse creates a separate overwrite journal. The retained backup itself
// becomes the stage, preserving its original inode and metadata. The displaced
// encoded file remains in the new journal's backup after the reversal commits.
func (p Publisher) Reverse(ctx context.Context, prior Journal) (Journal, error) {
	if !prior.HasBackup() {
		return Journal{}, ErrInvalid
	}
	if err := p.validate(prior); err != nil {
		return Journal{}, err
	}
	j := Journal{
		ID: newID(), RootID: prior.RootID, DirectoryID: prior.DirectoryID, Mode: media.Overwrite,
		Source: prior.Source, Destination: prior.Source, Extension: prior.Extension,
		Stage: prior.Backup, Reverses: prior.ID, Original: prior.Output, Output: prior.Original, Retention: Retain,
	}
	j.Backup = privateName(j.Source, j.ID, "backup")
	j, err := p.withJournal(ctx, j, "reverse", func(ctx context.Context, d *directory, j Journal) (Journal, error) {
		err := p.prepareReversal(ctx, d, &j)
		return j, err
	})
	if err != nil {
		return j, err
	}
	return p.Commit(ctx, j)
}

func (p Publisher) prepareReversal(ctx context.Context, d *directory, j *Journal) error {
	original, err := d.selectFile(ctx, j.Source, j.Original, true, false)
	if err != nil {
		return err
	}
	defer original.close()
	retained, err := d.selectFile(ctx, j.Stage, j.Output, true, false)
	if err != nil {
		return err
	}
	defer retained.close()
	if err := d.vacant(j.Backup); err != nil {
		return err
	}
	return p.record(ctx, j, Staged)
}
