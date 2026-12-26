package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strings"

	"squeezarr/v2/internal/media"
)

type Settings struct {
	Revision   int64           `json:"revision"`
	Extensions []string        `json:"videoExtensions"`
	Interval   int             `json:"autoScanIntervalMinutes"`
	Profiles   []media.Profile `json:"transcodeSettings"`
}

var (
	ErrInvalidProfile  = errors.New("invalid_profile")
	ErrInvalidSettings = errors.New("invalid_settings")
	extensionPattern   = regexp.MustCompile("^[a-z0-9]{1,16}$")
)

func Defaults() Settings {
	return Settings{Revision: 1, Extensions: []string{"mkv", "mp4", "avi", "mov", "ts", "m2ts", "wmv", "flv", "webm"}, Interval: 60, Profiles: media.Builtins()}
}

func (s *Store) Settings(ctx context.Context) (Settings, error) {
	return readSettings(ctx, s.db)
}

func readSettings(ctx context.Context, q queryer) (Settings, error) {
	var value Settings
	var raw []byte
	var revision int64
	if err := q.QueryRowContext(ctx, "SELECT revision,config FROM settings").Scan(&revision, &raw); err != nil {
		return value, err
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, err
	}
	value.Revision = revision
	return value, nil
}

func (v *Settings) Validate() error {
	if v.Interval < 0 || v.Interval > 1440 || v.Extensions == nil || len(v.Extensions) > 128 || len(v.Profiles) > 128 {
		return ErrInvalidSettings
	}
	seen := map[string]bool{}
	extensions := make([]string, 0, len(v.Extensions))
	for _, raw := range v.Extensions {
		ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), ".")
		if !extensionPattern.MatchString(ext) {
			return ErrInvalidSettings
		}
		if !seen[ext] {
			extensions = append(extensions, ext)
			seen[ext] = true
		}
	}
	v.Extensions = extensions
	builtins := map[string]media.Profile{}
	for _, p := range media.Builtins() {
		builtins[p.ID] = p
	}
	for _, p := range v.Profiles {
		if p.FileExtensions == nil || p.Filters == nil {
			return ErrInvalidProfile
		}
		if original, ok := builtins[p.ID]; ok {
			original.Enabled = p.Enabled
			if !reflect.DeepEqual(original, p) {
				return ErrInvalidProfile
			}
			delete(builtins, p.ID)
		} else if p.IsDefault || strings.HasPrefix(p.ID, "default-") {
			return ErrInvalidProfile
		}
	}
	if len(builtins) > 0 {
		return ErrInvalidProfile
	}
	if _, err := media.Compile(v.Profiles); err != nil {
		return ErrInvalidProfile
	}
	return nil
}

// The pause bit is deliberately outside the editable snapshot. Edits invalidate
// pending policy decisions atomically, never an in-flight publication.
func (s *Store) SaveSettings(ctx context.Context, v Settings) (Settings, error) {
	if err := v.Validate(); err != nil {
		return Settings{}, err
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		old, err := readSettings(ctx, tx)
		if err != nil {
			return err
		}
		if old.Revision != v.Revision {
			return ErrConflict
		}
		v.Revision++
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if err = changed(tx.Exec("UPDATE settings SET revision=?,config=? WHERE revision=?", v.Revision, string(data), old.Revision)); err != nil {
			return err
		}
		if !reflect.DeepEqual(v.Profiles, old.Profiles) {
			if err := s.reconsider(tx); err != nil {
				return err
			}
		} else {
			// Timer and extension changes have no effect on existing encode plans.
			if _, err = tx.Exec("UPDATE jobs SET profile_revision=? WHERE kind='transcode' AND finished_at=0 AND profile_revision=?", v.Revision, old.Revision); err != nil {
				return err
			}
		}
		return s.event(tx, "info", "settings_saved", "", "")
	})
	return v, err
}

func (s *Store) reconsider(tx *sql.Tx) error {
	// Scans need not be enabled for a policy change to re-evaluate prior skips.
	// Each reconsideration verifies the actual source identity before using facts.
	if _, err := tx.Exec(`UPDATE jobs SET status='superseded',reason='profile_changed',finished_at=?
  WHERE kind='transcode' AND status IN ('waiting','held','pending')`, s.now()); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE files SET status='pending',reason='profile_changed',revision=revision+1,generation=generation+1
   WHERE removed_at=0 AND status IN ('ignored','queued') AND identity!='legacy-unverified:'||id
    AND NOT EXISTS(SELECT 1 FROM removals d WHERE d.file_id=files.id AND d.settled_at=0) AND NOT EXISTS(SELECT 1 FROM publications p WHERE p.file_id=files.id AND p.settled_at=0)
    AND NOT EXISTS
    (SELECT 1 FROM jobs j WHERE j.file_id=files.id AND j.finished_at=0)`); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO jobs(id,kind,root_id,file_id,generation,created_at)
  SELECT lower(hex(randomblob(16))),'probe',f.root_id,f.id,f.generation,?
    FROM files f WHERE f.removed_at=0 AND status='pending' AND reason='profile_changed' AND NOT EXISTS(SELECT 1 FROM removals d WHERE d.file_id=f.id AND d.settled_at=0)
   AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.file_id=f.id AND j.finished_at=0)`, s.now())
	return err
}
