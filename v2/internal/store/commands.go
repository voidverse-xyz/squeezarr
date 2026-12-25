package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrPending = errors.New("operation_unsettled")

type Receipt struct {
	Status int
	Body   []byte
}

func (s *Store) Receipt(ctx context.Context, digest string) (Receipt, error) {
	var r Receipt
	err := s.reader.QueryRowContext(ctx, "SELECT coalesce(status,0),response FROM commands WHERE id=? AND started_at>=?",
		digest, s.now()-(24*time.Hour).Milliseconds()).Scan(&r.Status, &r.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrMissing
	}
	if err != nil {
		return r, err
	}
	if r.Status == 0 {
		return r, ErrPending
	}
	return r, nil
}

func (s *Store) BeginCommand(ctx context.Context, id, digest string) (*Receipt, error) {
	var receipt *Receipt
	err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM commands WHERE status IS NOT NULL AND started_at<?", s.now()-(24*time.Hour).Milliseconds()); err != nil {
			return err
		}
		result, err := tx.Exec("INSERT INTO commands(id,digest,started_at) VALUES (?,?,?) ON CONFLICT DO NOTHING", id, digest, s.now())
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 1 {
			return nil
		}
		var r Receipt
		var original string
		if err := tx.QueryRow("SELECT digest,coalesce(status,0),response FROM commands WHERE id=?", id).Scan(&original, &r.Status, &r.Body); err != nil {
			return err
		}
		if original != digest {
			return ErrConflict
		}
		if r.Status == 0 {
			return ErrPending
		}
		receipt = &r
		return nil
	})
	return receipt, err
}

func (s *Store) FinishCommand(ctx context.Context, id string, r Receipt) error {
	return changed(s.db.ExecContext(ctx, "UPDATE commands SET status=?,response=? WHERE id=? AND status IS NULL", r.Status, r.Body, id))
}
