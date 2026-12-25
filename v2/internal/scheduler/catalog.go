package scheduler

import (
	"context"
	"errors"
	"path"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

func (m *Monitor) scan(ctx context.Context, t store.Task, root *storage.Root) error {
	settings, err := m.DB.Settings(ctx)
	if err != nil {
		return err
	}
	batch := make([]storage.Observation, 0, 128)
	var dbErr error
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		dbErr = m.DB.Observe(ctx, t, batch)
		batch = batch[:0]
		return dbErr
	}
	err = root.Walk(ctx, settings.Extensions, func(item storage.Observation) error {
		batch = append(batch, item)
		if len(batch) == cap(batch) {
			return flush()
		}
		return nil
	})
	if dbErr != nil {
		return dbErr
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return storageFault{storage.Reason(err)}
	}
	if err := flush(); err != nil {
		return err
	}
	return m.DB.CompleteScan(ctx, t)
}

func (m *Monitor) probe(ctx context.Context, t store.Task, r config.Root, root *storage.Root) error {
	source, err := root.Source(t.Path, t.Identity)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	defer source.Close()
	if err := m.DB.Authorize(ctx, t); err != nil {
		return err
	}
	cached, err := m.DB.CachedFacts(ctx, t)
	if err != nil {
		return err
	}
	if cached != nil {
		if err := sameSource(r, t); err != nil {
			return err
		}
		return m.plan(ctx, t, r, *cached)
	}
	raw, probeErr := m.inspection.Probe(ctx, source, false)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// A process reporting bad media during an outage is not evidence that the
	// media is corrupt. Re-open the current namespace before accepting its result.
	current, err := storage.Open(r)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	defer current.Close()
	same, err := current.Source(t.Path, t.Identity)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	same.Close()
	if errors.Is(probeErr, engine.ErrStorage) {
		return storageFault{"root_unavailable"}
	}
	if errors.Is(probeErr, engine.ErrInvalidMedia) {
		return m.DB.FailProbe(ctx, t, "probe_failed")
	}
	if probeErr != nil {
		return probeErr
	}
	facts, err := media.ParseProbe(raw)
	if err != nil {
		return m.DB.FailProbe(ctx, t, "probe_failed")
	}
	facts.Bytes = t.Bytes
	return m.plan(ctx, t, r, facts)
}

func (m *Monitor) plan(ctx context.Context, t store.Task, r config.Root, facts media.Facts) error {
	v, err := m.DB.Settings(ctx)
	if err != nil {
		return err
	}
	plans, reason := match(v.Profiles, path.Join(r.VirtualPath, t.Path), facts)
	return m.DB.CompleteProbe(ctx, t, facts, v.Revision, plans, reason)
}

func match(profiles []media.Profile, filename string, facts media.Facts) ([]store.Candidate, string) {
	plans := []store.Candidate{}
	reason := "no_profile_match"
	byID := map[string]media.Profile{}
	for _, p := range profiles {
		byID[p.ID] = p
	}
	for _, d := range media.Preview(profiles, filename, facts) {
		if !d.Matched {
			if len(d.Reasons) > 0 && d.Reasons[0] != "disabled" {
				reason = d.Reasons[0]
			}
			continue
		}
		p := byID[d.ProfileID]
		plan, err := media.BuildPlan(p, filename, facts)
		if err != nil {
			reason = "invalid_profile"
			continue
		}
		candidate := store.Candidate{Name: p.Name, Plan: plan, Priority: p.Priority}
		if p.FallbackFlags != "" {
			if fallback, err := media.BuildFallbackPlan(p, filename, facts); err == nil {
				candidate.Fallback = &fallback
			}
		}
		plans = append(plans, candidate)
	}
	return plans, reason
}
