package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func exportArgs(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"roots": `[{"id":"movie","path":"/archive","virtualPath":"/archive","marker":"private-enrollment"}]`,
		"settings": `[{"settingsId":"main","processingPaused":false,"transcodeSettings":[
   {"id":"private-id","name":"Private label","enabled":false,"flags":"-map 0 -c copy","suffix":".test"}]}]`,
		"files": `{"fileId":"test","path":"/archive/private.mkv","size":120,"status":"failed","errorMessage":"private error"}`,
		"jobs":  "[]",
	}
	for key, value := range files {
		if err := os.WriteFile(filepath.Join(dir, key+".json"), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"-source", dir, "-roots", filepath.Join(dir, "roots.json")}
}

func execute(t *testing.T, args []string, wantCode int) response {
	t.Helper()
	var out, diagnostics bytes.Buffer
	code := run(t.Context(), args, &out, &diagnostics)
	if code != wantCode {
		t.Fatalf("exit %d, want %d (%s %s)", code, wantCode, out.String(), diagnostics.String())
	}
	if strings.Contains(out.String(), "private-enrollment") || strings.Contains(diagnostics.String(), "private") {
		t.Fatal("disclosed private enrollment or arguments")
	}
	if !slices.Contains(args, "-private-review") && strings.Contains(strings.ToLower(out.String()), "private") {
		t.Fatal("default report exposed private fields")
	}
	var result response
	if out.Len() != 0 {
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func TestDryRunAndExplicitApply(t *testing.T) {
	args := exportArgs(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	report := execute(t, args, 0)
	if report.Mode != "dry-run" || !report.Verified || len(report.Digest) != 64 || report.OriginalPause || !report.ForcedPause {
		t.Fatal("missing dry-run evidence")
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		t.Fatal("dry run left a database")
	}
	local := execute(t, append(slices.Clone(args), "-private-review"), 0)
	if local.Settings == nil || len(local.Settings.Profiles) != 4 || local.Settings.Profiles[3].Name != "Private label" || local.Digest != report.Digest {
		t.Fatal("missing local review details")
	}
	target := filepath.Join(tmp, "review")
	apply := append(slices.Clone(args), "-apply", "-target", target, "-manifest")
	if result := execute(t, append(apply, "wrong"), 1); result.Error != "manifest_changed" {
		t.Fatal(result.Error)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatal("changed manifest created a database")
	}
	for range 2 {
		done := execute(t, append(apply, report.Digest), 0)
		if done.Mode != "apply" || !done.Verified || done.Digest != report.Digest {
			t.Fatal("invalid import receipt")
		}
	}
}

func TestRefusesBadOptionsAndBlockedExports(t *testing.T) {
	args := exportArgs(t)
	for _, extra := range [][]string{{"-apply"}, {"-target", "private-target"}, {"-source-version", "older"}, {"-unknown-private-option"}} {
		execute(t, append(slices.Clone(args), extra...), 2)
	}
	if err := os.WriteFile(filepath.Join(args[1], "files.json"), []byte(`{"fileId":"test","path":"/archive/private.mkv","activePhase":"preparing"}`), 0600); err != nil {
		t.Fatal(err)
	}
	result := execute(t, args, 1)
	if result.Error != "blocking_discrepancies" || result.Blockers["unresolved_file_ownership"] != 1 {
		t.Fatal("active journal not blocked")
	}
	target := filepath.Join(t.TempDir(), "blocked")
	execute(t, append(args, "-apply", "-target", target, "-manifest", result.Digest), 1)
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatal("blocked assessment modified the target")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out, diagnostics bytes.Buffer
	if run(ctx, args, &out, &diagnostics) != 1 || diagnostics.String() != "interrupted\n" {
		t.Fatal("cancellation lost")
	}
}

func TestOfflineActivationRequiresExplicitVerifiedReview(t *testing.T) {
	args := exportArgs(t)
	t.Setenv("TMPDIR", t.TempDir())
	dry := execute(t, args, 0)
	target := filepath.Join(t.TempDir(), "review")
	write := append(slices.Clone(args), "-target", target, "-manifest", dry.Digest)
	act := append(slices.Clone(write), "-activate")
	execute(t, append(slices.Clone(args), "-activate"), 2)
	execute(t, append(slices.Clone(act), "-apply"), 2)
	before := execute(t, act, 1)
	if before.Verified || before.Error != "unsafe_import_target" {
		t.Fatal("activation must require a completed import")
	}
	execute(t, append(slices.Clone(write), "-apply"), 0)
	receipt := execute(t, act, 0)
	if !receipt.Verified || receipt.Mode != "activate" || !receipt.ForcedPause || receipt.Digest != dry.Digest {
		t.Fatal("bad activation receipt")
	}
	if again := execute(t, act, 1); again.Error != "already_activated" {
		t.Fatal("duplicate activation accepted", again.Error)
	}
}

// Run separately in the bounded offline lab to keep ordinary unit tests fast.
func TestLargeOfflineRehearsal(t *testing.T) {
	if os.Getenv("SQUEEZARR_TEST_IMPORT_VOLUME") != "1" {
		t.Skip("set SQUEEZARR_TEST_IMPORT_VOLUME=1 for the 50,000-file rehearsal")
	}
	args := exportArgs(t)
	stream, err := os.Create(filepath.Join(args[1], "files.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 50000; i > 0; i-- {
		_, err := fmt.Fprintf(stream, `{"fileId":"f%05d","path":"/archive/%05d.mkv","size":40000000000,"status":"transcoded","transcodeResults":[{"settingId":"default-hevc","inputSize":40000000000,"outputSize":20000000000,"outputPath":"/archive/%05d.hevc.mkv","status":"done"}]}`+"\n", i, i, i)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	report := execute(t, args, 0)
	if report.Totals.Bytes != 2_000_000_000_000_000 || report.Totals.Exclusions != 50000 || report.Totals.Results != 50000 {
		t.Fatal("large export discrepancy")
	}
}

func TestReadOnlyExportAndPrivateTarget(t *testing.T) {
	args := exportArgs(t)
	source := args[1]
	for _, name := range []string{"files", "jobs", "settings", "roots"} {
		if err := os.Chmod(filepath.Join(source, name+".json"), 0400); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(source, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(source, 0700); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("TMPDIR", t.TempDir())
	report := execute(t, args, 0)
	parent := t.TempDir()
	target := filepath.Join(parent, "review")
	apply := append(slices.Clone(args), "-apply", "-target", target, "-manifest", report.Digest)
	if report := execute(t, apply, 0); !report.Verified {
		t.Fatal("read-only migration failed")
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("target must be private")
	}
	if err := os.Chmod(target, 0755); err != nil {
		t.Fatal(err)
	}
	if report := execute(t, apply, 1); report.Error != "unsafe_import_target" {
		t.Fatal("permissive target accepted")
	}
}
