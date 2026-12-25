package scheduler

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/store"
)

func restartForRecovery(t *testing.T, m *Monitor, mode string) {
	t.Helper()
	m.mode = mode
	ctx := t.Context()
	defaults, err := json.Marshal(store.Defaults())
	check(t, err)
	check(t, m.DB.Start(ctx, m.Roots, defaults))
	root := m.Roots[0]
	check(t, m.Check(ctx, root.ID))
	ready, err := m.DB.CanReconcile(ctx, root.Group)
	check(t, err)
	if !ready {
		t.Fatal("missing journal or lost recovery eligibility")
	}
	if _, err := m.DB.Epoch(ctx, root.ID); !errors.Is(err, store.ErrHeld) {
		t.Fatal("reopened admission before recovery", err)
	}
}

func TestPendingOverwriteWaitsForControlledRestart(t *testing.T) {
	ctx := t.Context()
	m := testMonitor(t, engine.Engine{})
	m.mode = config.Controlled
	root := m.Roots[0]
	source := filepath.Join(root.Path, "clip.mkv")
	original, encoded := []byte("synthetic source before replacement"), []byte("verified output")
	check(t, os.WriteFile(source, original, 0600))
	scan(t, m)
	probe, err := m.DB.Claim(ctx, store.Probe, "local")
	check(t, err)
	plan := media.Plan{ProfileID: "fixture", OutputMode: media.Overwrite, Extension: "mkv"}
	check(t, m.DB.CompleteProbe(ctx, *probe, media.Facts{Bytes: probe.Bytes}, 1, []store.Candidate{{Plan: plan}}, ""))
	task, err := m.DB.Claim(ctx, store.Transcode, "local")
	check(t, err)
	output := filepath.Join(t.TempDir(), "encoded")
	check(t, os.WriteFile(output, encoded, 0600))
	f, err := os.Open(output)
	check(t, err)
	defer f.Close()
	session := store.PublicationSession{Store: m.DB, Task: *task}
	publisher := m.publisher(root, &session)
	req := publication.Request{Source: task.Path, Identity: task.Identity, Plan: plan, Retention: publication.Zero,
		SourceDigest: fmt.Sprintf("%x", sha256.Sum256(original)), OutputDigest: fmt.Sprintf("%x", sha256.Sum256(encoded))}
	j, err := publisher.Prepare(ctx, req, f)
	check(t, err)
	for _, mode := range []string{config.Disabled, config.Adjacent} {
		restartForRecovery(t, m, mode)
		if err := m.recoverPublications(ctx, root.Group); !errors.Is(err, errRecoveryMode) {
			t.Fatal("restricted startup did not defer overwrite", err)
		}
		if data, err := os.ReadFile(filepath.Join(root.Path, j.Stage)); err != nil || string(data) != string(encoded) {
			t.Fatal("restricted startup touched stage", err)
		}
	}
	restartForRecovery(t, m, config.Controlled)
	check(t, m.recoverPublications(ctx, root.Group))
	check(t, m.DB.FinishRecovery(ctx, root.Group))
	if _, err := os.Stat(filepath.Join(root.Path, j.Stage)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("controlled restart did not retire owned stage", err)
	}
	if data, err := os.ReadFile(source); err != nil || string(data) != string(original) {
		t.Fatal("source changed on recovery", err)
	}
}

func TestPublicationHoldRequiresDestinationEvidence(t *testing.T) {
	ctx := t.Context()
	m := testMonitor(t, engine.Engine{})
	root := m.Roots[0]
	name := filepath.Join(root.Path, "queued.mkv")
	check(t, os.WriteFile(name, []byte("test source"), 0600))
	scan(t, m)
	probe, err := m.DB.Claim(ctx, store.Probe, "local")
	check(t, err)
	plan := media.Plan{ProfileID: "fixture", OutputMode: media.Overwrite, Extension: "mkv"}
	check(t, m.DB.CompleteProbe(ctx, *probe, media.Facts{Bytes: probe.Bytes}, 1, []store.Candidate{{Plan: plan}}, ""))
	task, err := m.DB.Claim(ctx, store.Transcode, "local")
	check(t, err)
	check(t, m.DB.Suspend(ctx, *task, "publication_unsupported"))
	// The sentinel stays healthy throughout. An adjacent monitor cannot
	// satisfy this queued overwrite, even if the directory is writable.
	m.mode = config.Adjacent
	for range 2 {
		check(t, m.Check(ctx, root.ID))
		roots, err := m.DB.Roots(ctx, m.Roots)
		check(t, err)
		if roots[0].Status != "held" || roots[0].Reason != "publication_unsupported" {
			t.Fatal("marker check bypassed failed write preflight", roots)
		}
	}
	m.mode = config.Controlled
	check(t, m.DB.SetPaused(ctx, true))
	check(t, m.Check(ctx, root.ID))
	roots, err := m.DB.Roots(ctx, m.Roots)
	check(t, err)
	if roots[0].Status != "held" {
		t.Fatal("paused monitor performed write challenge")
	}
	check(t, m.DB.SetPaused(ctx, false))
	check(t, m.Check(ctx, root.ID))
	roots, err = m.DB.Roots(ctx, m.Roots)
	check(t, err)
	if roots[0].Status != "recovering" {
		t.Fatal("no healthy destination evidence", roots)
	}
	if task, err := m.DB.Claim(ctx, store.Transcode, "local"); err != nil || task != nil {
		t.Fatal("single successful preflight reopened the gate", err)
	}
	if got := m.checkDestination(ctx, root, store.WriteCheck{Path: "queued.mkv", Bytes: 1 << 60, Reason: "insufficient_space"}); got != "insufficient_space" {
		t.Fatal("insufficient space accepted", got)
	}
	entries, err := os.ReadDir(root.Path)
	check(t, err)
	if len(entries) != 2 {
		t.Fatal("destination check leaked scratch files")
	}
}
