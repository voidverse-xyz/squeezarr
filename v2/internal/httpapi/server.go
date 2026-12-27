// Package httpapi exposes a same-origin JSON API and the prebuilt static UI.
package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/scheduler"
	"squeezarr/v2/internal/store"
)

type server struct {
	service       context.Context
	monitor       *scheduler.Monitor
	auth          *auth
	version       string
	publication   string
	retentionDays int
	mediaRequests chan struct{}
	previews      chan struct{}
	streams       chan struct{}
}

type response struct {
	Status  int    `json:"-"`
	Success bool   `json:"success"`
	Output  string `json:"output"`
	Data    any    `json:"data"`
	settled bool
}

func ok(code string, value any) response {
	return response{Status: 200, Success: true, Output: code, Data: value}
}
func accepted(code string, value any) response {
	return response{Status: 202, Success: true, Output: code, Data: value}
}
func failureResponse(status int, code string) response {
	return response{Status: status, Output: code}
}
func badRequest() response { return failureResponse(400, "invalid_request") }
func result(code string, data any, err error) response {
	switch {
	case err == nil:
		return ok(code, data)
	case errors.Is(err, store.ErrMissing):
		return failureResponse(404, "not_found")
	case errors.Is(err, store.ErrInvalidSettings), errors.Is(err, store.ErrInvalidProfile):
		return failureResponse(422, err.Error())
	case errors.Is(err, store.ErrFilter):
		return badRequest()
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrStale):
		return failureResponse(409, "status_conflict")
	case errors.Is(err, store.ErrPending):
		return failureResponse(409, "operation_unsettled")
	case errors.Is(err, store.ErrHeld):
		return failureResponse(409, "storage_held")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return failureResponse(503, "request_timeout")
	default:
		return failureResponse(500, "internal_error")
	}
}

type endpoint func(*http.Request) response

func New(service context.Context, c config.Config, m *scheduler.Monitor, version string) http.Handler {
	if c.Publication == "" {
		c.Publication = config.Disabled
	}
	s := &server{monitor: m, auth: newAuth(c.Password, c.Passwordless), version: version, publication: c.Publication, retentionDays: c.RetentionDays}
	s.mediaRequests = make(chan struct{}, 2)
	s.service = service
	s.previews = make(chan struct{}, 2)
	s.streams = make(chan struct{}, 32)
	mux := http.NewServeMux()
	public := func(pattern string, h endpoint) { mux.HandleFunc(pattern, s.handle(h, false, false)) }
	read := func(pattern string, h endpoint) { mux.HandleFunc(pattern, s.handle(h, true, false)) }
	command := func(pattern string, h endpoint) { mux.HandleFunc(pattern, s.handle(h, true, true)) }
	stream := func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, h) }
	public("GET /api/v2/live", func(*http.Request) response { return ok("live", nil) })
	public("GET /api/v2/health", s.health)
	public("GET /api/health", s.health)
	public("GET /api/v2/auth/session", func(r *http.Request) response { return ok("session", s.auth.current(r)) })
	public("POST /api/v2/auth/login", s.auth.login)
	public("POST /api/v2/auth/logout", s.auth.logout)
	read("GET /api/v2/system", s.system)
	read("GET /api/v2/settings", s.settings)
	command("PUT /api/v2/settings", s.saveSettings)
	read("GET /api/v2/processing", s.processing)
	command("PUT /api/v2/processing", s.setProcessing)
	command("POST /api/v2/scans", s.scan)
	command("POST /api/v2/roots/{id}/check", s.check)
	command("POST /api/v2/roots/{id}/scan", s.rootScan)
	read("GET /api/v2/workers", func(*http.Request) response { return ok("workers", m.Workers()) })
	command("PUT /api/v2/workers/{id}/pause", s.workerPause)
	read("GET /api/v2/files", s.files)
	read("GET /api/v2/files/{id}", s.details)
	read("GET /api/v2/commands/{id}", s.receipt)
	read("GET /api/v2/commands/receipt", s.receiptByKey)
	command("POST /api/v2/files/{id}/test", s.testEncode)
	command("POST /api/v2/files/{id}/deletion", s.deletion)
	command("POST /api/v2/files/{id}/delete", s.delete)
	command("POST /api/v2/publications/{id}/rollback", s.rollback)
	command("POST /api/v2/files/batch", s.batch)
	command("POST /api/v2/files/{id}/stop", s.fileAction)
	command("POST /api/v2/files/{id}/requeue", s.fileAction)
	read("POST /api/v2/profiles/preview", s.preview)
	read("GET /api/v2/jobs", s.jobs)
	read("GET /api/v2/jobs/{id}", s.job)
	read("GET /api/v2/jobs/{id}/attempts", s.attempts)
	command("PUT /api/v2/jobs/{id}/priority", s.priority)
	read("GET /api/v2/results", s.results)
	command("POST /api/v2/results/{id}/replace", s.replace)
	read("GET /api/v2/logs", s.logs)
	stream("GET /api/v2/events", s.events)
	s.mountLegacy(mux)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { send(w, failureResponse(404, "not_found")) })
	mux.Handle("/", static(c.Frontend))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; object-src 'none'; form-action 'self'")
		mux.ServeHTTP(w, r)
	})
}

