package publication

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/storage"
)

func TestSMBLeaseSchedule(t *testing.T) {
	for failures := 0; failures <= 5; failures++ {
		synctest.Test(t, func(t *testing.T) {
			var waits []time.Duration
			var last LeaseEvent
			p := Publisher{OnLease: func(_ context.Context, e LeaseEvent) {
				last = e
				if e.Delay > 0 {
					waits = append(waits, e.Delay)
				}
			}}
			start := time.Now()
			calls := 0
			err := p.retryLease(t.Context(), "commit", func(*directoryPin) error {
				if elapsed := time.Since(start); elapsed != (1<<calls-1)*time.Second {
					t.Fatal("unexpected delay", elapsed)
				}
				calls++
				if calls <= failures {
					return errSMBLease
				}
				return nil
			})
			want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
			if !slices.Equal(waits, want[:min(failures, 4)]) || calls != min(failures+1, 5) {
				t.Fatal(waits, calls)
			}
			if failures == 5 {
				if err != ErrLeaseExhausted || !errors.Is(err, ErrBusy) || !errors.Is(err, unix.EAGAIN) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if failures == 0 && last.Attempt != 0 || failures > 0 && (last.Err != err || last.Attempt != calls || last.Delay != 0) {
				t.Fatal(last)
			}
		})
	}
}

func TestSMBLeaseCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(500*time.Millisecond, cancel)
		start := time.Now()
		calls := 0
		err := (Publisher{}).retryLease(ctx, "commit", func(*directoryPin) error { calls++; return errSMBLease })
		if calls != 1 || time.Since(start) != 500*time.Millisecond || !errors.Is(err, context.Canceled) || !errors.Is(err, ErrLeaseInterrupted) {
			t.Fatal(calls, err)
		}
	})
}

func TestSMBLeaseStopsOnOtherErrors(t *testing.T) {
	for _, failure := range []error{ErrBusy, ErrChanged, ErrConflict, ErrLease, ErrUnsupported, ErrMountChanged, unix.EACCES, unix.EPERM, unix.ENOENT, unix.EAGAIN, unix.EHOSTDOWN, unix.EIO} {
		synctest.Test(t, func(t *testing.T) {
			for _, prior := range []int{0, 1} {
				calls := 0
				err := (Publisher{}).retryLease(t.Context(), "commit", func(*directoryPin) error {
					calls++
					if calls <= prior {
						return errSMBLease
					}
					return failure
				})
				if err != failure || calls != prior+1 {
					t.Fatal(failure, err, calls)
				}
			}
		})
	}
}

func TestSMBLeasePin(t *testing.T) {
	pin := directoryPin{id: "one", mount: 1}
	for _, d := range []*directory{{id: "two", mount: 1}, {id: "one", mount: 2}} {
		if pin.check(d) != ErrMountChanged {
			t.Fatal("changed mount accepted")
		}
	}
}

// Exercise the real kernel lease conflict without requiring a CIFS mount.
func TestLeaseContentionClassification(t *testing.T) {
	f := newFixture(t)
	j := f.stage()
	writer, err := os.OpenFile(f.path(j.Source), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	reader, err := os.Open(f.path(j.Source))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if readLease(reader, true) != errSMBLease {
		t.Fatal("missing SMB conflict")
	}
	f.publisher.OnLease = func(context.Context, LeaseEvent) { t.Fatal("retried local contention") }
	if _, err := f.publisher.Commit(t.Context(), j); err != ErrBusy {
		t.Fatal(err)
	}
	if f.durable != j {
		t.Fatal("commit gate crossed")
	}
}

// Inject the exact acquisition failure before the first commit attempt, then
// exercise normal reopening, proof validation and journal writes on local disk.
func TestSMBLeaseRevalidation(t *testing.T) {
	for _, scenario := range []string{"source", "stage", "offline", "independent", "exhausted"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			j := f.stage()
			other := newFixture(t)
			independent := other.stage()
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				f.publisher.OnLease = func(_ context.Context, event LeaseEvent) {
					if event.Attempt != 1 {
						return
					}
					d, err := f.publisher.lock(j)
					if err != nil {
						t.Fatal("directory still locked", err)
					}
					d.close()
					switch scenario {
					case "source":
						f.write(j.Source, "modified original")
					case "stage":
						f.write(j.Stage, "changed")
					case "offline":
						if err := os.Rename(f.path(storage.MarkerName), f.path("offline")); err != nil {
							t.Fatal(err)
						}
					case "independent":
						done := make(chan struct{})
						go func() {
							defer close(done)
							if _, err := other.publisher.Commit(t.Context(), independent); err != nil {
								t.Error(err)
							}
						}()
						<-done
					}
				}
				_, err := f.publisher.withJournal(t.Context(), j, "commit", func(ctx context.Context, d *directory, j Journal) (Journal, error) {
					calls++
					if calls == 1 || scenario == "exhausted" {
						return j, errSMBLease
					}
					if scenario == "independent" && other.durable.Phase != Clean {
						t.Fatal("independent commit blocked")
					}
					return f.publisher.commit(ctx, d, j)
				})
				switch scenario {
				case "independent":
					if err != nil || f.durable.Phase != Clean {
						t.Fatal(err)
					}
					f.check(j.Source, encodedData)
					return
				case "offline":
					if !errors.Is(err, storage.ErrUnenrolled) {
						t.Fatal(err)
					}
				case "exhausted":
					if err != ErrLeaseExhausted || calls != 5 {
						t.Fatal(calls, err)
					}
				default:
					if !errors.Is(err, ErrChanged) {
						t.Fatal(err)
					}
				}
				if f.durable != j {
					t.Fatal("commit gate crossed")
				}
				f.missing(j.Backup)
				if scenario != "source" {
					f.check(j.Source, originalData)
				}
				if scenario != "stage" {
					f.check(j.Stage, encodedData)
				}
			})
		})
	}
}
