package remote

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func spoolFixture(t *testing.T) *runner {
	t.Helper()
	dir, err := directory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dir.Close() })
	return &runner{
		cfg: RunnerConfig{ID: "worker1", Token: rand.Text()}, link: link{session: rand.Text()},
		spool: dir, meter: meter{recovery: true},
	}
}

// Simulate losing every handle without executing the normal cleanup callback.
// The Docker integration also exercises SIGKILL during an actual encode.
func leavePartial(t *testing.T, r *runner) (string, []byte) {
	t.Helper()
	assigned := owner{ID: rand.Text(), Lease: rand.Text(), Scratch: rand.Text()}
	file, err := createScratch(r.spool, assigned.Scratch)
	if err != nil {
		t.Fatal(err)
	}
	defer file.reader.Close()
	defer file.writer.Close()
	marked, err := r.mark(file, assigned)
	if err != nil {
		t.Fatal(err)
	}
	if !marked {
		t.Skip("test volume lacks birth time or user attributes")
	}
	if _, err := file.writer.WriteString("unfinished encode"); err != nil {
		t.Fatal(err)
	}
	var buf [2048]byte
	n, err := unix.Fgetxattr(int(file.reader.Fd()), claimAttribute, buf[:])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(buf[:n], []byte(r.cfg.Token)) {
		t.Fatal("credential persisted in claim")
	}
	return filepath.Join(r.spool.Name(), file.reader.Name()), buf[:n]
}

func TestSpoolRecoversOnlyAuthenticatedPriorOwnership(t *testing.T) {
	r := spoolFixture(t)
	prior, _ := leavePartial(t, r)
	r.session = rand.Text()
	current, _ := leavePartial(t, r)
	unsigned := filepath.Join(r.spool.Name(), "scratch-"+rand.Text())
	other := filepath.Join(r.spool.Name(), "operator-note")
	for _, path := range []string{other, unsigned} {
		if err := os.WriteFile(path, []byte("retained"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.recoverSpool(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(prior); !errors.Is(err, os.ErrNotExist) {
		t.Error("owned partial survived recovery")
	}
	for _, path := range []string{current, unsigned, other} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("unproven file removed: %v", err)
		}
	}
	if r.meter.recovered != 1 || r.meter.unresolved != 2 {
		t.Error("incorrect recovery counters")
	}
}

func TestSpoolPreservesInconclusiveClaims(t *testing.T) {
	for _, name := range []string{"edited attribute", "copied attribute", "moved", "different worker", "new key", "unsupported", "writable by others", "hardlink", "symlink"} {
		t.Run(name, func(t *testing.T) {
			r := spoolFixture(t)
			path, raw := leavePartial(t, r)
			r.session = rand.Text()
			switch name {
			case "edited attribute":
				rec, err := decode[record](raw)
				if err != nil {
					t.Fatal(err)
				}
				forged := bytes.Replace(raw, []byte(rec.Claim.Owner.Lease), []byte(rand.Text()), 1)
				if err := unix.Setxattr(path, claimAttribute, forged, unix.XATTR_REPLACE); err != nil {
					t.Fatal(err)
				}
			case "copied attribute":
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := unix.Setxattr(path, claimAttribute, raw, unix.XATTR_CREATE); err != nil {
					t.Fatal(err)
				}
			case "moved":
				next := filepath.Join(r.spool.Name(), "scratch-"+rand.Text())
				if err := os.Rename(path, next); err != nil {
					t.Fatal(err)
				}
				path = next
			case "different worker":
				r.cfg.ID = "worker2"
			case "new key":
				r.cfg.Token = rand.Text()
			case "unsupported":
				r.meter.recovery = false
			case "writable by others":
				if err := os.Chmod(path, 0666); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(path, path+".other"); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(path, path+".other"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".other", path); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.recoverSpool(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); err != nil || r.meter.recovered != 0 || r.meter.unresolved != 1 {
				t.Fatal("inconclusive scratch was not preserved")
			}
		})
	}
	if !unsupported(unix.EOPNOTSUPP) || unsupported(unix.EIO) {
		t.Error("volume faults confused with unsupported metadata")
	}
}

func TestBusySpoolCannotBeReused(t *testing.T) {
	l := newLab(t, nil)
	live, err := directory(l.cfg.SpoolDir)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err := unix.Flock(int(live.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := l.instance(t).connect(t.Context()); !errors.Is(err, ErrStorage) {
		t.Fatal("busy spool accepted a second worker")
	}
	if len(l.pool.Workers()) != 0 {
		t.Fatal("busy spool registered")
	}
}

func TestPauseDuringRegistrationAndResourceSnapshot(t *testing.T) {
	var p *Pool
	l := newLab(t, func(cfg *PoolConfig) {
		cfg.OnRegister = func(w Worker) (bool, error) {
			return false, p.Pause(w.ID, true)
		}
	})
	p = l.pool
	w := l.start(t, fakeTools{})
	if !w.Paused {
		t.Error("latest desired pause lost during registration")
	}
	if !w.Metrics.valid() || w.Platform != "linux" || w.Architecture == "" || w.Cores < 1 || w.ConnectedAt <= 0 || w.GPUAvailable {
		t.Error("missing runtime identity or unverified accelerator")
	}
	if w.Load != nil {
		*w.Load = -1
		if !p.Workers()[0].Metrics.valid() {
			t.Error("snapshot aliases live measurements")
		}
	}
	then := w.ConnectedAt
	w.update(Resources(), time.Now().Add(time.Hour))
	if w.ConnectedAt != then || w.LastSeen <= then {
		t.Error("heartbeat changed session start")
	}
}
