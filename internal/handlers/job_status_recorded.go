package handlers

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// MM237: GET /api/job/:id and its SSE stream after an API restart.
//
// The in-memory job map does not survive a restart, so a tab or phone still
// watching a job that the restart cut off used to get 404 "Job not found"
// (the web kept its spinner; the phone said "lost"). The SIGTERM drain and the
// next start's sweep now write that job's failure to mm_conversion_jobs, so the
// status routes fall back to the record, under the same ownership rules as the
// download fallback (MM24), and answer a terminal failed snapshot with
// errorCode interrupted_by_restart, which every client can translate.

// recordedJobStatus rebuilds a FAILED job from its durable record. Only a
// failure is rebuilt: a completed job's status poll never needs the record
// (the client already has its result link, served by the download fallback),
// and a row still marked running is the sweep's to end. ok is false when the
// caller must answer as before (404 "Job not found"); a stranger gets exactly
// that answer, so ids cannot be probed.
func (h *ConversionHandler) recordedJobStatus(c *gin.Context, jobID string, allowQuerySID bool) (*models.ConversionJob, bool) {
	if h == nil || h.records == nil {
		return nil, false
	}
	rec, err := h.records.JobRecord(c.Request.Context(), jobID)
	if err != nil || !rec.Found || rec.Status != string(models.StatusFailed) {
		return nil, false
	}
	if !authorizeRecordAccess(c, rec, jobID, allowQuerySID) {
		return nil, false
	}
	job := &models.ConversionJob{
		ID:          jobID,
		Status:      models.StatusFailed,
		Error:       strings.TrimSpace(rec.ErrorMessage),
		Mode:        rec.Mode,
		Options:     map[string]interface{}{},
		CreatedAt:   rec.CreatedAt,
		CompletedAt: rec.CompletedAt,
	}
	if models.IsInterruptedByRestart(rec.ErrorMessage) {
		job.ErrorCode = models.ErrorCodeInterruptedByRestart
		job.Error = models.InterruptedByRestartMessage
	}
	return job, true
}
