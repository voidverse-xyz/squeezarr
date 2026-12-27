package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/remote"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

// Simulate only the worker handoff. Use a real encode, SMB files, Linux
// writer, monitor verification, publication session and retained rollback.
func TestSMBHomeLANLease(t *testing.T) {
	base := os.Getenv("SQUEEZARR_TEST_SMB_DIR")
	if base == "" || os.Getenv("SQUEEZARR_TEST_MEDIA") != "1" {
		t.Skip("requires disposable SMB and FFmpeg")
	}
	for _, scenario := range []string{"release", "exhaust"} {
		t.Run(scenario, func(t *testing.T) { testHomeLANLease(t, base, scenario == "exhaust") })
	}
}

func testHomeLANLease(t *testing.T, base string, exhaust bool) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	m := testMonitor(t, engine.Engine{})
	useSMB(t, m, base)
	root := m.Roots[0]
	name, original := synthetic(t, m)
	time.Sleep(1500 * time.Millisecond)
	m.mode, m.retentionDays, m.homeLAN = config.Controlled, 7, true
	settings, err := m.DB.Settings(ctx)
	check(t, err)
	settings.Profiles[0].Enabled = false
	settings.Profiles = append(settings.Profiles, media.ProductionProfiles()[0])
	_, err = m.DB.SaveSettings(ctx, settings)
	check(t, err)
	scan(t, m)
	work(t, m, store.Probe)
	task, err := m.DB.Claim(ctx, store.Transcode, "render")
	check(t, err)
	if task == nil {
		t.Fatal("no job")
	}
	var plan media.Plan
	check(t, json.Unmarshal([]byte(task.Plan), &plan))
	source, err := os.Open(name)
	check(t, err)
	defer source.Close()
	digest, err := publication.Digest(ctx, source)
	check(t, err)
	before, err := m.inspect(ctx, source, task.Bytes, digest)
	check(t, err)
	scratch := filepath.Join(t.TempDir(), "encoded")
	file, err := os.OpenFile(scratch, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	check(t, err)
	defer file.Close()
	check(t, m.inspection.Encode(ctx, source, file, engine.Plan{Flags: plan.Args, Format: plan.Format, MaxBytes: 8 << 20}, func(engine.Progress) {}))
	check(t, file.Close())
	check(t, source.Close())
	reader, err := os.Open(scratch)
	check(t, err)
	defer reader.Close()
	stage, err := os.OpenFile(filepath.Join(root.Path, storage.RenderPath(task.Path, task.Lease)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	check(t, err)
	defer stage.Close()
	sum, err := publication.CopyAndHash(ctx, reader, stage)
	check(t, err)
	check(t, stage.Sync())
	check(t, stage.Close())
	info, err := reader.Stat()
	check(t, err)
	writer, err := os.OpenFile(name, os.O_WRONLY, 0)
	check(t, err)
	defer writer.Close()
	done := make(chan error, 1)
	go func() {
		done <- m.publish(ctx, *task, root, plan, before, remote.Output{SHA256: sum, Bytes: info.Size(), Close: func() error { return nil }}, "")
	}()
	waiting := false
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for !waiting {
		select {
		case err := <-done:
			t.Fatal("publication finished while writer open", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
			job, err := m.DB.Job(ctx, task.ID)
			check(t, err)
			waiting = job.Stage == store.Publishing && job.Reason == "smb_lease_wait"
		}
	}
	epoch, err := m.DB.Epoch(ctx, root.ID)
	check(t, err)
	if epoch != task.Epoch {
		t.Fatal("storage held during wait")
	}
	if exhaust {
		err := <-done
		var fault storageFault
		if !errors.As(err, &fault) || fault.reason != "publication_recovery" {
			t.Fatal(err)
		}
		check(t, m.settleError(ctx, *task, err))
		p, err := m.DB.Publication(ctx, storage.RenderID(task.Lease))
		check(t, err)
		if p.Settled || p.Journal.Phase != publication.Staged || !m.interrupted[root.Group][p.Journal.ID] {
			t.Fatal("stage not deferred")
		}
		data, err := os.ReadFile(filepath.Join(root.Path, p.Journal.Stage))
		check(t, err)
		if !bytes.Equal(data, mustRead(t, scratch)) {
			t.Fatal("staged copy changed")
		}
		// Model a second exhausted budget during reconciliation. Only a
		// restart with fresh storage evidence may now resume the journal.
		check(t, m.holdPublication(ctx, p, publication.ErrLeaseExhausted))
		if m.interrupted[root.Group][p.Journal.ID] {
			t.Fatal("unbounded retries")
		}
		check(t, writer.Close())
		defaults, err := json.Marshal(store.Defaults())
		check(t, err)
		check(t, m.DB.Start(ctx, m.Roots, defaults))
		check(t, m.Check(ctx, root.ID))
		time.Sleep(10100 * time.Millisecond)
		check(t, m.Check(ctx, root.ID))
		ready, err := m.DB.CanReconcile(ctx, root.Group)
		check(t, err)
		if !ready {
			t.Fatal("restart cannot recover lease contention")
		}
		check(t, m.recoverPublications(ctx, root.Group))
		check(t, m.DB.FinishRecovery(ctx, root.Group))
		if !bytes.Equal(mustRead(t, name), original) {
			t.Fatal("source changed after recovery")
		}
		return
	}
	check(t, writer.Close())
	check(t, <-done)
	details, err := m.DB.Details(ctx, task.FileID)
	check(t, err)
	if details.Unsettled || len(details.Results) != 1 || !details.Results[0].CanRollback || details.File.Status != "replaced" {
		t.Fatal(details)
	}
	check(t, m.DB.SetPaused(ctx, true))
	check(t, m.Rollback(ctx, details.Results[0].ID, task.FileID, details.File.Revision))
	restored, err := os.ReadFile(name)
	check(t, err)
	if !bytes.Equal(restored, original) {
		t.Fatal("rollback bytes changed")
	}
}

func mustRead(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	check(t, err)
	return data
}