// Only the named SPA routes use the HTML fallback. Unknown API or asset paths
// stay errors and cannot return the app shell with a misleading success status.
func static(dir string) http.Handler {
	filesystem := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" && r.Method != "HEAD" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch path.Clean(r.URL.Path) {
		case "/", "/settings", "/dashboard", "/dashbaord":
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeFile(w, r, dir+"/index.html")
		default:
			if !strings.HasPrefix(r.URL.Path, "/assets/") && r.URL.Path != "/squeezarr.svg" && r.URL.Path != "/licenses.txt" {
				http.NotFound(w, r)
				return
			}
			if info, err := os.Stat(dir + r.URL.Path); err != nil || info.IsDir() {
				http.NotFound(w, r)
				return
			}
			filesystem.ServeHTTP(w, r)
		}
	})
}

func send(w http.ResponseWriter, out response) {
	// Even error statuses can be the original command's recorded outcome.
	// A failed lookup itself never carries this marker.
	if out.settled {
		w.Header().Set("Squeezarr-Receipt", "settled")
	}
	w.WriteHeader(out.Status)
	_ = json.NewEncoder(w).Encode(out)
}
func decode(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing value")
	}
	return nil
}

func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && strings.EqualFold(u.Host, r.Host)
}

func commandKey(r *http.Request) string {
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 || len(keys[0]) < 8 || len(keys[0]) > 128 {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(keys[0])))
}

func (s *server) handle(h endpoint, protected, command bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if protected && !s.auth.current(r).Authenticated {
			send(w, failureResponse(401, "unauthorized"))
			return
		}
		if command && s.monitor.DB.ReviewOnly() {
			send(w, failureResponse(409, "review_only"))
			return
		}
		if r.Method == "GET" || r.Method == "HEAD" {
			send(w, h(r))
			return
		}
		if !sameOrigin(r) {
			send(w, failureResponse(403, "origin_denied"))
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			send(w, failureResponse(415, "json_required"))
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			send(w, failureResponse(413, "body_too_large"))
			return
		}
		raw = bytes.TrimSpace(raw)
		if !validObject(raw) {
			send(w, badRequest())
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if !command {
			if r.Pattern == "POST /api/v2/profiles/preview" {
				select {
				case s.previews <- struct{}{}:
					defer func() { <-s.previews }()
				default:
					send(w, failureResponse(429, "too_many_attempts"))
					return
				}
			}
			out := h(r)
			if out.Status == 429 {
				w.Header().Set("Retry-After", "900")
			}
			send(w, out)
			return
		}
		key := commandKey(r)
		if key == "" {
			send(w, failureResponse(400, "invalid_idempotency_key"))
			return
		}
		timeout := 30 * time.Second
		switch r.Pattern {
		case "POST /api/v2/files/{id}/deletion", "POST /api/v2/files/{id}/delete", "POST /api/v2/publications/{id}/rollback":
			// Hashing a full movie may take many minutes. Only authenticated
			// requests for these specific operations get a longer write window.
			select {
			case s.mediaRequests <- struct{}{}:
				defer func() { <-s.mediaRequests }()
			default:
				send(w, failureResponse(429, "too_many_attempts"))
				return
			}
			timeout = 6 * time.Hour
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + time.Minute))
		}
		if r.Pattern == "POST /api/v2/files/{id}/deletion" {
			// A preview returns a short-lived, single-use confirmation. Its
			// plaintext must not be recorded with ordinary command responses.
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			send(w, h(r.WithContext(ctx)))
			return
		}
		// This is a single-admin system. The request digest binds the operation,
		// URL and expected revision without storing bearer tokens or input bodies.
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{r.Method, r.URL.RequestURI(), r.Header.Get("If-Match"), string(raw)}, "\x00"))))
		receipt, err := s.monitor.DB.BeginCommand(r.Context(), key, digest)
		if err != nil {
			send(w, result("", nil, err))
			return
		}
		if receipt != nil {
			w.WriteHeader(receipt.Status)
			_, _ = w.Write(receipt.Body)
			return
		}
		// Once claimed, finish recording the result even when the client
		// disconnects. Server shutdown still cancels long-running media work.
		ctx, cancel := context.WithTimeout(s.service, timeout)
		defer cancel()
		out := h(r.WithContext(ctx))
		data, err := json.Marshal(out)
		settle, finish := context.WithTimeout(context.Background(), 5*time.Second)
		defer finish()
		if err != nil || s.monitor.DB.FinishCommand(settle, key, store.Receipt{Status: out.Status, Body: data}) != nil {
			send(w, failureResponse(503, "operation_unsettled"))
			return
		}
		w.WriteHeader(out.Status)
		_, _ = w.Write(data)
	}
}

func revision(r *http.Request) (int64, error) {
	v, err := strconv.Unquote(r.Header.Get("If-Match"))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}
