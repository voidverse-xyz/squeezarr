package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/remote"
	"squeezarr/v2/internal/store"
)

type Worker struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	Status       string              `json:"status"`
	Paused       bool                `json:"paused"`
	Version      string              `json:"version"`
	LastSeen     int64               `json:"lastSeen"`
	Capabilities engine.Capabilities `json:"capabilities"`
	Slots        int                 `json:"slots"`
	Busy         int                 `json:"busy"`
	remote.Metrics
}

func (m *Monitor) Configure(c config.Config, pool *remote.Pool) {
	m.mode = c.Publication
	m.retentionDays = c.RetentionDays
	m.pool = pool
	m.local.Slots = c.LocalSlots
	m.scratch = c.ScratchDir
	m.relay = c.HomeLAN
}

func (m *Monitor) inspectorReady() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.local.Status == "idle" && !m.local.Paused && time.Now().After(m.backoff["local"])
}

// A local worker pause controls assignments. It does not revoke the
// monitor's independent verification of a remote worker's output.
func (m *Monitor) verifierReady() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.local.Status == "idle"
}

func (m *Monitor) Workers() []Worker {
	m.mu.Lock()
	local := m.local
	for _, op := range m.active {
		if op.task.WorkerID == "local" && op.task.Kind == store.Transcode {
			local.Busy++
		}
	}
	local.LastSeen = time.Now().UnixMilli()
	if local.Busy > 0 && local.Status == "idle" {
		local.Status = "busy"
	}
	if time.Now().Before(m.backoff["local"]) {
		local.Status = "unavailable"
	}
	m.mu.Unlock()
	local.Metrics = remote.Resources()
	local.AvailableBytes, _ = freeSpace(m.scratch)
	workers := []Worker{local}
	if m.pool != nil {
		for _, w := range m.pool.Workers() {
			status := "idle"
			if w.Busy > 0 {
				status = "busy"
			}
			if m.blocked(w.ID) {
				status = "unavailable"
			}
			workers = append(workers, Worker{ID: w.ID, Name: w.Name, Status: status, Paused: w.Paused,
				Version: w.Version, LastSeen: w.LastSeen, Capabilities: w.Capabilities, Slots: w.Slots, Busy: w.Busy,
				Metrics: w.Metrics})
		}
	}
	return workers
}

func (m *Monitor) PauseWorker(ctx context.Context, id string, paused bool) error {
	m.workerControl.Lock()
	defer m.workerControl.Unlock()
	if id != "local" && m.pool == nil {
		return store.ErrMissing
	}
	if err := m.DB.PauseWorker(ctx, id, paused); err != nil {
		return err
	}
	if id == "local" {
		m.mu.Lock()
		m.local.Paused = paused
		m.mu.Unlock()
	} else {
		// A disconnect cannot drop the desired pause. Registration reads it
		// back before making the new session eligible.
		if err := m.pool.Pause(id, paused); err != nil && !errors.Is(err, remote.ErrUnavailable) {
			return err
		}
	}
	m.Wake()
	return nil
}

func (m *Monitor) blocked(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Now().Before(m.backoff[id])
}

func (m *Monitor) coolDown(id string) {
	m.mu.Lock()
	m.backoff[id] = time.Now().Add(30 * time.Second)
	m.mu.Unlock()
}

type capacity struct {
	offer     store.Offer
	slots     int
	available int64
	relay     bool
	scratch   int64
}

// Count every claim, including ones still being inspected before handoff.
// The scheduler retains the full budget until settlement because a worker's
// free-space sample can predate any of these writes.
func (c capacity) maxSourceBytes(active map[string]*store.Task) int64 {
	if c.slots <= 0 {
		return 0
	}
	for _, task := range active {
		sameWorker := task.WorkerID == c.offer.WorkerID
		if !sameWorker && !c.relay {
			continue
		}
		limit, err := outputBudget(task.Bytes)
		if err != nil {
			return 0
		}
		// In relay mode every result, local or remote, occupies monitor
		// scratch. Only a worker's own assignments occupy its slots and
		// private spool. Bound the offer by the smaller remaining budget.
		if c.relay {
			if limit > c.scratch {
				return 0
			}
			c.scratch -= limit
		}
		if sameWorker {
			c.slots--
			if c.slots <= 0 || limit > c.available {
				return 0
			}
			c.available -= limit
		}
	}
	if c.relay {
		c.available = min(c.available, c.scratch)
	}
	return sourceLimit(c.available)
}

func (m *Monitor) capacity() []capacity {
	m.mu.Lock()
	local := m.local
	m.mu.Unlock()
	if local.Status != "idle" {
		return nil
	} // The monitor must independently verify every output.
	var offers []capacity
	useLocal := !local.Paused && local.Slots > 0 && !m.blocked("local")
	var scratch int64
	if useLocal || m.relay {
		available, err := freeSpace(m.scratch)
		if err == nil && available >= freeReserve+minimumOutput {
			scratch = available - freeReserve
		}
		if m.relay && scratch == 0 {
			return nil
		}
	}
	if useLocal && scratch > 0 {
		ids := make([]string, 0, len(m.Roots))
		for _, r := range m.Roots {
			ids = append(ids, r.ID)
		}
		offers = append(offers, capacity{
			offer: store.Offer{WorkerID: "local", Roots: ids, Encoders: local.Capabilities.Encoders},
			slots: local.Slots, available: scratch, relay: m.relay, scratch: scratch,
		})
	}
	if m.pool != nil {
		for _, w := range m.pool.Workers() {
			if w.Paused || w.Busy >= w.Slots || w.AvailableBytes <= 0 || m.blocked(w.ID) {
				continue
			}
			offers = append(offers, capacity{
				offer: store.Offer{WorkerID: w.ID, Session: w.Session, Roots: w.Roots, Encoders: w.Capabilities.Encoders},
				slots: w.Slots, available: w.AvailableBytes, relay: m.relay, scratch: scratch,
			})
		}
	}
	return offers
}

// One dispatcher owns the slot counts. A slot stays reserved until the
// monitor finishes verification and settlement, including remote encodes.
func (m *Monitor) dispatch(ctx context.Context) {
	const maxConcurrent = 32
	var tasks sync.WaitGroup
	defer tasks.Wait()
	finished := make(chan string, maxConcurrent)
	active := make(map[string]*store.Task)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		for _, target := range m.capacity() {
			if len(active) >= maxConcurrent || !m.verifierReady() {
				break
			}
			target.offer.Overwrite = m.mode == config.Controlled
			target.offer.MaxSourceBytes = target.maxSourceBytes(active)
			if target.offer.MaxSourceBytes == 0 {
				continue
			}
			task, err := m.DB.ClaimEncode(ctx, target.offer)
			if err != nil {
				if ctx.Err() == nil {
					slog.Error("cannot assign encode")
				}
				break
			}
			if task == nil {
				continue
			}
			active[task.Lease] = task
			tasks.Go(func() {
				if err := m.process(ctx, *task); err != nil && ctx.Err() == nil {
					slog.Error("cannot settle encode", "job", task.ID)
				}
				finished <- task.Lease
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case lease := <-finished:
			delete(active, lease)
		}
	}
}
