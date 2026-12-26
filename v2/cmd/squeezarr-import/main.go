// Command squeezarr-import assesses three frozen mongoexport JSON files.
// No MongoDB client, media mount or network connection is required.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"squeezarr/v2/internal/legacy"
	"squeezarr/v2/internal/store"
)

type response struct {
	legacy.Report
	Mode     string           `json:"mode"`
	Verified bool             `json:"verified"`
	Error    string           `json:"error,omitempty"`
	Settings *legacy.Settings `json:"privateSettings,omitempty"`
	Examples []legacy.Example `json:"privateExamples,omitempty"`
}

func main() {
	syscall.Umask(0077)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	cancel()
	os.Exit(code)
}

func run(ctx context.Context, args []string, out, diagnostics io.Writer) int {
	options := flag.NewFlagSet("squeezarr-import", flag.ContinueOnError)
	// Avoid echoing an invalid argument (possibly a private path) on errors.
	options.SetOutput(io.Discard)
	source := options.String("source", "", "directory containing settings.json, files.json and jobs.json")
	roots := options.String("roots", "", "private JSON array of root mappings (id, path, virtualPath, marker)")
	version := options.String("source-version", legacy.SourceVersion, "legacy settings schema version")
	review := options.Bool("private-review", false, "include local-only profile text and discrepancy examples")
	apply := options.Bool("apply", false, "write a separate paused review database")
	activate := options.Bool("activate", false, "verify and activate a stopped review database, leaving processing paused")
	target := options.String("target", "", "private import directory, existing and complete for activation")
	expected := options.String("manifest", "", "exact manifestSha256 from a clean dry run")
	if err := options.Parse(args); errors.Is(err, flag.ErrHelp) {
		options.SetOutput(diagnostics)
		fmt.Fprintln(diagnostics, "Offline Squeezarr v1 migration. The default dry run uses a disposable database.")
		options.PrintDefaults()
		return 0
	} else if err != nil || options.NArg() != 0 || *source == "" || *roots == "" || *version != legacy.SourceVersion ||
		(*apply && *activate) || ((*apply || *activate) && (*target == "" || *expected == "")) ||
		(!*apply && !*activate && (*target != "" || *expected != "")) {
		fmt.Fprintln(diagnostics, "invalid_options (see -help)")
		return 2
	}
	mappings, err := legacy.ReadRoots(*roots)
	if err != nil {
		fmt.Fprintln(diagnostics, "invalid_root_mapping")
		return 2
	}
	snapshot, err := legacy.Assess(ctx, *source, mappings)
	if err != nil {
		fmt.Fprintln(diagnostics, reason(err))
		return 1
	}
	result := response{Report: snapshot.Report, Mode: "dry-run"}
	if *review {
		result.Settings = &snapshot.Settings
		result.Examples = snapshot.Examples
	}
	switch {
	case *activate:
		result.Mode = "activate"
		err = store.ActivateLegacy(ctx, *target, snapshot, *expected)
	case *apply:
		result.Mode = "apply"
		err = store.ImportLegacy(ctx, *target, snapshot, *expected)
	default:
		err = rehearse(ctx, snapshot)
	}
	if err != nil {
		result.Error = reason(err)
	} else {
		result.Verified = true
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	if encodeErr := encoder.Encode(result); encodeErr != nil {
		return 1
	}
	if err != nil {
		return 1
	}
	return 0
}

func rehearse(ctx context.Context, snapshot *legacy.Snapshot) error {
	if err := snapshot.Validate(snapshot.Report.Digest); err != nil {
		return err
	}
	if !snapshot.SeparateTarget(filepath.Join(os.TempDir(), "squeezarr-import-check")) {
		return store.ErrImportTarget
	}
	dir, err := os.MkdirTemp("", "squeezarr-import-")
	if err != nil {
		return err
	}
	result := store.ImportLegacy(ctx, dir, snapshot, snapshot.Report.Digest)
	return errors.Join(result, os.RemoveAll(dir))
}

func reason(err error) string {
	switch {
	case errors.Is(err, legacy.ErrBlocked):
		return "blocking_discrepancies"
	case errors.Is(err, legacy.ErrMapping):
		return "invalid_root_mapping"
	case errors.Is(err, legacy.ErrExport):
		return "invalid_export"
	case errors.Is(err, legacy.ErrChanged):
		return "manifest_changed"
	case errors.Is(err, store.ErrImportTarget):
		return "unsafe_import_target"
	case errors.Is(err, store.ErrActivated):
		return "already_activated"
	case errors.Is(err, store.ErrUnsafeHistory):
		return "unresolved_media_ownership"
	case errors.Is(err, store.ErrBusy):
		return "installation_locked"
	case errors.Is(err, store.ErrReconciliation):
		return "reconciliation_failed"
	case errors.Is(err, context.Canceled):
		return "interrupted"
	default:
		return "offline_import_failed"
	}
}
