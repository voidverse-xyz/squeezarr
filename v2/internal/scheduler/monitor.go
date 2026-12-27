// Package scheduler coordinates admission, discovery and analysis. Durable
// ownership stays in store. Goroutines only keep references to live operations.
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"sync"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/remote"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

type Inspector interface {
	ValidateVideo(context.Context, *os.File, media.Facts) error
	CompareVideo(context.Context, *os.File, *os.File, media.Plan, media.Facts, media.Facts) (media.QualityReport, error)
	Probe(context.Context, *os.File, bool) (json.RawMessage, error)
	Preflight(context.Context) (engine.Capabilities, error)
	PacketEvidence(context.Context, *os.File) (map[int]media.PacketEvidence, error)
	Encode(context.Context, *os.File, *os.File, engine.Plan, func(engine.Progress)) error
}

type operation struct {
	task     store.Task
	cancel   context.CancelFunc
	encoding bool
}

type Monitor struct {
	DB            *store.Store
	Roots         []config.Root
	inspection    Inspector
	mu            sync.Mutex
	active        map[string]operation
	local         Worker
	wake          chan struct{}
	schedule      chan struct{}
	pool          *remote.Pool
	mode          string
	retentionDays int
	scratch       string
	homeLAN       bool
	backoff       map[string]time.Time
	checks        map[string]bool
	interrupted   map[string]map[string]bool
	workerControl sync.Mutex
	manual        chan store.Task
	manualSlot    chan struct{}
	verification  chan struct{}
}

func New(db *store.Store, roots []config.Root, inspection Inspector, name, version string) *Monitor {
	return &Monitor{
		DB: db, Roots: roots, inspection: inspection,
		mode: config.Disabled, backoff: map[string]time.Time{},
		active: make(map[string]operation), checks: map[string]bool{}, interrupted: make(map[string]map[string]bool),
		manual: make(chan store.Task, 1), manualSlot: make(chan struct{}, 1), verification: make(chan struct{}, 2),
		local: Worker{ID: "local", Name: name, Status: "checking", Version: version},
		wake:  make(chan struct{}, 1), schedule: make(chan struct{}, 1),
	}
}

func (m *Monitor) root(id string) (config.Root, bool) {
	for _, r := range m.Roots {
		if r.ID == id {
			return r, true
		}
	}
	return config.Root{}, false
}

func (m *Monitor) Wake() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Monitor) SettingsChanged() {
	select {
	case m.schedule <- struct{}{}:
	default:
	}
	m.Wake()
}

func (m *Monitor) Check(ctx context.Context, id string) error {
	r, ok := m.root(id)
	if !ok {
		return store.ErrMissing
	}
	m.mu.Lock()
	if m.checks[id] {
		m.mu.Unlock()
		return store.ErrStale
	}
	m.checks[id] = true
	m.mu.Unlock()
	check, err := m.DB.BeginCheck(ctx, id)
	if err != nil {
		m.finishCheck(id)
		return err
	}
	available, reason := m.checkStorage(ctx, r, check.Write)
	if err := m.DB.FinishCheck(ctx, check, available, reason); err != nil {
		return err
	}
	m.Wake()
	return nil
}

func (m *Monitor) finishCheck(id string) {
	m.mu.Lock()
	delete(m.checks, id)
	m.mu.Unlock()
}

// The kernel can block a metadata syscall on a stale network mount. Bound
// outstanding work to one check per root, and close admission on timeout.
type storageCheck struct {
	done   chan struct{}
	free   int64
	err    error
	reason string
}

func (m *Monitor) checkStorage(ctx context.Context, r config.Root, write *store.WriteCheck) (int64, string) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	sample := &storageCheck{done: make(chan struct{})}
	go func() {
		root, err := storage.Open(r)
		if err == nil {
			sample.free, err = root.Available()
			root.Close()
		}
		sample.err = err
		if err == nil && write != nil {
			sample.reason = m.checkDestination(ctx, r, *write)
		}
		// In particular, discard late evidence from a timed-out syscall.
		// No later check can inherit an earlier sample under a fresh epoch.
		m.finishCheck(r.ID)
		close(sample.done)
	}()
	select {
	case <-ctx.Done():
		return 0, "storage_timeout"
	case <-sample.done:
		if sample.reason != "" {
			return 0, sample.reason
		}
		return sample.free, storage.Reason(sample.err)
	}
}

