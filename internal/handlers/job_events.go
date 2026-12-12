package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// StreamJobEvents serves Server-Sent Events for a single job. The client gets
// one `update` event per state change containing the full job JSON snapshot.
//
// We always send an initial snapshot on connect so the client doesn't have to
// race-condition between Subscribe and the first state mutation. After that
// we just relay whatever notifySubscribers emits, plus a `:keepalive` comment
// every 25 s so middlewares (nginx, AWS ALB) don't terminate an idle stream.
//
// The handler exits when:
//   - the job reaches a terminal status (completed | failed) and the final
//     snapshot has been flushed, OR
//   - the client disconnects (ctx done), OR
//   - the server starts shutting down (SetShutdown); the browser then falls
//     back to polling, OR
//   - the subscriber channel closes for any reason.
func (h *ConversionHandler) StreamJobEvents(c *gin.Context) {
	jobID := strings.TrimSpace(c.Param("jobId"))
	if jobID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Job ID is required"})
		return
	}
	job, err := h.jobManager.GetJob(jobID)
	if err != nil {
		// MM237: a job a restart cut off ends the stream with its terminal
		// failed snapshot, as a live job's stream would.
		if rec, ok := h.recordedJobStatus(c, jobID, true); ok {
			c.Header("Content-Type", "text/event-stream")
			c.Header("Cache-Control", "no-cache")
			c.Header("X-Accel-Buffering", "no")
			_ = writeSSEEvent(c.Writer, "update", rec)
			c.Writer.Flush()
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "Job not found"})
		return
	}
	if !authorizeJobStatus(c, h.jobManager, job) { // MA08
		denyJobAccess(c)
		return
	}

	// SSE response headers. Disable any buffering at the proxy layer.
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	h.jobManager.TouchJobPoll(jobID) // MM31
	ch := h.jobManager.Subscribe(jobID)
	defer h.jobManager.Unsubscribe(jobID, ch)

	// Send the current snapshot immediately so the client renders without
	// waiting for the next pipeline tick.
	if snap, err := h.jobManager.GetJob(jobID); err == nil {
		_ = writeSSEEvent(c.Writer, "update", h.withMetadataFields(snap))
		c.Writer.Flush()
	}

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	ctx := c.Request.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.shutdown:
			return
		case <-keepalive.C:
			h.jobManager.TouchJobPoll(jobID) // an open stream is a watching tab
			if _, err := io.WriteString(c.Writer, ": keepalive\n\n"); err != nil {
				return
			}
			c.Writer.Flush()
		case snapshot, ok := <-ch:
			if !ok {
				return
			}
			if snapshot == nil {
				continue
			}
			h.jobManager.TouchJobPoll(jobID)
			if err := writeSSEEvent(c.Writer, "update", h.withMetadataFields(snapshot)); err != nil {
				return
			}
			c.Writer.Flush()
			// Once the job hits a terminal state, push one final snapshot and
			// close the stream. The client treats stream close as "done".
			if snapshot.Status == models.StatusCompleted || snapshot.Status == models.StatusFailed {
				return
			}
		}
	}
}

// writeSSEEvent emits a single SSE record in the format:
//
//	event: <name>
//	data: <json>
//	\n
//
// Multi-line data is split into multiple `data:` lines per the spec.
func writeSSEEvent(w io.Writer, event string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\n", event); err != nil {
		return err
	}
	for _, line := range strings.Split(string(body), "\n") {
		if _, err := fmt.Fprintf(w, "data: %s\n", line); err != nil {
			return err
		}
	}
	_, err = io.WriteString(w, "\n")
	return err
}
