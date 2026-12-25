package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"
)

const dbName = "squeezarr-v2.db"
const snapshotName = "catalog.sqlite"
const restoreMarker = "restore-review.json"

type Manifest struct {
	Digest    string `json:"sha256"`
	Bytes     int64  `json:"bytes,string"`
	Schema    int    `json:"schema"`
	CreatedAt int64  `json:"createdAt"`
}

// Backup is an offline operator command. The monitor must be stopped and no
// other writer may access the installation. SQLite's backup API includes
// committed pages still in the WAL. Only the private copy changes schema or
// journal mode.
func Backup(ctx context.Context, source, destination string) (Manifest, error) {
	dir, err := checkedDirectory(source)
	if err != nil {
		return Manifest{}, err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return Manifest{}, err
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return Manifest{}, ErrBusy
	}
	return snapshot(ctx, dir, destination)
}

func snapshot(ctx context.Context, source, destination string) (Manifest, error) {
	src, err := openExisting(ctx, filepath.Join(source, dbName))
	if err != nil {
		return Manifest{}, err
	}
	defer src.Close()
	schema, err := schemaVersion(ctx, src)
	if err != nil {
		return Manifest{}, err
	}
	m := Manifest{Schema: schema}
	err = publishDirectory(ctx, destination, func(dir string) error {
		target := filepath.Join(dir, snapshotName)
		if err := copyDB(ctx, src, target); err != nil {
			return err
		}
		if err := checkSnapshot(ctx, target, m.Schema); err != nil {
			return err
		}
		digest, size, err := hashFile(ctx, target)
		if err != nil {
			return err
		}
		m.Digest, m.Bytes, m.CreatedAt = digest, size, time.Now().UnixMilli()
		return writeManifest(dir, "manifest.json", m)
	})
	return m, err
}

// Restore accepts a trusted offline snapshot. Its SHA-256 detects accidental
// changes. Operators must protect the manifest as well as the database.
// Validate the exact bytes that will be installed in the private copy.
func Restore(ctx context.Context, source, destination string) (Manifest, error) {
	dir, err := checkedDirectory(source)
	if err != nil {
		return Manifest{}, err
	}
	m, err := readManifest(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return Manifest{}, err
	}
	sourceDB := filepath.Join(dir, snapshotName)
	err = publishDirectory(ctx, destination, func(out string) error {
		if err := writeManifest(out, restoreMarker, m); err != nil {
			return err
		}
		target := filepath.Join(out, dbName)
		if err := restoreFile(ctx, sourceDB, target, m); err != nil {
			return err
		}
		return checkSnapshot(ctx, target, m.Schema)
	})
	return m, err
}

func ReviewRequired(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, restoreMarker))
	return !errors.Is(err, os.ErrNotExist)
}

// openExisting is only used under the exclusive installation lock or on a
// private standalone copy. A clean WAL database on read-only media needs
// immutable mode to prevent SQLite from recreating its sidecars. Never set
// it when a WAL or journal exists. That could silently omit committed data.
// With sidecars present SQLite may require a writable source directory for
// shared-memory and locking. Supply an offline writable copy in that case.
func openExisting(ctx context.Context, path string) (*sql.DB, error) {
	if !regularFile(path) {
		return nil, errors.New("expected an existing database file")
	}
	sidecars, err := hasSidecars(path)
	if err != nil {
		return nil, err
	}
	options := "mode=ro&_query_only=true&_busy_timeout=3000"
	if !sidecars {
		options += "&immutable=1"
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: options}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func copyDB(ctx context.Context, src *sql.DB, target string) (err error) {
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	uri := url.URL{Scheme: "file", Path: target, RawQuery: "mode=rw&_synchronous=FULL"}
	dst, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dst.Close()) }()
	if err := transfer(ctx, src, dst); err != nil {
		return err
	}
	// Ensure the target is a single portable file even for a WAL source.
	var mode string
	if err := dst.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil {
		return err
	}
	if mode != "delete" {
		return errors.New("snapshot still depends on sidecars")
	}
	return nil
}

func transfer(ctx context.Context, src, dst *sql.DB) error {
	reader, err := src.Conn(ctx)
	if err != nil {
		return err
	}
	defer reader.Close()
	writer, err := dst.Conn(ctx)
	if err != nil {
		return err
	}
	defer writer.Close()
	return reader.Raw(func(a any) error {
		return writer.Raw(func(b any) error {
			backup, err := b.(*sqlite3.SQLiteConn).Backup("main", a.(*sqlite3.SQLiteConn), "main")
			if err != nil {
				return err
			}
			remaining, stalls := -1, 0
			for {
				if err := ctx.Err(); err != nil {
					return errors.Join(err, backup.Finish())
				}
				done, err := backup.Step(512)
				if err != nil || done {
					return errors.Join(err, backup.Finish())
				}
				// The driver also returns false, nil for BUSY and LOCKED.
				// A frozen installation should make progress every step.
				pages := backup.Remaining()
				if remaining >= 0 && pages >= remaining {
					stalls++
					if stalls >= 30 {
						return errors.Join(ErrBusy, backup.Finish())
					}
					select {
					case <-ctx.Done():
						return errors.Join(ctx.Err(), backup.Finish())
					case <-time.After(100 * time.Millisecond):
					}
				} else {
					stalls = 0
				}
				remaining = pages
			}
		})
	})
}

func checkSnapshot(ctx context.Context, path string, want int) error {
	if err := standalone(path); err != nil {
		return err
	}
	db, err := openExisting(ctx, path)
	if err != nil {
		return err
	}
	defer db.Close()
	version, err := schemaVersion(ctx, db)
	if err != nil {
		return err
	}
	if version != want {
		return errors.New("snapshot schema mismatch")
	}
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return errors.New("database integrity check failed")
	}
	var invalid bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return errors.New("database contains invalid references")
	}
	return nil
}

// The migration count alone does not identify the installed schema. A gap,
// renamed migration, different SQL or unknown suffix invalidates the copy.
func schemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	names, err := migrations.ReadDir("migrations")
	if err != nil {
		return 0, err
	}
	rows, err := db.QueryContext(ctx, "SELECT name,digest FROM migrations ORDER BY name")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var name, digest string
		if err := rows.Scan(&name, &digest); err != nil {
			return 0, err
		}
		if n >= len(names) {
			return 0, errors.New("database was created by a newer version")
		}
		if name != names[n].Name() {
			return 0, errors.New("schema history mismatch")
		}
		raw, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			return 0, err
		}
		if fingerprint(string(raw)) != digest {
			return 0, errors.New("schema history mismatch")
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, errors.New("missing schema history")
	}
	return n, nil
}

// The open directory lock is already held. The migration transaction repeats
// prefix validation independently after saving a checked snapshot.
func (s *Store) backupBeforeUpgrade(ctx context.Context, dir string) error {
	var initialized bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='migrations')").Scan(&initialized); err != nil {
		return err
	}
	if !initialized {
		return nil
	}
	names, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM migrations").Scan(&count); err != nil {
		return err
	}
	if count >= len(names) {
		return nil
	}
	_, err = snapshot(ctx, dir, filepath.Join(dir, fmt.Sprintf("before-%03d-%s", count+1, ID())))
	return err
}