func (m *Monitor) checkDestination(ctx context.Context, root config.Root, write store.WriteCheck) string {
	// Never run a write challenge on a paused or read-only monitor. A stopped
	// or superseded job drops out of the next health sample automatically.
	if write.Paused || m.mode == config.Disabled || write.Overwrite && m.mode != config.Controlled {
		return write.Reason
	}
	limit, err := outputBudget(write.Bytes)
	if err != nil {
		return write.Reason
	}
	if err := publication.Preflight(ctx, root, write.Path, write.Overwrite, limit+freeReserve); err != nil {
		var fault storageFault
		if errors.As(publishError(err), &fault) {
			return fault.reason
		}
		return write.Reason
	}
	return ""
}

func (m *Monitor) RequestScans(ctx context.Context) ([]string, error) {
	return m.scanRoots(ctx, m.DB.RequestScan)
}

func (m *Monitor) scanRoots(ctx context.Context, request func(context.Context, string) (string, error)) ([]string, error) {
	ids := make([]string, 0, len(m.Roots))
	for _, r := range m.Roots {
		id, err := request(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	m.Wake()
	return ids, nil
}

func (m *Monitor) FileAction(ctx context.Context, id string, revision int64, action string) error {
	outcomes, err := m.Batch(ctx, []store.Selection{{ID: id, Revision: revision}}, action)
	if err != nil {
		return err
	}
	return outcomes[0]
}

func (m *Monitor) Batch(ctx context.Context, items []store.Selection, action string) ([]error, error) {
	if err := store.ValidateSelection(items, action); err != nil {
		return nil, err
	}
	var outcomes []error
	var err error
	if action == "requeue" {
		outcomes, err = m.requeue(ctx, items)
	} else {
		outcomes, err = m.DB.Batch(ctx, items, action, nil)
		if err == nil {
			m.signalStops(ctx, items, outcomes)
		}
	}
	m.Wake()
	return outcomes, err
}

// Source inspection must not hold the database writer or a monitor mutex.
// The subsequent transaction checks revisions and group health again.
func (m *Monitor) requeue(ctx context.Context, items []store.Selection) ([]error, error) {
	sources, err := m.DB.RequeueSources(ctx, items)
	if err != nil {
		return nil, err
	}
	inspected := make(map[string]int64, len(sources))
	for _, t := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if root, found := m.root(t.RootID); found && sameSource(root, t) == nil {
			inspected[t.FileID] = t.Epoch
		}
	}
	return m.DB.Batch(ctx, items, "requeue", inspected)
}

func (m *Monitor) signalStops(ctx context.Context, items []store.Selection, outcomes []error) {
	stopped := map[string]bool{}
	for i, item := range items {
		if outcomes[i] == nil {
			stopped[item.ID] = true
		}
	}
	m.mu.Lock()
	var pending []operation
	for _, op := range m.active {
		if stopped[op.task.FileID] {
			pending = append(pending, op)
		}
	}
	m.mu.Unlock()
	// Prevent a later requeue that already received a new lease from being
	// interrupted by the previous generation's cancellation notification.
	for _, op := range pending {
		if errors.Is(m.DB.Current(ctx, op.task), store.ErrStale) {
			op.cancel()
		}
	}
}

func (m *Monitor) Run(ctx context.Context) error {
	if m.DB.ReviewOnly() {
		m.mu.Lock()
		m.local.Paused, m.local.Status = true, "unavailable"
		m.mu.Unlock()
		<-ctx.Done()
		return nil
	}
	pending, err := m.DB.RecoveryGroups(ctx)
	if err != nil {
		return err
	}
	paused, err := m.DB.RegisterWorker(ctx, m.local.ID, m.local.Name, m.local.Version)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.local.Paused = paused
	m.mu.Unlock()

	ctx, cancel := context.WithCancel(ctx)
	var group sync.WaitGroup
	defer func() { cancel(); group.Wait() }()
	watched := make(map[string]bool)
	for _, r := range m.Roots {
		leader := !watched[r.Group]
		watched[r.Group] = true
		group.Go(func() { m.watchRoot(ctx, r.ID, r.Group, leader) })
	}
	for _, name := range pending {
		group.Go(func() { m.recoverGroup(ctx, name) })
	}
	group.Go(func() { m.preflight(ctx, time.Minute) })
	if _, err = m.scanRoots(ctx, m.DB.ScheduleScan); err != nil {
		return err
	}
	group.Go(func() { m.autoScan(ctx) })
	if m.mode != config.Disabled {
		group.Go(func() { m.dispatch(ctx) })
		group.Go(func() { m.runManual(ctx) })
		if m.mode == config.Controlled {
			group.Go(func() { m.expireBackups(ctx) })
		}
	}
	// A dedicated scan loop and a small probe pool keep admission bounded even
	// when thousands of paths become visible at once.
	group.Go(func() { m.loop(ctx, store.Scan) })
	for range min(runtime.GOMAXPROCS(0), 2) {
		group.Go(func() { m.loop(ctx, store.Probe) })
	}
	<-ctx.Done()
	return nil
}

func (m *Monitor) watchRoot(ctx context.Context, id, group string, leader bool) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := m.Check(ctx, id); err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrStale) {
			slog.Error("storage health check failed", "root", id)
		}
		if leader {
			if err := m.resumeTransfers(ctx, group); err != nil && ctx.Err() == nil {
				slog.Error("SMB recovery pending", "group", group, "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Monitor) autoScan(ctx context.Context) {
	for {
		v, err := m.DB.Settings(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("cannot load scan interval")
			}
			return
		}
		var tick <-chan time.Time
		if v.Interval > 0 {
			tick = time.After(time.Duration(v.Interval) * time.Minute)
		}
		select {
		case <-ctx.Done():
			return
		case <-m.schedule:
			continue
		case <-tick:
			if _, err := m.scanRoots(ctx, m.DB.ScheduleScan); err != nil && ctx.Err() == nil {
				slog.Error("automatic scan request failed")
			}
		}
	}
}

func (m *Monitor) loop(ctx context.Context, kind store.Kind) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		worked, err := m.step(ctx, kind)
		if err != nil && ctx.Err() == nil {
			slog.Error("job settlement failed", "kind", kind)
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		case <-m.wake:
		}
	}
}

