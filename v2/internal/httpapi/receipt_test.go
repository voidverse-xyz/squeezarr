package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/scheduler"
	"squeezarr/v2/internal/store"
)

func TestReceiptsRequireAuthAndPreserveCommandResponse(t *testing.T) {
	key := store.ID()
	protected, _ := api(t, store.ID())
	protected.call("GET", "commands/receipt", nil, 401, "Idempotency-Key", key)
	c, db := api(t, "")
	c.call("GET", "commands/receipt", nil, 400, "Idempotency-Key", "")
	c.call("GET", "commands/receipt", nil, 404, "Idempotency-Key", key)
	original := c.call("POST", "scans", struct{}{}, 202, "Idempotency-Key", key)
	request := httptest.NewRequest("GET", "/api/v2/commands/receipt", nil)
	request.Header.Set("Idempotency-Key", key)
	id := commandKey(request)
	for _, path := range []string{"commands/receipt", "commands/" + id} {
		got := c.call("GET", path, nil, 202, "Idempotency-Key", key)
		if !bytes.Equal(got, original) {
			t.Fatalf("receipt at %s changed: %s", path, got)
		}
	}
	// Losing the response must never reissue a write. The client must be
	// able to tell a pending claim from an already settled 409 response.
	request.Header.Set("Idempotency-Key", store.ID())
	id = commandKey(request)
	if _, err := db.BeginCommand(t.Context(), id, store.ID()); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"command_pending", "operation_unsettled"} {
		w := httptest.NewRecorder()
		c.handler.ServeHTTP(w, request)
		if w.Code != 409 || !bytes.Contains(w.Body.Bytes(), []byte(fmt.Sprintf("%q", code))) {
			t.Fatal(w.Code, w.Body.String())
		}
		if code == "command_pending" {
			body, _ := json.Marshal(failureResponse(409, "operation_unsettled"))
			if err := db.FinishCommand(t.Context(), id, store.Receipt{Status: 409, Body: body}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestPreviewConfirmationNeverEntersReceipts(t *testing.T) {
	c, _ := api(t, "")
	key := store.ID()
	c.call("POST", "files/sample/deletion", map[string]string{"resultId": ""}, 409, "Idempotency-Key", key, "If-Match", `"1"`)
	c.call("GET", "commands/receipt", nil, 404, "Idempotency-Key", key)
}

func TestReceiptHeaderOnlyIdentifiesRecordedOutcomes(t *testing.T) {
	c, db := api(t, "")
	for _, outcome := range []response{ok("file_updated", nil), failureResponse(404, "not_found"), failureResponse(503, "request_timeout")} {
		key := store.ID()
		r := httptest.NewRequest("GET", "/api/v2/commands/receipt", nil)
		r.Header.Set("Idempotency-Key", key)
		id := commandKey(r)
		check := func(status int, marker string) {
			t.Helper()
			for _, suffix := range []string{"receipt", id} {
				req := httptest.NewRequest("GET", "/api/v2/commands/"+suffix, nil)
				if suffix == "receipt" {
					req.Header.Set("Idempotency-Key", key)
				}
				w := httptest.NewRecorder()
				c.handler.ServeHTTP(w, req)
				if w.Code != status || w.Header().Get("Squeezarr-Receipt") != marker {
					t.Fatalf("%s got status %d and marker %q", suffix, w.Code, w.Header().Get("Squeezarr-Receipt"))
				}
			}
		}
		check(404, "")
		if _, err := db.BeginCommand(t.Context(), id, store.ID()); err != nil {
			t.Fatal(err)
		}
		check(409, "")
		body, err := json.Marshal(outcome)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.FinishCommand(t.Context(), id, store.Receipt{Status: outcome.Status, Body: body}); err != nil {
			t.Fatal(err)
		}
		check(outcome.Status, "settled")
	}
}

func TestRestoredMonitorServesQueriesButDeniesAllCommands(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	db, err := store.Open(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	defaults, _ := json.Marshal(store.Defaults())
	if err := db.Start(ctx, nil, defaults); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	offline := filepath.Join(dir, "snapshot")
	if _, err = store.Backup(ctx, source, offline); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "restored")
	if _, err = store.Restore(ctx, offline, dest); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(ctx, dest)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Start(ctx, nil, defaults); err != nil {
		t.Fatal(err)
	}
	m := scheduler.New(db, nil, nil, "test", "test")
	c := client{t: t, handler: New(ctx, config.Config{Passwordless: true}, m, "dev")}
	if !bytes.Contains(c.call("GET", "system", nil, 200), []byte(`"reviewOnly":true`)) {
		t.Fatal("missing review status")
	}
	c.call("GET", "settings", nil, 200)
	c.call("POST", "profiles/preview", map[string]any{"profile": store.Defaults().Profiles[0]}, 200)
	for _, cmd := range []string{"scans", "files/sample/delete", "results/sample/replace"} {
		c.call("POST", cmd, struct{}{}, 409)
	}
	c.call("PUT", "settings", store.Defaults(), 409, "If-Match", `"1"`)
	c.call("PUT", "processing", map[string]bool{"paused": false}, 409)
}
