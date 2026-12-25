package httpapi

import (
	"encoding/json"
	"strconv"
	"testing"

	"squeezarr/v2/internal/store"
)

func TestJobDetailAndRevisionBoundPriority(t *testing.T) {
	c, db := api(t, "")
	c.call("GET", "jobs/unknown", nil, 404)
	c.call("GET", "jobs/unknown/attempts", nil, 404)
	id, err := db.RequestScan(t.Context(), "lab")
	if err != nil {
		t.Fatal(err)
	}
	path := "jobs/" + id
	var job store.Job
	if err := json.Unmarshal(c.call("GET", path, nil, 200), &job); err != nil {
		t.Fatal(err)
	}
	if job.Priority != nil || job.CanPrioritize || job.Revision < 1 {
		t.Fatal(job)
	}
	c.call("GET", path+"/attempts?limit=10", nil, 200)
	c.call("GET", path+"/attempts?limit=1000", nil, 400)
	header := strconv.Quote(strconv.FormatInt(job.Revision, 10))
	for _, body := range []any{nil, "0", 1234, -1, 1.2} {
		c.call("PUT", path+"/priority", map[string]any{"priority": body}, 400, "If-Match", header)
	}
	c.call("PUT", path+"/priority", map[string]int{"priority": 0}, 400)
	c.call("PUT", path+"/priority", map[string]int{"priority": 0}, 409, "If-Match", header)
}
