package remote

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/engine"
)

func TestSpoolRejectsAliasesAndReplacements(t *testing.T) {
	d, err := directory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	id := "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	obj, err := createScratch(d, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := createScratch(d, id); err == nil {
		t.Fatal("duplicate scratch clobbered original")
	}
	if _, err := obj.writer.WriteString("payload"); err != nil {
		t.Fatal(err)
	}
	if err := obj.seal(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(d.Name(), obj.reader.Name())
	if err := os.Rename(path, path+".held"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".held", path); err != nil {
		t.Fatal(err)
	}
	if _, err := openObject(d, id, false); err == nil {
		t.Error("followed scratch symlink")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path+".held", path); err != nil {
		t.Fatal(err)
	}
	if _, err := openObject(d, id, false); err == nil {
		t.Error("accepted multiply linked output")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := obj.remove(); !errors.Is(err, ErrCleanup) {
		t.Fatal("cleanup accepted replaced inode")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "replacement" {
		t.Fatal("replacement was disturbed")
	}
}

func TestFailedEncodeRetiresOnlyScratch(t *testing.T) {
	for _, failure := range []error{engine.ErrEncode, engine.ErrOutputLimit} {
		t.Run(failure.Error(), func(t *testing.T) {
			l := newLab(t, nil)
			w := l.start(t, fakeTools{encode: func(ctx context.Context, _, f *os.File, _ engine.Plan, _ func(engine.Progress)) error {
				f.WriteString("partial")
				return failure
			}})
			if _, err := l.pool.Encode(t.Context(), w.ID, l.job(), nil); !errors.Is(err, failure) || errors.Is(err, ErrCleanup) {
				t.Fatalf("worker reported %v", err)
			}
			l.checkClean(t)
		})
	}
}

func TestReadyCallbackTracksAuthorizedLifetime(t *testing.T) {
	l := newLab(t, nil)
	events := make(chan bool, 4)
	l.cfg.OnReady = func(v bool) { events <- v }
	l.start(t, fakeTools{})
	expectReady := func(want bool) {
		t.Helper()
		select {
		case got := <-events:
			if got != want {
				t.Errorf("ready=%v, want %v", got, want)
			}
		case <-time.After(time.Second):
			t.Fatal("health callback not invoked")
		}
	}
	expectReady(false)
	expectReady(true)
	l.pool.Close()
	expectReady(false)
	l.checkClean(t)
}

func TestDisconnectCancelsAndCleans(t *testing.T) {
	l := newLab(t, nil)
	working := make(chan struct{})
	stopped := make(chan struct{})
	w := l.start(t, fakeTools{encode: func(ctx context.Context, _, f *os.File, _ engine.Plan, _ func(engine.Progress)) error {
		f.WriteString("partial")
		close(working)
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}})
	result := make(chan error, 1)
	go func() { _, err := l.pool.Encode(t.Context(), w.ID, l.job(), nil); result <- err }()
	select {
	case <-working:
	case <-time.After(2 * time.Second):
		t.Fatal("job not started")
	}
	l.pool.Close()
	select {
	case err := <-result:
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("lost session returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("job not revoked")
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not cancel")
	}
	waitFor(t, func() bool { entries, err := os.ReadDir(l.cfg.SpoolDir); return err == nil && len(entries) == 0 })
	l.checkClean(t)
}

func TestLocalResources(t *testing.T) {
	for range 10 {
		t.Run("sample", func(t *testing.T) {
			t.Parallel()
			if m := Resources(); !m.valid() || m.AvailableBytes != 0 {
				t.Errorf("invalid local resource snapshot: %+v", m)
			}
		})
	}
}
