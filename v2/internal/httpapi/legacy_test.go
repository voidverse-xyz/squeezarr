package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/scheduler"
	"squeezarr/v2/internal/storage"
	"squeezarr/v2/internal/store"
)

// Some legacy business errors use status 200. Always check both the HTTP
// result and the success flag.
func (c *client) legacy(method, route string, body any, status int, output string, headers ...string) json.RawMessage {
	c.t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		c.t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/api/"+route, bytes.NewReader(encoded))
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	c.handler.ServeHTTP(w, req)
	var out struct {
		Success bool
		Output  string
		Data    json.RawMessage
	}
	success := status < 400 && output != "upgrade_required" && output != "runner_not_found" && output != "file_not_found"
	if json.Unmarshal(w.Body.Bytes(), &out) != nil || w.Code != status || out.Output != output || out.Success != success {
		c.t.Fatalf("%s %s returned status=%d success=%v output=%s", method, route, w.Code, out.Success, out.Output)
	}
	return out.Data
}

func TestLegacySessionIsShared(t *testing.T) {
	password := store.ID()
	c, _ := api(t, password)
	for _, route := range []string{"auth/session", "files", "jobs", "stats", "runners", "settings", "actions/processing"} {
		c.legacy("GET", route, nil, 401, "unauthorized")
	}
	c.legacy("POST", "files/delete", struct{}{}, 401, "unauthorized")
	c.legacy("POST", "auth/login", map[string]string{"password": "wrong"}, 401, "unauthorized")
	data := c.legacy("POST", "auth/login", map[string]string{"password": password}, 200, "authenticated")
	var login session
	if json.Unmarshal(data, &login) != nil || login.Token == "" {
		t.Fatal("missing session")
	}
	c.token = login.Token
	c.call("GET", "settings", nil, 200)
	c.legacy("GET", "auth/session", nil, 200, "authenticated")
	c.legacy("POST", "auth/logout", struct{}{}, 200, "logged_out")
	c.call("GET", "system", nil, 401)
	c.legacy("POST", "auth/logout", struct{}{}, 401, "unauthorized")
}

func TestLegacyCommandsRequireV2Guards(t *testing.T) {
	c, db := api(t, "")
	var mode session
	data := c.legacy("GET", "auth/session", nil, 200, "authenticated")
	if json.Unmarshal(data, &mode) != nil || !mode.Passwordless || mode.Token != "" {
		t.Fatal("passwordless mode")
	}
	c.legacy("GET", "actions/processing", nil, 200, "processing_state")
	settings := c.legacy("GET", "settings", nil, 200, "settings_loaded")
	if !bytes.Contains(settings, []byte(`"readOnly":true`)) || !bytes.Contains(settings, []byte(`"rules":`)) {
		t.Fatal("settings policy omitted")
	}
	c.legacy("PUT", "settings", settings, 200, "upgrade_required", "Idempotency-Key", store.ID(), "If-Match", `"1"`)
	for _, action := range []string{"delete", "output", "replace"} {
		c.legacy("POST", "files/"+action, map[string]string{"fileId": "item", "settingId": "profile"}, 200, "upgrade_required",
			"Idempotency-Key", store.ID(), "If-Match", `"1"`)
	}
	resume := map[string]bool{"paused": false}
	const route = "actions/processing"
	c.legacy("POST", route, resume, 200, "upgrade_required")
	c.legacy("POST", route, resume, 403, "origin_denied", "Origin", "https://other.example", "Idempotency-Key", store.ID())
	c.legacy("POST", route, resume, 415, "json_required", "Content-Type", "text/plain", "Idempotency-Key", store.ID())
	c.legacy("POST", route, map[string]string{"paused": "false"}, 400, "invalid_request", "Idempotency-Key", store.ID())
	if paused, err := db.Paused(t.Context()); !paused || err != nil {
		t.Fatal("invalid request changed pause")
	}
	key := store.ID()
	c.legacy("POST", route, resume, 200, "processing_updated", "Idempotency-Key", key)
	c.legacy("POST", route, map[string]bool{"paused": true}, 200, "processing_updated", "Idempotency-Key", store.ID())
	c.legacy("POST", route, resume, 200, "processing_updated", "Idempotency-Key", key)
	if paused, err := db.Paused(t.Context()); !paused || err != nil {
		t.Fatal("receipt replayed mutation")
	}
	c.legacy("GET", "runners", nil, 200, "runners_loaded")
	c.legacy("POST", "runners/pause", map[string]any{"runnerId": "not-present", "paused": true}, 200, "runner_not_found", "Idempotency-Key", store.ID())
	if _, err := db.RegisterWorker(t.Context(), "local", "fixture", "test"); err != nil {
		t.Fatal(err)
	}
	c.legacy("POST", "runners/pause", map[string]any{"runnerId": "local", "paused": true}, 200, "runner_paused", "Idempotency-Key", store.ID())
}

