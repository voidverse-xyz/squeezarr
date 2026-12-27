package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/storage"
)

func homeLab(t *testing.T) *lab {
	t.Helper()
	l := newLab(t, func(c *PoolConfig) {
		c.HomeLAN = true
		c.SpoolDir = filepath.Join(t.TempDir(), "absent")
	})
	l.cfg.HomeLAN = true
	l.cfg.Roots[0].Path = l.pool.cfg.Roots[0].Path
	return l
}

func TestHomeLANOnlyDeliversTheAssignedStage(t *testing.T) {
	l := homeLab(t)
	payload := make([]byte, 3*maxMessage+17)
	rand.Read(payload)
	job := l.job()
	job.RelativePath = "films/video.mkv"
	parent := filepath.Join(l.cfg.Roots[0].Path, "films")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(parent, "video.mkv")
	if err := os.WriteFile(source, []byte(testSource), 0400); err != nil {
		t.Fatal(err)
	}
	first := storage.RenderPath(job.RelativePath, job.Lease)
	stage := filepath.Join(l.cfg.Roots[0].Path, first)
	w := l.start(t, fakeTools{encode: func(_ context.Context, src, dst *os.File, _ engine.Plan, _ func(engine.Progress)) error {
		if _, err := src.Write([]byte("unsafe")); err == nil {
			return errors.New("writable source")
		}
		if _, err := os.Stat(stage); !os.IsNotExist(err) {
			return errors.New("worker wrote into library before rendering finished")
		}
		_, err := dst.Write(payload)
		return err
	}})
	out, err := l.pool.Encode(t.Context(), w.ID, job, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.File != nil || out.Bytes != int64(len(payload)) || out.SHA256 != hashBytes(payload) {
		t.Fatal("expected metadata only")
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(stage)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatal("stage missing after receipt", err)
	}
	original, err := os.ReadFile(source)
	if err != nil || string(original) != testSource {
		t.Fatal("source modified")
	}
	if names, err := os.ReadDir(parent); err != nil || len(names) != 2 {
		t.Fatal("unexpected extra copies", names)
	}
	if !storage.Reserved(first) || first == storage.RenderPath(job.RelativePath, rand.Text()) {
		t.Fatal("stage not reserved per attempt")
	}
	if _, err := os.Stat(l.pool.cfg.SpoolDir); !os.IsNotExist(err) {
		t.Fatal("monitor used scratch")
	}
	l.checkClean(t)
}

func TestHomeLANRejectsUnsafeStageAndNeverOverwrites(t *testing.T) {
	l := homeLab(t)
	job := l.job()
	o := offer{Owner: owner{ID: job.ID, Lease: job.Lease, Scratch: rand.Text()}, RootID: job.RootID, RelativePath: job.RelativePath, ExpectedSHA256: job.ExpectedSHA256, Args: job.Plan.Args, Extension: job.Plan.Extension, MaxBytes: job.MaxBytes}
	root, err := storage.Open(l.cfg.Roots[0])
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, err := root.Source(job.RelativePath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	valid := storage.RenderPath(job.RelativePath, job.Lease)
	for _, bad := range []string{job.RelativePath, "../" + valid, "other/" + valid, "/" + valid, storage.RenderPath(job.RelativePath, rand.Text()), "video.hevc.mkv"} {
		o.Stage = bad
		if o.validate() == nil {
			t.Fatal("allowed unassigned path", bad)
		}
		if _, _, err := copyRender(t.Context(), root, o, f, nil); !errors.Is(err, ErrProtocol) {
			t.Fatal("unsafe path", bad, err)
		}
	}
	o.Stage = valid
	path := filepath.Join(l.cfg.Roots[0].Path, valid)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := copyRender(ctx, root, o, f, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := os.Symlink(job.RelativePath, path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := copyRender(t.Context(), root, o, f, nil); !errors.Is(err, ErrStorage) {
		t.Fatal("followed symlink", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := copyRender(t.Context(), root, o, f, nil); !errors.Is(err, ErrStorage) {
		t.Fatal("overwrote prior output", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "existing" {
		t.Fatal("changed occupied stage")
	}
	l.checkClean(t)
}

func TestHomeLANRequiresBothPeersAndPrivateWorkerScratch(t *testing.T) {
	for _, tc := range []string{"shared-worker", "shared-monitor", "unsafe-spool", "read-only-library"} {
		t.Run(tc, func(t *testing.T) {
			l := homeLab(t)
			r := l.instance(t)
			r.hello.HomeLAN = true
			r.mountAllowed = writableMount
			switch tc {
			case "shared-worker":
				r.cfg.HomeLAN = false
				r.hello.HomeLAN = false
			case "shared-monitor":
				l.pool.cfg.HomeLAN = false
			case "unsafe-spool":
				if err := os.Chmod(r.cfg.SpoolDir, 0777); err != nil {
					t.Fatal(err)
				}
			case "read-only-library":
				r.mountAllowed = func(*os.File) bool { return false }
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if err := r.connect(ctx); err == nil || ctx.Err() != nil {
				t.Fatal("invalid worker admitted", err)
			}
			l.checkClean(t)
		})
	}
}

func TestHomeLANRequiresStageAndRejectsBinaryTransferRequests(t *testing.T) {
	l := homeLab(t)
	r := l.instance(t)
	w := workLoop{runner: r}
	j := l.job()
	o := offer{Owner: owner{ID: j.ID, Lease: j.Lease, Scratch: rand.Text()}, RootID: j.RootID, RelativePath: j.RelativePath, ExpectedSHA256: j.ExpectedSHA256, Args: j.Plan.Args, Extension: j.Plan.Extension, MaxBytes: j.MaxBytes}
	if err := w.start(o); !errors.Is(err, ErrProtocol) {
		t.Fatal("missing stage accepted", err)
	}
	if err := w.handle(frame{Type: "fetch"}); !errors.Is(err, ErrProtocol) {
		t.Fatal("legacy fetch accepted", err)
	}
	o.Stage = storage.RenderPath(o.RelativePath, o.Owner.Lease)
	r.cfg.HomeLAN = false
	if err := w.start(o); !errors.Is(err, ErrProtocol) {
		t.Fatal("stage outside home mode", err)
	}
}
