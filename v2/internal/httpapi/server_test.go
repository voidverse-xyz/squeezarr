package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/scheduler"
	"squeezarr/v2/internal/store"
)

type client struct {
	t       *testing.T
	handler http.Handler
	token   string
}

func api(t *testing.T, password string) (*client, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("test shell"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	roots := []config.Root{{ID: "lab", Path: t.TempDir(), Name: "Lab", Marker: "lab", VirtualPath: "/data", Group: "lab"}}
	defaults, err := json.Marshal(store.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Start(t.Context(), roots, defaults); err != nil {
		t.Fatal(err)
	}
	monitor := scheduler.New(db, roots, nil, "test", "dev")
	c := config.Config{Password: password, Passwordless: password == "", Frontend: dir}
	return &client{t: t, handler: New(t.Context(), c, monitor, "dev")}, db
}

func (c *client) call(method, url string, body any, code int, headers ...string) json.RawMessage {
	c.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		c.t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/api/v2/"+url, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", store.ID())
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	c.handler.ServeHTTP(w, req)
	if w.Code != code {
		c.t.Fatalf("%s %s got %d want %d: %s", method, url, w.Code, code, w.Body)
	}
	var out struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || (code < 400) != out.Success {
		c.t.Fatalf("invalid envelope %v", err)
	}
	return out.Data
}

func TestPasswordAndRevocation(t *testing.T) {
	password := store.ID()
	c, _ := api(t, password)
	c.call("GET", "health", nil, 200)
	c.call("GET", "system", nil, 401)
	c.call("POST", "auth/login", map[string]string{"password": "wrong"}, 401)
	payload := c.call("POST", "auth/login", map[string]string{"password": password}, 200)
	var s session
	if err := json.Unmarshal(payload, &s); err != nil || s.Token == "" || !s.Authenticated {
		t.Fatal("missing session")
	}
	c.token = s.Token
	c.call("GET", "system", nil, 200)
	c.call("POST", "auth/logout", struct{}{}, 200)
	c.call("GET", "system", nil, 401)
	for range 5 {
		c.call("POST", "auth/login", map[string]string{"password": "wrong"}, 401)
	}
	c.call("POST", "auth/login", map[string]string{"password": password}, 429)
}

func TestPasswordlessMutationsAndReceipts(t *testing.T) {
	c, db := api(t, "")
	ctx := context.Background()
	for _, url := range []string{"auth/session", "files", "jobs", "logs", "settings", "system", "processing", "workers"} {
		c.call("GET", url, nil, 200)
	}
	for _, value := range []any{nil, 0, "false", []int{}} {
		c.call("PUT", "processing", map[string]any{"paused": value}, 400)
	}
	c.call("PUT", "processing", map[string]bool{"paused": false}, 403, "Origin", "https://unrelated.example")
	if paused, _ := db.Paused(ctx); !paused {
		t.Fatal("invalid pause mutation")
	}
	key := store.ID()
	request := map[string]bool{"paused": false}
	first := c.call("PUT", "processing", request, 200, "Idempotency-Key", key)
	c.call("PUT", "processing", map[string]bool{"paused": true}, 200)
	second := c.call("PUT", "processing", request, 200, "Idempotency-Key", key)
	if !bytes.Equal(first, second) {
		t.Fatal("receipt changed")
	}
	if paused, _ := db.Paused(ctx); !paused {
		t.Fatal("duplicate replay changed settings")
	}
	c.call("PUT", "processing", map[string]bool{"paused": true}, 409, "Idempotency-Key", key)
	c.call("POST", "scans", struct{}{}, 202)
	c.call("POST", "roots/lab/check", struct{}{}, 200)
	c.call("POST", "roots/unknown/check", struct{}{}, 404)
	c.call("GET", "files?limit=201", nil, 400)
	c.call("GET", "logs?cursor=invalid", nil, 400)
	c.call("GET", "jobs?sort=unknown", nil, 400)
}

func TestSettingsRequireMatchingRevision(t *testing.T) {
	c, db := api(t, "")
	settings := store.Defaults()
	settings.Interval = 0
	c.call("PUT", "settings", settings, 400)
	c.call("PUT", "settings", settings, 200, "If-Match", strconv.Quote("1"))
	c.call("PUT", "settings", settings, 409, "If-Match", strconv.Quote("1"))
	settings.Revision = 2
	settings.Profiles[0].Flags = "-i another"
	c.call("PUT", "settings", settings, 422, "If-Match", strconv.Quote("2"))
	actual, err := db.Settings(t.Context())
	if err != nil || actual.Interval != 0 || actual.Revision != 2 {
		t.Fatal(actual, err)
	}
	c.call("POST", "profiles/preview", map[string]any{"profile": actual.Profiles[0]}, 200)
}
func TestSPARoutes(t *testing.T) {
	c, _ := api(t, "")
	for _, p := range []string{"/", "/dashboard", "/settings", "/dashbaord", "/assets/unknown.js", "/api/unknown"} {
		w := httptest.NewRecorder()
		c.handler.ServeHTTP(w, httptest.NewRequest("GET", p, nil))
		want := !strings.HasPrefix(p, "/api/") && !strings.HasPrefix(p, "/assets/")
		if (w.Body.String() == "test shell") != want {
			t.Errorf("route %s: %d", p, w.Code)
		}
	}
}
