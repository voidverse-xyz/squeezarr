package httpapi

import (
	"errors"
	"net/http"
	"path"

	"squeezarr/v2/internal/store"
)

// Legacy aliases share sessions, origin checks, command admission and
// receipts with v2. The health alias is registered by New.
func (s *server) mountLegacy(mux *http.ServeMux) {
	read := func(pattern string, h endpoint) { mux.HandleFunc(pattern, s.handle(h, true, false)) }
	mux.HandleFunc("POST /api/auth/login", s.handle(func(r *http.Request) response {
		out := s.auth.login(r)
		if out.Status == 401 {
			out.Output = "unauthorized"
		}
		return out
	}, false, false))
	mux.HandleFunc("GET /api/auth/session", s.handle(func(r *http.Request) response {
		session := s.auth.current(r)
		if !session.Authenticated {
			return failureResponse(401, "unauthorized")
		}
		return ok("authenticated", session)
	}, false, false))
	read("POST /api/auth/logout", func(r *http.Request) response {
		if decode(r, &struct{}{}) != nil {
			return badRequest()
		}
		return s.auth.logout(r)
	})
	read("GET /api/files", s.legacyFiles)
	read("GET /api/jobs", s.legacyJobs)
	read("GET /api/runners", s.legacyWorkers)
	read("GET /api/stats", s.legacyStats)
	read("GET /api/settings", s.legacySettings)
	read("GET /api/actions/processing", func(r *http.Request) response {
		out := s.processing(r)
		if out.Success {
			out.Output = "processing_state"
		}
		return out
	})

	// Never synthesize a command key or infer a revision from the latest
	// row. Unadapted clients receive a v1 business error, with no receipt.
	reject := s.handle(func(*http.Request) response {
		if s.monitor.DB.ReviewOnly() {
			return failureResponse(409, "review_only")
		}
		return upgradeRequired()
	}, true, false)
	for _, pattern := range []string{"PUT /api/settings", "POST /api/files/delete", "POST /api/files/replace", "POST /api/files/output"} {
		mux.HandleFunc(pattern, reject)
	}
	command := func(pattern string, h endpoint, versioned bool) {
		run := s.handle(func(r *http.Request) response {
			if r.URL.RawQuery != "" {
				return badRequest()
			}
			return h(r)
		}, true, true)
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if len(r.Header.Values("Idempotency-Key")) == 0 || versioned && len(r.Header.Values("If-Match")) == 0 {
				reject(w, r)
				return
			}
			run(w, r)
		})
	}
	command("POST /api/actions/processing", s.setProcessing, false)
	command("POST /api/actions/scan", s.legacyScan, false)
	command("POST /api/runners/pause", s.legacyWorkerPause, false)
	command("POST /api/files/stop", s.legacyFileAction, true)
	command("POST /api/files/requeue", s.legacyFileAction, true)
}

func upgradeRequired() response {
	return response{Status: 200, Output: "upgrade_required", Data: map[string]string{"api": "/api/v2"}}
}

func (s *server) legacySettings(r *http.Request) response {
	v, err := s.monitor.DB.Settings(r.Context())
	if err != nil {
		return result("", nil, err)
	}
	paused, err := s.monitor.DB.Paused(r.Context())
	return result("settings_loaded", struct {
		store.Settings
		ID       string `json:"settingsId"`
		Paused   bool   `json:"processingPaused"`
		ReadOnly bool   `json:"readOnly"`
	}{v, "main", paused, true}, err)
}

func (s *server) legacyScan(r *http.Request) response {
	if decode(r, &struct{}{}) != nil {
		return badRequest()
	}
	ids, err := s.monitor.RequestScans(r.Context())
	if err != nil {
		return result("", nil, err)
	}
	data := map[string]any{"jobIds": ids}
	if len(ids) == 1 {
		data["jobId"] = ids[0]
	}
	return ok("scan_enqueued", data)
}

func (s *server) legacyWorkerPause(r *http.Request) response {
	var input struct {
		ID     string `json:"runnerId"`
		Paused *bool  `json:"paused"`
	}
	if decode(r, &input) != nil || input.ID == "" || input.Paused == nil {
		return badRequest()
	}
	for _, worker := range s.monitor.Workers() {
		if worker.ID != input.ID {
			continue
		}
		err := s.monitor.PauseWorker(r.Context(), worker.ID, *input.Paused)
		code := "runner_resumed"
		if *input.Paused {
			code = "runner_paused"
		}
		return result(code, nil, err)
	}
	return failureResponse(200, "runner_not_found")
}

func (s *server) legacyFileAction(r *http.Request) response {
	var input struct {
		ID string `json:"fileId"`
	}
	expected, err := revision(r)
	if err != nil || expected < 1 || len(r.Header.Values("If-Match")) != 1 || decode(r, &input) != nil || input.ID == "" {
		return badRequest()
	}
	action := path.Base(r.URL.Path)
	err = s.monitor.FileAction(r.Context(), input.ID, expected, action)
	if errors.Is(err, store.ErrMissing) {
		return failureResponse(200, "file_not_found")
	}
	code := "file_stopped"
	if action == "requeue" {
		code = "file_requeued"
	}
	return result(code, nil, err)
}
