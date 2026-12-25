package httpapi

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strconv"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/scheduler"
	"squeezarr/v2/internal/store"
)

func (s *server) health(r *http.Request) response {
	if err := s.monitor.DB.Ping(r.Context()); err != nil {
		return failureResponse(503, "not_ready")
	}
	return ok("ready", nil)
}
func (s *server) receiptByKey(r *http.Request) response {
	id := commandKey(r)
	if id == "" {
		return failureResponse(400, "invalid_idempotency_key")
	}
	return s.lookupReceipt(r, id)
}

func (s *server) receipt(r *http.Request) response {
	id := r.PathValue("id")
	if raw, err := hex.DecodeString(id); err != nil || len(raw) != 32 {
		return badRequest()
	}
	return s.lookupReceipt(r, id)
}

func (s *server) lookupReceipt(r *http.Request, id string) response {
	receipt, err := s.monitor.DB.Receipt(r.Context(), id)
	if errors.Is(err, store.ErrPending) {
		return failureResponse(409, "command_pending")
	}
	if err != nil {
		return result("", nil, err)
	}
	// Keep large numbers and the original payload exactly as encoded.
	var saved struct {
		Success bool            `json:"success"`
		Output  string          `json:"output"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(receipt.Body, &saved); err != nil {
		return result("", nil, err)
	}
	return response{Status: receipt.Status, Success: saved.Success, Output: saved.Output, Data: saved.Data, settled: true}
}

func (s *server) deletion(r *http.Request) response {
	var input struct {
		ResultID *string `json:"resultId"`
	}
	expected, err := revision(r)
	if err != nil || expected < 1 || decode(r, &input) != nil || input.ResultID == nil {
		return badRequest()
	}
	scope, err := s.monitor.Deletion(r.Context(), r.PathValue("id"), *input.ResultID, expected)
	return result("deletion_preview", scope, err)
}

func (s *server) delete(r *http.Request) response {
	var input struct {
		ResultID     *string `json:"resultId"`
		Confirmation string  `json:"confirmation"`
	}
	expected, err := revision(r)
	if err != nil || expected < 1 || decode(r, &input) != nil || input.ResultID == nil || input.Confirmation == "" {
		return badRequest()
	}
	err = s.monitor.Delete(r.Context(), r.PathValue("id"), *input.ResultID, expected, input.Confirmation)
	return result("removed", nil, err)
}

func (s *server) system(r *http.Request) response {
	ctx := r.Context()
	db := s.monitor.DB
	paused, err := db.Paused(ctx)
	if err != nil {
		return result("", nil, err)
	}
	roots, err := db.Roots(ctx, s.monitor.Roots)
	if err != nil {
		return result("", nil, err)
	}
	totals, err := db.Totals(ctx)
	return result("system", struct {
		Version       string             `json:"version"`
		ReviewOnly    bool               `json:"reviewOnly"`
		Publication   string             `json:"publication"`
		RetentionDays int                `json:"retentionDays"`
		Paused        bool               `json:"paused"`
		Roots         []store.Root       `json:"roots"`
		Workers       []scheduler.Worker `json:"workers"`
		store.Totals
	}{s.version, db.ReviewOnly(), s.publication, s.retentionDays, paused, roots, s.monitor.Workers(), totals}, err)
}

func (s *server) settings(r *http.Request) response {
	v, err := s.monitor.DB.Settings(r.Context())
	return result("settings", settingsResponse(v), err)
}
func settingsResponse(v store.Settings) any {
	return struct {
		store.Settings
		Templates []media.Profile `json:"templates"`
	}{v, media.ProductionProfiles()}
}
func (s *server) saveSettings(r *http.Request) response {
	var input store.Settings
	expected, err := revision(r)
	if err != nil || decode(r, &input) != nil || expected != input.Revision || input.Revision < 1 {
		return badRequest()
	}
	v, err := s.monitor.DB.SaveSettings(r.Context(), input)
	if errors.Is(err, store.ErrConflict) {
		return failureResponse(409, "settings_conflict")
	}
	if err == nil {
		s.monitor.SettingsChanged()
	}
	return result("settings_saved", settingsResponse(v), err)
}

type pauseInput struct {
	Paused *bool `json:"paused"`
}

func (s *server) processing(r *http.Request) response {
	paused, err := s.monitor.DB.Paused(r.Context())
	return result("processing", pauseInput{&paused}, err)
}
func (s *server) setProcessing(r *http.Request) response {
	var input pauseInput
	if decode(r, &input) != nil || input.Paused == nil {
		return badRequest()
	}
	err := s.monitor.DB.SetPaused(r.Context(), *input.Paused)
	if err == nil {
		s.monitor.Wake()
	}
	return result("processing_updated", input, err)
}
func (s *server) workerPause(r *http.Request) response {
	var input pauseInput
	if decode(r, &input) != nil || input.Paused == nil {
		return badRequest()
	}
	err := s.monitor.PauseWorker(r.Context(), r.PathValue("id"), *input.Paused)
	return result("worker_updated", input, err)
}
func (s *server) scan(r *http.Request) response {
	if decode(r, &struct{}{}) != nil {
		return badRequest()
	}
	ids, err := s.monitor.RequestScans(r.Context())
	if err != nil {
		return result("", nil, err)
	}
	return accepted("scan_requested", map[string][]string{"jobIds": ids})
}
func (s *server) rootScan(r *http.Request) response {
	if decode(r, &struct{}{}) != nil {
		return badRequest()
	}
	id, err := s.monitor.DB.RequestScan(r.Context(), r.PathValue("id"))
	if err != nil {
		return result("", nil, err)
	}
	s.monitor.Wake()
	return accepted("scan_requested", map[string][]string{"jobIds": {id}})
}

func (s *server) check(r *http.Request) response {
	if decode(r, &struct{}{}) != nil {
		return badRequest()
	}
	id := r.PathValue("id")
	if err := s.monitor.Check(r.Context(), id); err != nil {
		return result("", nil, err)
	}
	roots, err := s.monitor.DB.Roots(r.Context(), s.monitor.Roots)
	if err != nil {
		return result("", nil, err)
	}
	for _, root := range roots {
		if root.ID == id {
			return ok("root_checked", root)
		}
	}
	return failureResponse(404, "not_found")
}
func (s *server) fileAction(r *http.Request) response {
	expected, err := revision(r)
	if err != nil || expected < 1 || decode(r, &struct{}{}) != nil {
		return badRequest()
	}
	err = s.monitor.FileAction(r.Context(), r.PathValue("id"), expected, path.Base(r.URL.Path))
	return result("file_updated", nil, err)
}

func (s *server) batch(r *http.Request) response {
	var input struct {
		Action string            `json:"action"`
		Items  []store.Selection `json:"items"`
	}
	if decode(r, &input) != nil {
		return badRequest()
	}
	outcomes, err := s.monitor.Batch(r.Context(), input.Items, input.Action)
	if err != nil {
		return result("", nil, err)
	}
	type item struct {
		ID      string `json:"id"`
		Success bool   `json:"success"`
		Output  string `json:"output"`
	}
	items := make([]item, len(outcomes))
	for i, e := range outcomes {
		response := result("file_updated", nil, e)
		items[i] = item{input.Items[i].ID, response.Success, response.Output}
	}
	return ok("batch_updated", map[string][]item{"items": items})
}
func (s *server) preview(r *http.Request) response {
	var input struct {
		Profile media.Profile `json:"profile"`
		Limit   int           `json:"limit"`
		Cursor  string        `json:"cursor"`
	}
	if decode(r, &input) != nil {
		return badRequest()
	}
	page, err := s.monitor.DB.Preview(r.Context(), s.monitor.Roots, input.Profile, store.Filter{Limit: input.Limit, Cursor: input.Cursor})
	return result("preview", page, err)
}
func query(r *http.Request) store.Filter {
	q := r.URL.Query()
	f := store.Filter{Search: q.Get("q"), Status: q.Get("status"), Cursor: q.Get("cursor"), Sort: q.Get("sort"),
		WorkerID: q.Get("workerId"), RootID: q.Get("rootId"), Codec: q.Get("codec"), ProfileID: q.Get("profileId")}
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n <= 0 {
			n = -1
		}
		f.Limit = n
	}
	return f
}
func (s *server) files(r *http.Request) response {
	page, err := s.monitor.DB.Files(r.Context(), query(r))
	return result("files", page, err)
}
func (s *server) details(r *http.Request) response {
	details, err := s.monitor.DB.DetailsPage(r.Context(), r.PathValue("id"), r.URL.Query().Get("cursor"), s.monitor.Roots...)
	return result("file", details, err)
}
func (s *server) rollback(r *http.Request) response {
	var input struct {
		FileID string `json:"fileId"`
	}
	expected, err := revision(r)
	if err != nil || expected < 1 || decode(r, &input) != nil || input.FileID == "" {
		return badRequest()
	}
	err = s.monitor.Rollback(r.Context(), r.PathValue("id"), input.FileID, expected)
	return result("rollback_complete", nil, err)
}
func (s *server) jobs(r *http.Request) response {
	page, err := s.monitor.DB.Jobs(r.Context(), query(r))
	return result("jobs", page, err)
}

func (s *server) job(r *http.Request) response {
	job, err := s.monitor.DB.Job(r.Context(), r.PathValue("id"))
	return result("job", job, err)
}

func (s *server) attempts(r *http.Request) response {
	page, err := s.monitor.DB.JobAttempts(r.Context(), r.PathValue("id"), query(r))
	return result("attempts", page, err)
}

func (s *server) priority(r *http.Request) response {
	var input struct {
		Priority *int `json:"priority"`
	}
	expected, err := revision(r)
	if err != nil || expected < 1 || decode(r, &input) != nil || input.Priority == nil {
		return badRequest()
	}
	job, err := s.monitor.DB.Prioritize(r.Context(), r.PathValue("id"), expected, *input.Priority)
	if err == nil {
		s.monitor.Wake()
	}
	return result("priority_updated", job, err)
}

func (s *server) results(r *http.Request) response {
	page, err := s.monitor.DB.Results(r.Context(), query(r))
	return result("results", page, err)
}
func (s *server) replace(r *http.Request) response {
	var input struct {
		FileID string `json:"fileId"`
	}
	expected, err := revision(r)
	if err != nil || expected < 1 || decode(r, &input) != nil || input.FileID == "" {
		return badRequest()
	}
	job, err := s.monitor.Replace(r.Context(), r.PathValue("id"), input.FileID, expected)
	if err != nil {
		return result("", nil, err)
	}
	return accepted("replacement_requested", map[string]string{"jobId": job})
}
func (s *server) logs(r *http.Request) response {
	page, err := s.monitor.DB.Events(r.Context(), query(r))
	return result("logs", page, err)
}
