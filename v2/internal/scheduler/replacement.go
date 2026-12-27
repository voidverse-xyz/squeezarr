package scheduler

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/remote"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

// An explicit replacement runs in its own bounded queue while automatic
// processing is paused. The client can disconnect after admission.
func (m *Monitor) Replace(ctx context.Context, id, fileID string, revision int64) (string, error) {
	if m.mode != config.Controlled || !m.inspectorReady() {
		return "", store.ErrHeld
	}
	select {
	case m.manualSlot <- struct{}{}:
	default:
		return "", store.ErrPending
	}
	task, err := m.DB.Replacement(ctx, id, fileID, revision)
	if err != nil {
		<-m.manualSlot
		return "", err
	}
	m.manual <- task
	return task.ID, nil
}

func (m *Monitor) runManual(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case task := <-m.manual:
			if err := m.process(ctx, task); err != nil && ctx.Err() == nil {
				slog.Error("manual operation stopped", "job", task.ID)
			}
			if task.TestProfile != nil {
				if err := m.DB.FinishTest(ctx, task); err != nil && ctx.Err() == nil {
					slog.Error("test pause fence retained", "job", task.ID)
				}
			}
			<-m.manualSlot
		}
	}
}

// Use a fresh private copy of the adjacent result. Never move that file or
// trust old probe reports. Both inputs must still match the original proof.
func (m *Monitor) replace(ctx context.Context, t store.Task, r config.Root, root *storage.Root) error {
	if m.mode != config.Controlled {
		return store.ErrHeld
	}
	prior, err := m.DB.Publication(ctx, t.ManualResult)
	if err != nil {
		return err
	}
	j := prior.Journal
	if !prior.Settled || j.Phase != publication.Clean || j.Mode != media.Adjacent || j.Original.Identity != t.Identity ||
		j.Source != t.Path || j.RootID != r.ID || prior.Task.FileID != t.FileID {
		return store.ErrConflict
	}
	var plan media.Plan
	if err := json.Unmarshal([]byte(t.Plan), &plan); err != nil {
		return err
	}
	if err := publication.Preflight(ctx, r, t.Path, true, j.Output.Bytes+freeReserve); err != nil {
		return publishError(err)
	}
	source, err := root.Source(j.Source, j.Original.Identity)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	closeSource := sync.OnceValue(source.Close)
	defer closeSource()
	digest, err := publication.Digest(ctx, source)
	if err != nil || digest != j.Original.Digest {
		return store.ErrConflict
	}
	before, err := m.inspect(ctx, source, t.Bytes, digest)
	if err != nil {
		return err
	}
	if err := closeSource(); err != nil {
		return storageFault{storage.Reason(err)}
	}
	file, err := root.Source(j.Destination, j.Output.Identity)
	if err != nil {
		return storageFault{storage.Reason(err)}
	}
	closeOutput := sync.OnceValue(file.Close)
	defer closeOutput()
	digest, err = publication.Digest(ctx, file)
	if err != nil || digest != j.Output.Digest {
		return store.ErrConflict
	}
	output := remote.Output{File: file, SHA256: digest, Bytes: j.Output.Bytes, Close: closeOutput}
	if err := m.DB.Current(ctx, t); err != nil {
		return err
	}
	return m.publish(ctx, t, r, plan, before, output, "")
}
