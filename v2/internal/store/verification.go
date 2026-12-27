package store

import (
	"context"
	"encoding/json"

	"squeezarr/v2/internal/media"
)

func (a *Attempt) scan(row rowScanner, prefix ...any) error {
	var raw, verification []byte
	fields := append(prefix, &a.ID, &a.JobID, &a.WorkerID, &a.StartedAt, &a.FinishedAt, &a.Outcome, &a.Reason, &a.Fallback, &a.GPUID, &a.Backend, &a.Encoder, &raw, &verification)
	if err := row.Scan(fields...); err != nil {
		return err
	}
	if len(raw) > 0 {
		var plan media.Plan
		if err := json.Unmarshal(raw, &plan); err != nil {
			return err
		}
		a.QualityControl, a.QualityValue = plan.QualitySetting()
	}
	if len(verification) > 0 {
		return json.Unmarshal(verification, &a.Verification)
	}
	return nil
}

func (s *Store) RecordVerification(ctx context.Context, t Task, report media.QualityReport) error {
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE attempts SET verification=? WHERE job_id=? AND lease=? AND finished_at=0`, string(data), t.ID, t.Lease)
	return s.notify(changed(res, err))
}
