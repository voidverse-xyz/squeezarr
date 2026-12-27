package httpapi

import (
	"errors"
	"net/http"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/scheduler"
)

func (s *server) testEncode(r *http.Request) response {
	var input struct {
		ProfileID string                `json:"profileId"`
		Template  bool                  `json:"template"`
		WorkerID  string                `json:"workerId"`
		DeviceID  *string               `json:"deviceId"`
		Quality   *media.EncoderQuality `json:"quality"`
	}
	expected, err := revision(r)
	if err != nil || expected < 1 || decode(r, &input) != nil || input.ProfileID == "" || input.WorkerID == "" || input.DeviceID == nil || (*input.DeviceID != "" && !media.ValidDeviceID(*input.DeviceID)) {
		return badRequest()
	}
	job, err := s.monitor.TestEncode(r.Context(), scheduler.TestRequest{
		FileID: r.PathValue("id"), Revision: expected, ProfileID: input.ProfileID, Template: input.Template,
		WorkerID: input.WorkerID, DeviceID: *input.DeviceID, Quality: input.Quality,
	})
	if errors.Is(err, scheduler.ErrTestUnavailable) {
		return failureResponse(409, "test_unavailable")
	}
	if err != nil {
		return result("", nil, err)
	}
	return accepted("test_requested", map[string]string{"jobId": job})
}