func (m *Monitor) step(ctx context.Context, kind store.Kind) (bool, error) {
	if kind == store.Probe && !m.inspectorReady() {
		return false, nil
	}
	t, err := m.DB.Claim(ctx, kind, "local")
	if err != nil || t == nil {
		return false, err
	}
	return true, m.process(ctx, *t)
}

// Durable revocation wins even if an operation has not yet registered its
// in-memory cancel function. Authorize rechecks it at the handoff boundary.
func (m *Monitor) process(ctx context.Context, t store.Task) error {
	taskCtx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	m.active[t.Lease] = operation{task: t, cancel: cancel}
	m.mu.Unlock()
	defer func() {
		cancel()
		m.mu.Lock()
		delete(m.active, t.Lease)
		m.mu.Unlock()
	}()
	err := m.execute(taskCtx, t)
	if err == nil || errors.Is(err, store.ErrStale) {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	if t.TestProfile != nil {
		var fault storageFault
		reason := "test_failed"
		if errors.As(err, &fault) {
			reason = fault.reason
		}
		err = m.DB.FailTest(ctx, t, reason)
	} else if t.ManualResult != "" {
		err = m.DB.CancelReplacement(ctx, t)
	} else {
		err = m.settleError(ctx, t, err)
	}
	if errors.Is(err, store.ErrStale) {
		return nil
	}
	return err
}

type storageFault struct{ reason string }

func (e storageFault) Error() string { return e.reason }

func (m *Monitor) execute(ctx context.Context, t store.Task) error {
	authorize := m.DB.Authorize
	if t.ManualResult != "" {
		authorize = m.DB.Current
	}
	if err := authorize(ctx, t); err != nil {
		return err
	}
	r, ok := m.root(t.RootID)
	if !ok {
		return storageFault{"root_unavailable"}
	}
	root, err := storage.Open(r)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	defer root.Close()
	switch t.Kind {
	case store.Scan:
		return m.scan(ctx, t, root)
	case store.Probe:
		return m.probe(ctx, t, r, root)
	case store.Transcode:
		if t.ManualResult != "" {
			return m.replace(ctx, t, r, root)
		}
		return m.transcode(ctx, t, r, root)
	}
	return fmt.Errorf("unknown task kind %q", t.Kind)
}
