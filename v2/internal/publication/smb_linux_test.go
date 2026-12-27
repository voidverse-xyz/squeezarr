package publication

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

func TestSMBMountPolicy(t *testing.T) {
	for _, opts := range []string{"vers=3.1.1,cache=strict", "vers=3.0,cache=none", "vers=2.1,cache=strict", "vers=3.1.1,cache=loose", "vers=3.1.1,cache=strict,nobrl", "vers=3.1.1,cache=strict,nostrictsync"} {
		line := "31 2 0:3 / /data rw - cifs share rw," + opts
		err := smbOptions(bufio.NewScanner(strings.NewReader(line)), "31")
		want := opts == "vers=3.1.1,cache=strict" || opts == "vers=3.0,cache=none"
		if (err == nil) != want {
			t.Fatal(opts, err)
		}
		if !errors.Is(smbOptions(bufio.NewScanner(strings.NewReader(line)), "32"), ErrMountChanged) {
			t.Fatal("accepted different mount")
		}
	}
}

// The opt-in integration fixture uses only a fresh subdirectory on a mounted
// test share. Worker output and the Go test workspace stay on local storage.
func TestSMBPublication(t *testing.T) {
	base := os.Getenv("SQUEEZARR_TEST_SMB_DIR")
	if base == "" {
		t.Skip("set SQUEEZARR_TEST_SMB_DIR to a disposable mounted test share")
	}
	if ok, err := OnSMB(base); err != nil || !ok {
		t.Fatal("expected CIFS mount", err)
	}
	for _, scenario := range []string{"adjacent", "overwrite", "retained", "interrupted", "partial", "changed", "corrupt", "collision"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			dir, err := os.MkdirTemp(base, "case-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(dir); err != nil {
					t.Error(err)
				}
			})
			f := &fixture{t: t}
			root := config.Root{ID: "smb", Path: dir, Marker: "test-share"}
			f.publisher = Publisher{Root: root, Controlled: true, Save: f.save}
			f.write(storage.MarkerName, root.Marker)
			f.write("movie.mkv", originalData)
			time.Sleep(smbSettle)
			local := filepath.Join(t.TempDir(), "encoded")
			if err := os.WriteFile(local, []byte(encodedData), 0600); err != nil {
				t.Fatal(err)
			}
			f.encoded, err = os.Open(local)
			if err != nil {
				t.Fatal(err)
			}
			defer f.encoded.Close()
			src, err := os.Open(f.path("movie.mkv"))
			if err != nil {
				t.Fatal(err)
			}
			info, err := storage.Inspect(src)
			src.Close()
			if err != nil {
				t.Fatal(err)
			}
			f.request = Request{Source: "movie.mkv", Identity: info.Identity, SourceDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(originalData))),
				OutputDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(encodedData))), Plan: media.Plan{OutputMode: media.Overwrite, Extension: "mkv"}, Retention: Zero}
			if scenario == "adjacent" || scenario == "collision" {
				f.adjacent()
			}
			if scenario == "retained" {
				f.request.Retention = Retain
			}
			if err := Preflight(ctx, root, f.request.Source, f.request.Plan.OutputMode == media.Overwrite, 1); err != nil {
				t.Fatal("preflight", err)
			}
			if _, err := f.publisher.Prepare(ctx, f.request, f.encoded); !errors.Is(err, ErrInvalid) {
				t.Fatal("missing verification accepted", err)
			}
			f.request.Verified = &media.Facts{Digest: f.request.OutputDigest, Bytes: int64(len(encodedData))}
			if scenario == "partial" {
				f.interrupt(Uploading, true)
				if _, err := f.publisher.Prepare(ctx, f.request, f.encoded); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				f.write(f.durable.Stage, "part")
				j := f.restart()
				f.check(j.Stage, "part")
				f.check(j.Source, originalData)
				return
			}
			j := f.stage()
			if scenario == "interrupted" {
				f.interrupt(BackedUp, false)
			}
			if scenario == "corrupt" {
				f.write(j.Stage, "corrupt")
			}
			if scenario == "collision" {
				f.after = func(intent Journal) error {
					if intent.Phase == Promoting {
						f.write(intent.Destination, "external release")
					}
					return nil
				}
			}
			if scenario == "changed" {
				f.write(j.Source, "new source")
			}
			j, err = f.publisher.Commit(ctx, j)
			switch scenario {
			case "changed", "corrupt":
				if err == nil {
					t.Fatal("changed media published")
				}
				want := originalData
				if scenario == "changed" {
					want = "new source"
				}
				f.check(j.Source, want)
			case "collision":
				if !errors.Is(err, ErrConflict) {
					t.Fatal("late collision was not refused", err)
				}
				f.check(j.Source, originalData)
				f.check(j.Destination, "external release")
				f.check(j.Stage, encodedData)
			case "interrupted":
				if !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				writer, err := os.OpenFile(f.path(j.Backup), os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Close()
				recovered := false
				f.publisher.OnLease = func(_ context.Context, event LeaseEvent) {
					if event.Operation != "reconcile" {
						t.Fatal(event)
					}
					if event.Attempt == 1 {
						if event.Delay != time.Second {
							t.Fatal(event)
						}
						if err := writer.Close(); err != nil {
							t.Fatal(err)
						}
					}
					recovered = event.Err == nil
				}
				f.restart()
				if !recovered {
					t.Fatal("recovery did not retry the backup lease")
				}
				f.check(j.Source, originalData)
			default:
				if err != nil {
					t.Fatal(j.Phase, err)
				}
				f.check(j.Destination, encodedData)
				if scenario == "adjacent" {
					f.check(j.Source, originalData)
				}
				if scenario == "overwrite" {
					f.missing(j.Backup)
				}
				if scenario == "retained" {
					if _, err := f.publisher.Reverse(ctx, j); err != nil {
						t.Fatal(err)
					}
					f.check(j.Source, originalData)
				}
			}
		})
	}
}
