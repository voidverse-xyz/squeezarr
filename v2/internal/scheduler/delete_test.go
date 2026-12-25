package scheduler

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
	"squeezarr/v2/internal/store"
)

func deletionMonitor(t *testing.T) (*Monitor, store.File, string) {
	t.Helper()
	m := testMonitor(t, engine.Engine{})
	ctx := t.Context()
	name := filepath.Join(m.Roots[0].Path, "movie.mkv")
	check(t, os.WriteFile(name, []byte("synthetic video"), 0600))
	scan(t, m)
	probe, err := m.DB.Claim(ctx, store.Probe, "local")
	check(t, err)
	if probe == nil {
		t.Fatal("missing synthetic probe")
	}
	check(t, m.DB.CompleteProbe(ctx, *probe, media.Facts{Bytes: 15}, 1, nil, ""))
	check(t, m.DB.SetPaused(ctx, true))
	page, err := m.DB.Files(ctx, store.Filter{})
	check(t, err)
	if len(page.Items) != 1 {
		t.Fatal("missing synthetic source")
	}
	m.mode = config.Controlled
	return m, page.Items[0], name
}

func TestDeletionPreviewAndAuthorization(t *testing.T) {
	ctx := t.Context()
	m, file, name := deletionMonitor(t)
	m.mode = config.Adjacent
	if _, err := m.Deletion(ctx, file.ID, "", file.Revision); !errors.Is(err, store.ErrHeld) {
		t.Fatal(err)
	}
	m.mode = config.Controlled
	check(t, m.DB.SetPaused(ctx, false))
	if _, err := m.Deletion(ctx, file.ID, "", file.Revision); !errors.Is(err, store.ErrHeld) {
		t.Fatal(err)
	}
	check(t, m.DB.SetPaused(ctx, true))
	scope, err := m.Deletion(ctx, file.ID, "", file.Revision)
	check(t, err)
	if len(scope.Items) != 1 || scope.Items[0].Path != "/data/movie.mkv" || scope.Items[0].Bytes != file.Bytes || scope.Items[0].Role != "source" {
		t.Fatal("incorrect preview")
	}
	for _, bad := range []string{"", "invalid"} {
		if err := m.Delete(ctx, file.ID, "", file.Revision, bad); !errors.Is(err, store.ErrConflict) {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(name); err != nil {
		t.Fatal("changed media without valid approval")
	}
	check(t, m.Delete(ctx, file.ID, "", file.Revision, scope.Confirmation))
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("source still present")
	}
	if err := m.Delete(ctx, file.ID, "", file.Revision, scope.Confirmation); err == nil {
		t.Fatal("replayed confirmation")
	}
}

func TestDeletionStaleSourceAfterPreview(t *testing.T) {
	m, file, name := deletionMonitor(t)
	ctx := t.Context()
	scope, err := m.Deletion(ctx, file.ID, "", file.Revision)
	check(t, err)
	check(t, os.Rename(name, name+".prior"))
	check(t, os.WriteFile(name, []byte("synthetic video"), 0600))
	if err := m.Delete(ctx, file.ID, "", file.Revision, scope.Confirmation); !errors.Is(err, store.ErrConflict) {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); err != nil {
		t.Fatal("replacement removed")
	}
	pending, err := m.DB.PendingRemovals(ctx, m.Roots[0].Group, "")
	check(t, err)
	if len(pending) != 0 {
		t.Fatal("created journal for changed source")
	}
}

func TestDeletionInterruptedAndAmbiguous(t *testing.T) {
	for _, scenario := range []string{"precommit", "committed", "conflict"} {
		t.Run(scenario, func(t *testing.T) {
			m, file, name := deletionMonitor(t)
			ctx := t.Context()
			scope, err := m.Deletion(ctx, file.ID, "", file.Revision)
			check(t, err)
			op, err := m.DB.SelectRemoval(ctx, file.ID, "", file.Revision, scope.Confirmation)
			check(t, err)
			remover, err := m.remover(op)
			check(t, err)
			stop := errors.New("simulated interruption")
			remover.Save = func(ctx context.Context, j publication.RemovalJournal) error {
				if j.Phase == publication.RemovalCommitted && scenario != "committed" {
					return stop
				}
				if err := op.Save(ctx, j); err != nil {
					return err
				}
				if j.Phase == publication.RemovalCommitted {
					return stop
				}
				return nil
			}
			if _, err := remover.Remove(ctx, op.Plan()); !errors.Is(err, stop) {
				t.Fatal(err)
			}
			if scenario == "conflict" {
				check(t, os.WriteFile(name, []byte("do not touch"), 0600))
			} else {
				for _, mode := range []string{config.Disabled, config.Adjacent} {
					restartForRecovery(t, m, mode)
					if err := m.recoverRemovals(ctx, m.Roots[0].Group); !errors.Is(err, errRecoveryMode) {
						t.Fatal("unprivileged recovery was not deferred", err)
					}
					if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("restricted startup touched a withdrawn file", err)
					}
				}
				restartForRecovery(t, m, config.Controlled)
			}
			check(t, m.recoverRemovals(ctx, m.Roots[0].Group))
			if scenario != "conflict" {
				check(t, m.DB.FinishRecovery(ctx, m.Roots[0].Group))
			}
			data, err := os.ReadFile(name)
			switch scenario {
			case "committed":
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("committed source restored")
				}
			case "precommit":
				if err != nil || string(data) != "synthetic video" {
					t.Fatal("failed to restore")
				}
			case "conflict":
				if err != nil || string(data) != "do not touch" {
					t.Fatal("overwrote external occupant")
				}
				if err := m.DB.SetPaused(ctx, false); err == nil {
					t.Fatal("resumed despite ambiguous cleanup")
				}
				roots, err := m.DB.Roots(ctx, m.Roots)
				check(t, err)
				if len(roots) != 1 || roots[0].Status != "held" {
					t.Fatal("missing durable storage hold")
				}
			}
		})
	}
}

