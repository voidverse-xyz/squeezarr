// Package store owns SQLite access. Each state transition is a short transaction.
// No worker, subprocess or media filesystem operation runs inside one.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"
)

//go:embed migrations/*.sql
var migrations embed.FS

var (
	ErrBusy     = errors.New("installation_locked")
	ErrConflict = errors.New("status_conflict")
	ErrStale    = errors.New("stale_lease")
	ErrMissing  = errors.New("not_found")
	ErrHeld     = errors.New("storage_held")
	ErrPaused   = errors.New("processing_paused")
)

type Store struct {
	db       *sql.DB
	reader   *sql.DB
	lock     *os.File
	now      func() int64
	review   bool
	preview  previewCache
	sequence atomic.Uint64
}

func ID() string { return rand.Text() }

func Open(ctx context.Context, dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || resolved != dir {
		return nil, errors.New("configuration path must not traverse links")
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return nil, err
	}
	switch uint32(stat.Type) {
	case unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC, unix.NFS_SUPER_MAGIC:
		return nil, errors.New("database requires local storage")
	}
	_, version, _ := sqlite3.Version()
	if version < 3051003 {
		return nil, errors.New("SQLite 3.51.3 or newer required")
	}
	lock, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("%w: %w", ErrBusy, err)
	}
	path := filepath.Join(dir, dbName)
	if info, e := os.Lstat(path); (e == nil && !info.Mode().IsRegular()) || (e != nil && !errors.Is(e, os.ErrNotExist)) {
		lock.Close()
		return nil, errors.New("unsafe database file")
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "_foreign_keys=on&_busy_timeout=3000&_journal_mode=WAL&_synchronous=FULL&_txlock=immediate"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		lock.Close()
		return nil, err
	}
	// Only the writer takes an immediate transaction. A long profile preview
	// uses a read-only WAL snapshot and cannot block health or lease updates.
	db.SetMaxOpenConns(1)
	s := &Store{db: db, lock: lock, now: func() int64 { return time.Now().UnixMilli() }}
	s.review = ReviewRequired(dir)
	if s.review {
		// A restore writes its review marker before copying pages. Refuse a
		// partially written catalog instead of initializing a new installation.
		var version int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM migrations").Scan(&version); err != nil || version < 1 {
			s.Close()
			return nil, errors.New("incomplete catalog restore")
		}
	}
	if err = s.backupBeforeUpgrade(ctx, dir); err != nil {
		s.Close()
		return nil, err
	}
	if err = s.migrate(ctx); err != nil {
		s.Close()
		return nil, err
	}
	uri.RawQuery = "mode=ro&_query_only=true&_busy_timeout=3000"
	s.reader, err = sql.Open("sqlite3", uri.String())
	if err != nil {
		s.Close()
		return nil, err
	}
	s.reader.SetMaxOpenConns(4)
	if err = s.reader.PingContext(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	var err error
	if s.reader != nil {
		err = s.reader.Close()
	}
	return errors.Join(err, s.db.Close(), s.lock.Close())
}
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// ReviewOnly is fixed before the server is started. Review catalogs support
// queries and previews but cannot connect workers or dispatch any work.
func (s *Store) ReviewOnly() bool { return s.review }

func (s *Store) write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return s.notify(tx.Commit())
}

// This process-local counter is a refresh hint. Only the database has the
// authoritative state. Readers resynchronize on every new connection.
func (s *Store) Sequence() uint64 { return s.sequence.Load() }

func (s *Store) notify(err error) error {
	if err == nil {
		s.sequence.Add(1)
	}
	return err
}

func (s *Store) migrate(ctx context.Context) error {
	names, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS migrations(name TEXT PRIMARY KEY,digest TEXT NOT NULL,applied_at INTEGER NOT NULL) STRICT`); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT name,digest FROM migrations ORDER BY name")
		if err != nil {
			return err
		}
		defer rows.Close()
		applied := map[string]string{}
		for rows.Next() {
			var name, digest string
			if err := rows.Scan(&name, &digest); err != nil {
				return err
			}
			applied[name] = digest
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(applied) > len(names) {
			return errors.New("database was created by a newer version")
		}
		for i, entry := range names {
			name := entry.Name()
			src, err := migrations.ReadFile("migrations/" + name)
			if err != nil {
				return err
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(src))
			if i < len(applied) {
				if applied[name] != digest {
					return fmt.Errorf("unrecognized schema at %s", name)
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, string(src)); err != nil {
				return fmt.Errorf("apply %s: %w", name, err)
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO migrations VALUES (?,?,?)", name, digest, s.now()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) event(tx *sql.Tx, level, code, root, subject string) error {
	_, err := tx.Exec("INSERT INTO events(level,code,root_id,subject,created_at) VALUES (?,?,?,?,?)", level, code, root, subject, s.now())
	return err
}

func changed(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrConflict
	}
	return nil
}

func fingerprint(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
