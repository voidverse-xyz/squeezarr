package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
)

// Supplement the lost-acknowledgment matrix with real process death. The
// child owns the writer lock and lease. Its defers never run, leaving SQLite
// WAL and file operations exactly as they were at the selected boundary.
type crashFixture struct {
	Directory string
	Root      config.Root
	Task      Task
}

func TestReplacementProcessCrash(t *testing.T) {
	if os.Getenv("SQUEEZARR_CRASH_CHILD") == "yes" {
		crashDuringReplacement(t, os.Getenv("SQUEEZARR_CRASH_PHASE"))
		return
	}
	for _, phase := range []string{publication.BackedUp, publication.Published, publication.Committed, publication.RemovingBackup} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReplacementProcessCrash$")
			child.Env = append(os.Environ(), "TMPDIR="+dir, "SQUEEZARR_CRASH_CHILD=yes", "SQUEEZARR_CRASH_PHASE="+phase)
			data, err := child.CombinedOutput()
			var stopped *exec.ExitError
			if !errors.As(err, &stopped) || ctx.Err() != nil || stopped.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child did not reach the expected crash: %v %s", err, data)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "crash.json"))
			require(t, err)
			var saved crashFixture
			require(t, json.Unmarshal(raw, &saved))
			f := &fixture{dir: saved.Directory, source: filepath.Join(saved.Root.Path, saved.Task.Path),
				req:       publication.Request{Plan: media.Plan{OutputMode: media.Overwrite}},
				publisher: publication.Publisher{Root: saved.Root, Controlled: true},
				session:   &PublicationSession{Task: saved.Task}}
			f.db = openTest(t, f.dir)
			t.Cleanup(func() { f.db.Close() })
			ready(t, f.db)
			f.reconcile(t)
			require(t, f.db.FinishRecovery(t.Context(), saved.Root.Group))
			committed := phase == publication.Committed || phase == publication.RemovingBackup
			f.expect(t, committed)
			f.restart(t)
			f.reconcile(t)
			f.expect(t, committed)
		})
	}
}

func crashDuringReplacement(t *testing.T, phase string) {
	f := makeFixture(t, media.Overwrite)
	f.publisher.Save = func(ctx context.Context, j publication.Journal) error {
		if err := f.session.Save(ctx, j); err != nil {
			return err
		}
		if j.Phase == phase {
			raw, err := json.Marshal(crashFixture{f.dir, f.publisher.Root, f.session.Task})
			require(t, err)
			handle, err := os.OpenFile(filepath.Join(os.TempDir(), "crash.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			require(t, err)
			_, err = handle.Write(raw)
			require(t, err)
			require(t, handle.Close())
			require(t, syscall.Kill(os.Getpid(), syscall.SIGKILL))
		}
		return nil
	}
	j, err := f.publisher.Prepare(t.Context(), f.req, f.output)
	require(t, err)
	_, err = f.publisher.Commit(t.Context(), j)
	require(t, err)
	t.Fatal("missed crash point")
}