// Exercise retained rejections and manual replacement against the real
// restricted media engine. All files live in the disposable test directory.
func TestRemovePublishedMedia(t *testing.T) {
	if os.Getenv("SQUEEZARR_TEST_MEDIA") != "1" {
		t.Skip("opt in inside isolated FFmpeg image")
	}
	ctx := t.Context()
	m := testMonitor(t, engine.Engine{})
	m.mode = config.Controlled
	source, before := synthetic(t, m)
	accepted := media.ProductionProfiles()[0]
	accepted.OutputMode = media.Adjacent
	accepted.Suffix = ".accepted"
	retained := accepted
	retained.ID = "retained"
	retained.Suffix = ".retained"
	retained.DeleteOnReject = false
	retained.Rules.MinSavingsBytes = 1 << 30
	settings, err := m.DB.Settings(ctx)
	check(t, err)
	settings.Profiles[0].Enabled = false
	settings.Profiles = append(settings.Profiles, accepted, retained)
	_, err = m.DB.SaveSettings(ctx, settings)
	check(t, err)
	scan(t, m)
	work(t, m, store.Probe)
	var fileID string
	for range 2 {
		task, err := m.DB.ClaimEncode(ctx, store.Offer{MaxSourceBytes: maxSourceSize, WorkerID: "local", Roots: []string{"library"}, Encoders: []string{"libx265"}})
		check(t, err)
		if task == nil {
			t.Fatal("missing adjacent task")
		}
		fileID = task.FileID
		check(t, m.execute(ctx, *task))
	}
	check(t, m.DB.SetPaused(ctx, true))
	details, err := m.DB.Details(ctx, fileID)
	check(t, err)
	var successful, rejected string
	for _, result := range details.Results {
		if result.Status == "transcoded" {
			successful = result.ID
		}
		if result.Status == "rejected" {
			rejected = result.ID
		}
	}
	if successful == "" || rejected == "" {
		t.Fatalf("unexpected result count %d", len(details.Results))
	}
	all, err := m.Deletion(ctx, fileID, "", details.File.Revision)
	check(t, err)
	if len(all.Items) != 3 {
		t.Fatal("missing retained copy from deletion preview")
	}
	selected, err := m.Deletion(ctx, fileID, rejected, details.File.Revision)
	check(t, err)
	check(t, m.Delete(ctx, fileID, rejected, selected.Revision, selected.Confirmation))
	if _, err := os.Stat(filepath.Join(filepath.Dir(source), "synthetic.retained.mkv")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rejection survived cleanup")
	}
	details, err = m.DB.Details(ctx, fileID)
	check(t, err)
	_, err = m.Replace(ctx, successful, fileID, details.File.Revision)
	check(t, err)
	check(t, m.process(ctx, <-m.manual))
	installed, err := os.ReadFile(source)
	check(t, err)
	if bytes.Equal(installed, before) {
		t.Fatal("manual replacement failed")
	}
	details, err = m.DB.Details(ctx, fileID)
	check(t, err)
	selected, err = m.Deletion(ctx, fileID, successful, details.File.Revision)
	check(t, err)
	check(t, m.Delete(ctx, fileID, successful, selected.Revision, selected.Confirmation))
	same, err := os.ReadFile(source)
	check(t, err)
	if !bytes.Equal(same, installed) {
		t.Fatal("removing an adjacent output changed the installed source")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(source), "synthetic.accepted.mkv")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("adjacent cleanup failed")
	}
}
