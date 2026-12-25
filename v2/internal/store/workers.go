package store

import (
	"context"
	"database/sql"
)

func (s *Store) RegisterWorker(ctx context.Context, id, name, version string) (bool, error) {
	var paused bool
	err := s.db.QueryRowContext(ctx, `INSERT INTO workers(id,name,version,last_seen) VALUES(?,?,?,?)
  ON CONFLICT(id) DO UPDATE SET name=excluded.name,version=excluded.version,last_seen=excluded.last_seen
  RETURNING paused`, id, name, version, s.now()).Scan(&paused)
	return paused, err
}

func (s *Store) PauseWorker(ctx context.Context, id string, paused bool) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := changed(tx.Exec("UPDATE workers SET paused=? WHERE id=?", paused, id)); err != nil {
			return err
		}
		code := "worker_resumed"
		if paused {
			code = "worker_paused"
		}
		return s.event(tx, "info", code, "", id)
	})
}

func (s *Store) Record(ctx context.Context, level, code, root, subject string) error {
	return s.write(ctx, func(tx *sql.Tx) error { return s.event(tx, level, code, root, subject) })
}
