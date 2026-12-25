package publication

import (
	"errors"
	"os"
	"testing"
)

func TestExpiryRemovesOnlyRetainedBackup(t *testing.T) {
	f := newFixture(t)
	j := f.complete()
	if !j.HasBackup() {
		t.Fatal("missing retained backup")
	}
	f.write("library/unrelated", "keep")
	expired, err := f.publisher.Expire(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	if !expired.Expired || expired.HasBackup() || expired.Phase != Clean || expired.Retention != Retain {
		t.Fatal("missing terminal retention evidence")
	}
	f.check(j.Source, encodedData)
	f.check("library/unrelated", "keep")
	f.missing(j.Backup)
	if _, err := f.publisher.Reverse(t.Context(), expired); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := f.publisher.Expire(t.Context(), expired); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestInterruptedExpiry(t *testing.T) {
	for _, phase := range []string{RemovingBackup, Clean} {
		for _, where := range []string{"before", "after"} {
			t.Run(phase+"/"+where, func(t *testing.T) {
				f := newFixture(t)
				j := f.complete()
				f.interrupt(phase, where == "after")
				if _, err := f.publisher.Expire(t.Context(), j); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				resumed := f.restart()
				if phase == RemovingBackup && where == "before" {
					if !resumed.HasBackup() {
						t.Fatal("expired before durable authorization")
					}
					f.check(j.Backup, originalData)
				} else {
					if !resumed.Expired || resumed.HasBackup() {
						t.Fatal("lost expiry decision")
					}
					f.missing(j.Backup)
				}
				f.check(j.Source, encodedData)
			})
		}
	}
}

func TestRetentionDoesNotTrustSameBytesAtReplacedNames(t *testing.T) {
	for _, which := range []string{"backup", "destination"} {
		t.Run(which, func(t *testing.T) {
			f := newFixture(t)
			j := f.complete()
			name, data := j.Backup, originalData
			if which == "destination" {
				name, data = j.Destination, encodedData
			}
			if err := os.Rename(f.path(name), f.path("prior")); err != nil {
				t.Fatal(err)
			}
			f.write(name, data)
			if _, err := f.publisher.Expire(t.Context(), j); !errors.Is(err, ErrChanged) {
				t.Fatal(err)
			}
			if _, err := f.publisher.Reverse(t.Context(), j); !errors.Is(err, ErrChanged) {
				t.Fatal(err)
			}
			f.check(j.Backup, originalData)
			f.check(j.Destination, encodedData)
			f.check("prior", data)
		})
	}
}
