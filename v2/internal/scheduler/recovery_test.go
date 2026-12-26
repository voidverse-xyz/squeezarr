package scheduler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/storage"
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

func TestPublicationTransportFailuresHoldStorage(t *testing.T) {
	for _, err := range []error{unix.EHOSTUNREACH, unix.ETIMEDOUT, unix.ECONNRESET, unix.ENETDOWN, unix.ESTALE, unix.ENOTCONN, unix.EIO} {
		var fault storageFault
		if !errors.As(publishError(&os.PathError{Op: "copy", Err: err}), &fault) || !disconnected(err) {
			t.Fatal("network fault charged to file", err)
		}
	}
	for _, err := range []error{publication.ErrConflict, publication.ErrMountChanged, publication.ErrChanged, storage.ErrWrongMarker} {
		if disconnected(err) {
			t.Fatal("unsafe automatic recovery", err)
		}
	}
}

// Lose the acknowledgment for source -> backup and hide only the synthetic
// root's marker. Neither the failed call nor the first health sample may
// release the queue or retry the rename.
func TestSMBReconnectAfterBackup(t *testing.T) {
	base := os.Getenv("SQUEEZARR_TEST_SMB_DIR")
	if base == "" {
		t.Skip("requires a disposable SMB directory")
	}
	ctx := t.Context()
	m := testMonitor(t, engine.Engine{})
	useSMB(t, m, base)
	m.mode = config.Controlled
	root := m.Roots[0]
	name := filepath.Join(root.Path, "clip.mkv")
	original, encoded := []byte("original video content"), []byte("encoded")
	check(t, os.WriteFile(name, original, 0600))
	time.Sleep(1500 * time.Millisecond)
	scan(t, m)
	probe, err := m.DB.Claim(ctx, store.Probe, "local")
	check(t, err)
	plan := media.Plan{ProfileID: "fixture", OutputMode: media.Overwrite, Extension: "mkv"}
	check(t, m.DB.CompleteProbe(ctx, *probe, media.Facts{Bytes: probe.Bytes}, 1, []store.Candidate{{Plan: plan}}, ""))
	task, err := m.DB.Claim(ctx, store.Transcode, "local")
	check(t, err)
	candidate := filepath.Join(t.TempDir(), "encoded")
	check(t, os.WriteFile(candidate, encoded, 0600))
	f, err := os.Open(candidate)
	check(t, err)
	defer f.Close()
	facts := &media.Facts{Bytes: int64(len(encoded)), Digest: fmt.Sprintf("%x", sha256.Sum256(encoded))}
	session := store.PublicationSession{Store: m.DB, Task: *task, Verified: facts}
	pub := m.publisher(root, &session)
	marker := filepath.Join(root.Path, storage.MarkerName)
	pub.Save = func(ctx context.Context, j publication.Journal) error {
		if j.Phase == publication.BackedUp {
			check(t, os.Rename(marker, marker+".offline"))
			return unix.EHOSTDOWN
		}
		return session.Save(ctx, j)
	}
	j, err := pub.Prepare(ctx, publication.Request{Source: task.Path, Identity: task.Identity, Plan: plan, Retention: publication.Zero,
		SourceDigest: fmt.Sprintf("%x", sha256.Sum256(original)), OutputDigest: facts.Digest, Verified: facts}, f)
	check(t, err)
	_, err = pub.Commit(ctx, j)
	if !errors.Is(err, unix.EHOSTDOWN) {
		t.Fatal("failed to simulate interruption", err)
	}
	err = m.afterError(ctx, j.ID, err)
	var fault storageFault
	if !errors.As(err, &fault) || fault.reason != "publication_recovery" {
		t.Fatal(err)
	}
	check(t, m.settleError(ctx, *task, err))
	check(t, os.Rename(marker+".offline", marker))
	check(t, m.Check(ctx, root.ID))
	check(t, m.resumeTransfers(ctx, root.Group))
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatal("premature recovery", err)
	}
	if _, err := m.DB.Epoch(ctx, root.ID); !errors.Is(err, store.ErrHeld) {
		t.Fatal("lost recovery hold", err)
	}
	time.Sleep(10100 * time.Millisecond)
	check(t, m.Check(ctx, root.ID))
	check(t, m.resumeTransfers(ctx, root.Group))
	check(t, m.resumeTransfers(ctx, root.Group))
	data, err := os.ReadFile(name)
	check(t, err)
	if !bytes.Equal(data, original) {
		t.Fatal("original lost")
	}
	prior, err := m.DB.Publication(ctx, j.ID)
	check(t, err)
	if !prior.Settled || prior.Journal.Phase != publication.RolledBack {
		t.Fatal(prior.Journal.Phase)
	}
	_, err = m.DB.Epoch(ctx, root.ID)
	check(t, err)
}