func TestLegacyPagedReadsAndFileRevision(t *testing.T) {
	c, db := api(t, "")
	ctx := t.Context()
	check, err := db.BeginCheck(ctx, "lab")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishCheck(ctx, check, 1000, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	c.legacy("POST", "actions/scan", struct{}{}, 200, "upgrade_required")
	c.legacy("POST", "actions/scan", struct{}{}, 200, "scan_enqueued", "Idempotency-Key", store.ID())
	scan, err := db.Claim(ctx, store.Scan, "local")
	if err != nil || scan == nil {
		t.Fatal("missing scan", err)
	}
	if err := db.Observe(ctx, *scan, []storage.Observation{{Path: "a.mkv", Identity: "one", Bytes: 7}, {Path: "b.mkv", Identity: "two", Bytes: 8}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteScan(ctx, *scan); err != nil {
		t.Fatal(err)
	}
	var file store.CompatFile
	for _, page := range []string{"1", "2"} {
		data := c.legacy("GET", "files?status=queued&limit=1&page="+page, nil, 200, "files_listed")
		var catalog store.CompatCatalog
		if json.Unmarshal(data, &catalog) != nil || catalog.Total != 2 || len(catalog.Items) != 1 || catalog.Stats["queued"] != 2 {
			t.Fatal("missing page or counts")
		}
		next := catalog.Items[0]
		if file.ID == next.ID || filepath.Dir(next.Path) != "/data" || next.Revision < 1 {
			t.Fatal("page or path mapping")
		}
		file = next
	}
	jobs := c.legacy("GET", "jobs?limit=1", nil, 200, "jobs_listed")
	if !bytes.Contains(jobs, []byte(`"type":"PROBE_FILE"`)) || !bytes.Contains(jobs, []byte(`"total":1`)) {
		t.Fatal("queue ordering")
	}
	stats := c.legacy("GET", "stats", nil, 200, "stats_loaded")
	if !bytes.Contains(stats, []byte(`"currentLibrarySize":15`)) {
		t.Fatal("incorrect current bytes")
	}
	for _, path := range []string{"files?status=bad", "files?page=0", "jobs?limit=201", "jobs?limit=2&limit=3", "stats?unused=true"} {
		c.legacy("GET", path, nil, 400, "invalid_request")
	}
	c.legacy("GET", "files?page=100000", nil, 200, "upgrade_required")
	body := map[string]string{"fileId": file.ID}
	for _, action := range []string{"stop", "requeue"} {
		c.legacy("POST", "files/"+action, body, 200, "upgrade_required", "Idempotency-Key", store.ID())
	}
	expected := strconv.Quote(strconv.FormatInt(file.Revision, 10))
	c.legacy("POST", "files/stop", body, 200, "file_stopped", "Idempotency-Key", store.ID(), "If-Match", expected)
	c.legacy("POST", "files/stop", body, 409, "status_conflict", "Idempotency-Key", store.ID(), "If-Match", expected)
}

func TestLegacyCannotChangeReviewCatalog(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	db, err := store.Open(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "backup")
	restored := filepath.Join(t.TempDir(), "restored")
	if _, err := store.Backup(ctx, source, backup); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Restore(ctx, backup, restored); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(ctx, restored)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	monitor := scheduler.New(db, nil, nil, "test", "dev")
	c := client{t: t, handler: New(ctx, config.Config{Passwordless: true}, monitor, "dev")}
	c.legacy("POST", "actions/processing", map[string]bool{"paused": false}, 409, "review_only", "Idempotency-Key", store.ID())
	c.legacy("POST", "files/delete", struct{}{}, 409, "review_only")
}
