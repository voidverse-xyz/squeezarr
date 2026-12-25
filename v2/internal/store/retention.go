package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"squeezarr/v2/internal/publication"
)

// Only a current, retained replacement may be reversed. A pause gives the
// operator a quiet queue. Never requeue the restored original automatically.
func (p *PublicationSession) allowReverse(tx *sql.Tx, id string) error {
	var allowed bool
	err := tx.QueryRow(`SELECT EXISTS(
  SELECT 1 FROM publications p JOIN files f ON f.id=p.file_id JOIN roots r ON r.id=f.root_id
  CROSS JOIN settings s
  WHERE p.id=? AND p.file_id=? AND p.lease=? AND p.settled_at>0 AND p.phase='clean'
  AND p.expires_at>? AND p.reversed_by='' AND s.paused AND f.status='replaced'
  AND f.revision=? AND r.epoch=?
  AND f.identity=json_extract(p.journal,'$.output.identity')
  AND `+readyRoot+` AND f.removed_at=0 AND NOT EXISTS(SELECT 1 FROM removals d WHERE d.file_id=f.id AND d.settled_at=0) AND NOT EXISTS (SELECT 1 FROM jobs WHERE file_id=f.id AND finished_at=0))`,
		id, p.Task.FileID, p.Task.Lease, p.Store.now(), p.FileRevision, p.Task.Epoch).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrConflict
	}
	return nil
}

func (p *PublicationSession) refreshRetained(tx *sql.Tx, j publication.Journal) error {
	record, err := readPublication(tx.QueryRow(publicationQuery+" WHERE p.id=?", j.Reverses))
	if err != nil {
		return err
	}
	prior := record.Journal
	same := func(a, b publication.Proof) bool {
		return a.Digest == b.Digest && a.Stable == b.Stable && a.Bytes == b.Bytes
	}
	if !prior.HasBackup() || prior.Backup != j.Stage || !same(prior.Output, j.Original) || !same(prior.Original, j.Output) {
		return ErrConflict
	}
	prior.Output, prior.Original = j.Original, j.Output
	raw, err := json.Marshal(prior)
	if err != nil {
		return err
	}
	return changed(tx.Exec("UPDATE publications SET journal=?,journal_hash=? WHERE id=? AND reversed_by=''", string(raw), fingerprint(string(raw)), j.Reverses))
}

func (s *Store) Epoch(ctx context.Context, rootID string) (int64, error) {
	var epoch int64
	err := s.reader.QueryRowContext(ctx, "SELECT epoch FROM roots r WHERE r.id=? AND "+readyRoot, rootID).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrHeld
	}
	return epoch, err
}

func (p *PublicationSession) finishReverse(tx *sql.Tx, j publication.Journal) error {
	s, t := p.Store, p.Task
	if err := changed(tx.Exec("UPDATE publications SET reversed_by=?,expires_at=0 WHERE id=? AND reversed_by=''", j.ID, j.Reverses)); err != nil {
		return err
	}
	if err := changed(tx.Exec("UPDATE results SET reversed_at=? WHERE id=? AND reversed_at=0", s.now(), j.Reverses)); err != nil {
		return err
	}
	if err := replaceFacts(tx, t.FileID, j.Output.Identity, j.Output.Bytes, nil); err != nil {
		return err
	}
	if err := changed(tx.Exec(`UPDATE files SET status='stopped',reason='rollback_complete',
   revision=revision+1 WHERE id=?`, t.FileID)); err != nil {
		return err
	}
	return s.event(tx, "info", "rollback_complete", j.RootID, t.FileID)
}

// Revalidate in the journal transaction as well as here. A competing manual
// reversal may have reserved the same retained object since this read.
func (s *Store) DueBackup(ctx context.Context) (*Publication, error) {
	row := s.reader.QueryRowContext(ctx, publicationQuery+` JOIN roots r ON r.id=j.root_id WHERE
  p.expires_at>0 AND p.expires_at<=? AND p.retry_after<=? AND p.settled_at>0 AND p.phase='clean' AND p.reversed_by=''
  AND `+readyRoot+`
  AND NOT EXISTS (SELECT 1 FROM removals d WHERE d.file_id=j.file_id AND d.settled_at=0)
  AND NOT EXISTS (SELECT 1 FROM publications other WHERE other.file_id=j.file_id AND other.settled_at=0)
  AND NOT EXISTS (SELECT 1 FROM jobs active WHERE active.file_id=j.file_id AND active.finished_at=0)
  ORDER BY p.expires_at,p.id LIMIT 1`, s.now(), s.now())
	record, err := readPublication(row)
	if errors.Is(err, ErrMissing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &record, nil
}

func (s *Store) DeferExpiry(ctx context.Context, p Publication) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := changed(tx.Exec(`UPDATE publications SET retry_after=? WHERE id=? AND phase='clean' AND expires_at>0`,
			s.now()+3600000, p.Journal.ID)); err != nil {
			return err
		}
		return s.event(tx, "warn", "expiry_deferred", p.Journal.RootID, p.Task.FileID)
	})
}
