package legacy

import "encoding/json"

const jobFields = "jobId type payload status createdAt startedAt finishedAt progress error preparedOutputPath finalOutputPath taskGenerationId outputMode lifecyclePhase"

type legacyJob struct {
	Type       string  `json:"type"`
	Status     string  `json:"status"`
	CreatedAt  integer `json:"createdAt"`
	StartedAt  integer `json:"startedAt"`
	FinishedAt integer `json:"finishedAt"`
	Prepared   string  `json:"preparedOutputPath"`
	Final      string  `json:"finalOutputPath"`
	Mode       string  `json:"outputMode"`
	Phase      string  `json:"lifecyclePhase"`
	Generation string  `json:"taskGenerationId"`
	Payload    struct {
		FileID     string `json:"fileId"`
		ProfileID  string `json:"settingId"`
		ProbeJobID string `json:"probeJobId"`
	} `json:"payload"`
}

var jobKinds = map[string]string{"SCAN_DIRECTORY": "scan", "PROBE_FILE": "probe", "TRANSCODE_FILE": "transcode"}
var jobStatuses = map[string]string{"done": "succeeded", "failed": "failed", "pending": "held", "running": "held"}

func (a *assessment) job(doc Document, values fields) {
	a.known(values, jobFields)
	v := legacyJob{Status: "pending"}
	if json.Unmarshal(doc.Raw, &v) != nil || jobKinds[v.Type] == "" || jobStatuses[v.Status] == "" {
		a.block("invalid_job", doc.ID)
		return
	}
	if populated(values["payload"]) {
		payload, err := object(values["payload"])
		if err != nil {
			a.block("invalid_job_payload", doc.ID)
			return
		}
		a.known(payload, "fileId settingId probeJobId")
	}
	t := &a.Report.Totals
	t.JobKinds[v.Type]++
	t.JobStatus[v.Status]++
	job := Job{
		ID: doc.ID, Kind: jobKinds[v.Type], Status: jobStatuses[v.Status],
		FileID: v.Payload.FileID, ProfileID: v.Payload.ProfileID,
		CreatedAt: int64(v.CreatedAt), StartedAt: int64(v.StartedAt), FinishedAt: int64(v.FinishedAt),
	}
	if job.Status == "held" {
		t.HeldJobs++
		if v.Status == "running" || v.Phase != "" || v.Prepared != "" || v.Final != "" || populated(values["taskGenerationId"]) {
			a.block("interrupted_job", job.ID)
		}
		if job.FinishedAt != 0 {
			a.block("inconsistent_job_lifecycle", job.ID)
		}
	} else if v.Phase != "" && v.Phase != "done" && v.Phase != "failed" {
		a.block("unresolved_job_phase", job.ID)
	}
	if job.Kind == "scan" {
		if job.FileID != "" {
			a.block("invalid_scan_reference", job.ID)
			return
		}
		if len(a.Roots) != 1 {
			a.archiveOnly(job, "global_scan_scope")
			return
		}
		job.RootID = a.Roots[0].ID
	} else {
		if a.scratchIDs[job.FileID] {
			if job.Kind != "probe" || v.Status != "done" || job.FinishedAt <= 0 || v.Prepared != "" || v.Final != "" || v.Generation != "" {
				a.block("unresolved_scratch_reference", job.ID)
				return
			}
			a.archiveOnly(job, "scratch_probe_archived")
			return
		}
		i, found := a.fileIndex[job.FileID]
		if !found {
			a.archiveOnly(job, "missing_file_reference")
			return
		}
		file := &a.Files[i]
		job.RootID = file.RootID
		if job.Kind == "transcode" {
			if _, ok := a.profiles[job.ProfileID]; !ok {
				if job.Status == "held" {
					a.block("pending_profile_missing", job.ID)
				} else {
					a.warn("historical_profile_missing", job.ID)
				}
			}
			start := len(file.Artifacts)
			prepared := a.exclude(file, v.Prepared, "scratch")
			role := "result"
			if v.Mode == "overwrite" {
				role = "overwrite"
			}
			final := a.exclude(file, v.Final, role)
			if prepared != "" {
				a.claimScratch(*file, job, v, prepared, final, start)
			}
		}
	}
	if job.Status == "held" {
		intent := job.RootID + "/" + job.FileID + "/" + job.Kind + "/" + job.ProfileID
		if a.intents[intent] {
			a.block("duplicate_pending_intent", job.ID)
		}
		a.intents[intent] = true
	} else if job.FinishedAt == 0 {
		// No fabricated finish timestamp for pruned or incomplete history.
		a.archiveOnly(job, "missing_finish_time")
		return
	}
	a.Jobs = append(a.Jobs, job)
}

func (a *assessment) archiveOnly(j Job, code string) {
	a.Report.Totals.ArchiveOnlyJobs++
	if j.Status == "held" {
		a.block(code, j.ID)
	} else {
		a.warn(code, j.ID)
	}
}
