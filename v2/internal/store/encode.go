package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"

	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
)

// Progress is best effort. Never update a new assignment using a sample from
// the old worker, even if both attempts target the same source file.
func (s *Store) Progress(ctx context.Context, t Task, p engine.Progress) error {
	if t.Kind != Transcode || !finite(p.FPS) || !finite(p.Speed) || p.OutTimeUS < 0 {
		return ErrConflict
	}
	var percent *float64
	var eta int64
	if t.DurationMS > 0 {
		elapsed := float64(p.OutTimeUS) / 1000
		value := min(99.9, elapsed*100/float64(t.DurationMS))
		percent = &value
		if p.Speed > 0 {
			remaining := max(0, float64(t.DurationMS)-elapsed) / (1000 * p.Speed)
			if remaining < math.MaxInt64 {
				eta = int64(math.Ceil(remaining))
			}
		}
	}
	result, err := s.db.ExecContext(ctx, `UPDATE jobs SET progress=?,fps=?,speed=?,eta_seconds=?
  WHERE id=? AND lease=? AND worker_id=? AND status='running'`, percent, p.FPS, p.Speed, eta, t.ID, t.Lease, t.WorkerID)
	return s.notify(changed(result, err))
}

func finite(n float64) bool { return n >= 0 && !math.IsNaN(n) && !math.IsInf(n, 0) }

// Reject records a media-specific disposition. Infrastructure errors take the
// retry/hold path instead and never create a rejected or failed media result.
func (s *Store) Reject(ctx context.Context, t Task, reason string, size int64) error {
	if t.Kind != Transcode || reason == "" || size < 0 {
		return ErrConflict
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := checkOwner(ctx, tx, t, false); err != nil {
			return err
		}
		if err := s.settle(tx, t, "rejected", reason, 0); err != nil {
			return err
		}
		return s.recordResult(tx, t, ID(), "rejected", reason, "", size)
	})
}

func (s *Store) recordResult(tx *sql.Tx, t Task, id, status, reason, path string, size int64) error {
	_, err := tx.Exec(`INSERT INTO results(id,file_id,job_id,profile_id,status,reason,original_bytes,output_bytes,path,recorded_at)
  VALUES (?,?,?,?,?,?,?,?,?,?)`, id, t.FileID, t.ID, t.ProfileID, status, reason, t.Bytes, size, path, s.now())
	if err != nil {
		return err
	}
	// Adjacent encodes precede an overwrite. Keep the source queued while
	// another profile still needs it, including a waiting or held attempt.
	var pending, priorSuccess bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE file_id=? AND generation=? AND finished_at=0),
  EXISTS(SELECT 1 FROM jobs WHERE file_id=? AND generation=? AND kind='transcode' AND status='succeeded')`,
		t.FileID, t.Generation, t.FileID, t.Generation).Scan(&pending, &priorSuccess)
	if err != nil {
		return err
	}
	switch {
	case pending && status == "replaced":
		return ErrConflict
	case pending:
		status = "queued"
	case priorSuccess && status == "rejected":
		status = "transcoded"
	}
	return changed(tx.Exec(`UPDATE files SET status=?,reason=?,revision=revision+1
  WHERE id=? AND generation=?`, status, reason, t.FileID, t.Generation))
}

func replaceFacts(tx *sql.Tx, id, identity string, size int64, facts *media.Facts) error {
	var raw any
	var f media.Facts
	if facts != nil {
		f = *facts
		f.Bytes = size
		data, err := json.Marshal(f)
		if err != nil {
			return err
		}
		raw = string(data)
	}
	return changed(tx.Exec(`UPDATE files SET identity=?,bytes=?,generation=generation+1,
  facts=?,codec=?,width=?,height=?,duration_ms=?,color=? WHERE id=?`,
		identity, size, raw, f.Codec, f.Width, f.Height, f.DurationMS, f.Color, id))
}
