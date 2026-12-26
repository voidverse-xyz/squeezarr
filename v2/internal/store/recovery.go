package store

import (
	"context"
	"database/sql"
)

// At boot, read unfinished journals by storage group. A failed mount may
// block inside a kernel call. Independent roots must still make progress.
const openGroups = `SELECT r.storage_group FROM roots r JOIN files f ON f.root_id=r.id
 JOIN publications p ON p.file_id=f.id WHERE p.settled_at=0
 UNION SELECT r.storage_group FROM roots r JOIN removals d ON d.root_id=r.id WHERE d.settled_at=0`

func (s *Store) RecoveryGroups(ctx context.Context) ([]string, error) {
	rows, err := s.reader.QueryContext(ctx, "SELECT DISTINCT storage_group FROM roots WHERE active AND reconciling")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		groups = append(groups, name)
	}
	return groups, rows.Err()
}

func (s *Store) CanReconcile(ctx context.Context, group string) (bool, error) {
	var ready bool
	err := s.reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM roots r WHERE r.storage_group=?
 AND r.reconciling AND `+healthyGroup+")", group).Scan(&ready)
	return ready, err
}

func (s *Store) FinishRecovery(ctx context.Context, group string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.Exec(`UPDATE roots SET reconciling=0 WHERE storage_group=? AND reconciling
   AND storage_group NOT IN (`+openGroups+")", group)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrPending
		}
		return nil
	})
}

// DeferPublication fences the whole group before retrying an interrupted SMB
// journal. Unlike an identity conflict, transport loss can clear after two
// fresh health samples. Admission stays closed until FinishRecovery.
func (s *Store) DeferPublication(ctx context.Context, p Publication) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := changed(tx.Exec(`UPDATE roots SET reconciling=1
			WHERE active AND storage_group IN (
				SELECT r.storage_group FROM publications p
				JOIN files f ON f.id=p.file_id JOIN roots r ON r.id=f.root_id
				WHERE p.id=? AND p.file_id=? AND f.root_id=? AND p.settled_at=0 AND NOT p.needs_review
			)`, p.Journal.ID, p.Task.FileID, p.Task.RootID)); err != nil {
			return err
		}
		return s.hold(tx, p.Task.RootID, "publication_recovery")
	})
}
