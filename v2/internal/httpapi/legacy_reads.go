package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"

	"squeezarr/v2/internal/store"
)

func legacyWindow(r *http.Request, files bool) (store.CompatWindow, string, error) {
	w := store.CompatWindow{Page: 1, Limit: 50}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return w, "", store.ErrFilter
	}
	for key, items := range values {
		if len(items) != 1 || items[0] == "" {
			return w, "", store.ErrFilter
		}
		if files && key == "status" {
			continue
		}
		n, err := strconv.Atoi(items[0])
		if err != nil || n < 1 {
			return w, "", store.ErrFilter
		}
		switch key {
		case "page":
			w.Page = n
		case "limit":
			w.Limit = n
		default:
			return w, "", store.ErrFilter
		}
	}
	return w, values.Get("status"), nil
}

func legacyReadError(err error) response {
	if errors.Is(err, store.ErrCompatLimit) {
		return upgradeRequired()
	}
	return result("", nil, err)
}

// Only virtual names appear on this wire. A decommissioned root can still
// have history. Keep its root ID and relative name when no mapping exists.
func (s *server) legacyPath(rootID, name string) string {
	if name != "" {
		for _, root := range s.monitor.Roots {
			if root.ID == rootID {
				return path.Join(root.VirtualPath, name)
			}
		}
	}
	return name
}

func (s *server) legacyFiles(r *http.Request) response {
	w, status, err := legacyWindow(r, true)
	if err != nil {
		return badRequest()
	}
	page, err := s.monitor.DB.CompatFiles(r.Context(), w, status)
	if err != nil {
		return legacyReadError(err)
	}
	for i := range page.Items {
		f := &page.Items[i]
		f.Path = s.legacyPath(f.RootID, f.Path)
		for j := range f.Results {
			h := &f.Results[j]
			h.Path = s.legacyPath(f.RootID, h.Path)
		}
	}
	return ok("files_listed", page)
}

func (s *server) legacyStats(r *http.Request) response {
	w, _, err := legacyWindow(r, false)
	if err != nil {
		return badRequest()
	}
	stats, err := s.monitor.DB.CompatStats(r.Context(), w)
	if err != nil {
		return legacyReadError(err)
	}
	for i := range stats.Converted {
		c := &stats.Converted[i]
		c.Path = s.legacyPath(c.RootID, c.Path)
		c.FileName = path.Base(c.Path)
	}
	return ok("stats_loaded", stats)
}

func (s *server) legacyJobs(r *http.Request) response {
	w, _, err := legacyWindow(r, false)
	if err != nil {
		return badRequest()
	}
	jobs, err := s.monitor.DB.CompatJobs(r.Context(), w)
	if err != nil {
		return legacyReadError(err)
	}
	kinds := map[store.Kind]string{store.Scan: "SCAN_DIRECTORY", store.Probe: "PROBE_FILE", store.Transcode: "TRANSCODE_FILE"}
	items := make([]map[string]any, 0, len(jobs.Items))
	for _, j := range jobs.Items {
		status := j.Status
		switch status {
		case "waiting", "held":
			status = "pending"
		case "succeeded":
			status = "done"
		case "rejected", "superseded", "cancelled":
			status = "failed"
		}
		payload := map[string]string{}
		if j.FileID != "" {
			payload["fileId"] = j.FileID
		}
		if j.ProfileID != "" {
			payload["settingId"] = j.ProfileID
		}
		item := map[string]any{"jobId": j.ID, "type": kinds[j.Kind], "payload": payload, "status": status, "v2Status": j.Status,
			"createdAt": j.CreatedAt, "startedAt": j.StartedAt, "finishedAt": j.FinishedAt, "error": j.Reason}
		if j.Progress != nil {
			item["progress"] = fmt.Sprintf("%.1f%%", *j.Progress)
		}
		items = append(items, item)
	}
	// v1's total counts the returned items, even with a limit.
	return ok("jobs_listed", map[string]any{"items": items, "total": len(items), "available": jobs.Total, "limit": w.Limit, "page": w.Page})
}

func (s *server) legacyWorkers(r *http.Request) response {
	workers := s.monitor.Workers()
	if len(workers) > 200 {
		return upgradeRequired()
	}
	sort.Slice(workers, func(i, j int) bool { return workers[i].LastSeen > workers[j].LastSeen })
	list := make([]map[string]any, 0, len(workers))
	for _, w := range workers {
		info := map[string]any{"hostname": w.Name, "cores": w.Cores, "platform": w.Platform, "arch": w.Architecture, "version": w.Version}
		metrics := map[string]any{"memTotal": w.MemoryLimitBytes, "memUsed": w.MemoryBytes,
			"cpuPercent": w.CPUPercent, "uptime": w.UptimeSeconds, "loadAvg1": w.Load}
		if w.GPUAvailable && w.GPUPercent != nil {
			metrics["gpu"] = map[string]any{"util": w.GPUPercent, "memUsed": w.GPUMemoryBytes, "memTotal": w.GPUMemoryLimitBytes}
		}
		list = append(list, map[string]any{"runnerId": w.ID, "host": w.Hostname, "status": w.Status, "paused": w.Paused,
			"lastHeartbeatAt": w.LastSeen, "connectedAt": w.ConnectedAt, "info": info, "metrics": metrics, "slots": w.Slots, "busy": w.Busy})
	}
	return ok("runners_loaded", map[string]any{"runners": list})
}
