package scheduler

import (
	"context"
	"errors"
	"path"
	"slices"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

type TestRequest struct {
	FileID    string
	Revision  int64
	ProfileID string
	Template  bool
	WorkerID  string
	DeviceID  string
	Quality   *media.EncoderQuality
}

var ErrTestUnavailable = errors.New("test_unavailable")

// A trial and an explicit replacement share a single slot. The queue stays
// paused until the monitor has settled the job and released worker resources.
func (m *Monitor) TestEncode(ctx context.Context, req TestRequest) (string, error) {
	if m.mode == config.Disabled || !m.verifierReady() {
		return "", ErrTestUnavailable
	}
	select {
	case m.manualSlot <- struct{}{}:
	default:
		return "", store.ErrPending
	}
	task, err := m.prepareTest(ctx, req)
	if err != nil {
		<-m.manualSlot
		return "", err
	}
	m.manual <- task
	return task.ID, nil
}

func (m *Monitor) prepareTest(ctx context.Context, req TestRequest) (store.Task, error) {
	source, err := m.DB.TestSource(ctx, req.FileID, req.Revision)
	if err != nil {
		return store.Task{}, err
	}
	settings, err := m.DB.Settings(ctx)
	if err != nil {
		return store.Task{}, err
	}
	profiles := settings.Profiles
	if req.Template {
		profiles = media.Templates()
	}
	idx := slices.IndexFunc(profiles, func(p media.Profile) bool { return p.ID == req.ProfileID })
	if idx < 0 {
		return store.Task{}, store.ErrInvalidProfile
	}
	p := profiles[idx]
	p.Enabled = true
	if p.OutputMode == media.Overwrite {
		p.OutputExtension = ""
	}
	p.OutputMode, p.Prefix, p.Suffix = media.Adjacent, "", ".test"
	p.DeleteOnReject = true
	root, ok := m.root(source.RootID)
	if !ok {
		return store.Task{}, store.ErrHeld
	}
	offer, ok := m.testOffer(source, req)
	if !ok {
		return store.Task{}, ErrTestUnavailable
	}
	facts, err := m.probeTest(ctx, source, root)
	if err != nil {
		return store.Task{}, err
	}
	filename := path.Join(root.VirtualPath, source.Path)
	plan, err := testPlan(p, filename, facts, offer, req.DeviceID)
	if err != nil {
		return store.Task{}, err
	}
	if req.Quality != nil {
		if !applyOverride(&p, plan.Encoder, *req.Quality) || media.ValidateProfile(p) != nil {
			return store.Task{}, store.ErrInvalidProfile
		}
		plan, err = testPlan(p, filename, facts, offer, req.DeviceID)
		if err != nil {
			return store.Task{}, err
		}
	}
	return m.DB.BeginTest(ctx, source, req.Revision, p, plan, offer)
}

func (m *Monitor) testOffer(t store.Task, req TestRequest) (store.Offer, bool) {
	m.mu.Lock()
	busy := len(m.active) != 0
	m.mu.Unlock()
	if busy {
		return store.Offer{}, false
	}
	for _, o := range availableOffers(m.capacity(), nil, false) {
		if o.WorkerID != req.WorkerID || !slices.Contains(o.Roots, t.RootID) || t.Bytes > o.MaxSourceBytes {
			continue
		}
		o.Devices = slices.DeleteFunc(o.Devices, func(d media.Device) bool { return d.ID != req.DeviceID })
		if req.DeviceID == "" || len(o.Devices) == 1 {
			return o, true
		}
	}
	return store.Offer{}, false
}

// Fresh metadata lets a paused, unprobed source be tested. Full inspection
// and the same profile match run again before any local or remote handoff.
func (m *Monitor) probeTest(ctx context.Context, t store.Task, r config.Root) (media.Facts, error) {
	root, err := storage.Open(r)
	if err != nil {
		return media.Facts{}, store.ErrHeld
	}
	defer root.Close()
	f, err := root.Source(t.Path, t.Identity)
	if err != nil {
		return media.Facts{}, store.ErrConflict
	}
	defer f.Close()
	raw, err := m.inspection.Probe(ctx, f, false)
	if err != nil {
		return media.Facts{}, ErrTestUnavailable
	}
	facts, err := media.ParseProbe(raw)
	if err != nil {
		return media.Facts{}, ErrTestUnavailable
	}
	facts.Bytes = t.Bytes
	return facts, nil
}

func testPlan(p media.Profile, filename string, facts media.Facts, o store.Offer, device string) (media.Plan, error) {
	base, err := media.BuildPlan(p, filename, facts)
	if err != nil {
		return media.Plan{}, ErrTestUnavailable
	}
	selected, ok := media.Resolve(base, o.WorkerID, o.Encoders, o.Software, o.Devices)
	if !ok && device == "" && media.HasFallback(p) {
		alt, err := media.BuildFallbackPlan(p, filename, facts)
		if err == nil {
			selected, ok = media.Resolve(alt, o.WorkerID, o.Encoders, o.Software, o.Devices)
		}
	}
	if !ok || selected.DeviceID != device || selected.OutputMode != media.Adjacent {
		return media.Plan{}, ErrTestUnavailable
	}
	return selected, nil
}

func (m *Monitor) revalidateTest(t store.Task, r config.Root, plan media.Plan, facts media.Facts) error {
	build := media.BuildPlan
	if t.Fallback {
		build = media.BuildFallbackPlan
	}
	base, err := build(*t.TestProfile, path.Join(r.VirtualPath, t.Path), facts)
	if err != nil || plan.OutputMode != media.Adjacent || !media.SameSelection(base, plan, t.WorkerID) {
		return engine.ErrInvalidPlan
	}
	return sameSource(r, t)
}

func applyOverride(p *media.Profile, encoder string, override media.EncoderQuality) bool {
	if p.Acceleration == nil {
		return false
	}
	a := *p.Acceleration
	var quality media.EncoderQuality
	if a.Quality != nil {
		quality = *a.Quality
	}
	switch {
	case media.Backend(encoder) == "vaapi" && override.VAAPIQP != nil:
		quality.VAAPIQP, override.VAAPIQP = override.VAAPIQP, nil
	case media.Backend(encoder) == "nvenc" && override.NVENCCQ != nil:
		quality.NVENCCQ, override.NVENCCQ = override.NVENCCQ, nil
	case media.Backend(encoder) == "qsv" && override.QSVQuality != nil:
		quality.QSVQuality, override.QSVQuality = override.QSVQuality, nil
	case encoder == "libx264" && override.X264CRF != nil:
		quality.X264CRF, override.X264CRF = override.X264CRF, nil
	case encoder == "libx265" && override.X265CRF != nil:
		quality.X265CRF, override.X265CRF = override.X265CRF, nil
	default:
		return false
	}
	if override != (media.EncoderQuality{}) {
		return false
	}
	a.Quality = &quality
	p.Acceleration = &a
	return true
}
