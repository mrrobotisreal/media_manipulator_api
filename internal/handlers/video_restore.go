package handlers

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/cmdaudit"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/gpu"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/retention"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// VideoRestoreHandler serves the AI Video Restoration endpoints. It gets its
// own handler struct (like StudioHandler) so the restoration pipeline's deps —
// GPU manager, telemetry store, command audit runner — don't bleed into the
// general conversion handler. Job status/result flows through the shared
// /api/job/:jobId machinery.
type VideoRestoreHandler struct {
	jobManager *services.JobManager
	cfg        *config.Config
	s3Client   *s3.Client
	restore    *services.RestoreService
}

// NewVideoRestoreHandler wires the restoration service. The service is only
// constructed when S3 is configured — without it uploads can't exist, so the
// endpoints answer 503.
func NewVideoRestoreHandler(jobManager *services.JobManager, cfg *config.Config, s3Client *s3.Client, gpuMgr *gpu.Manager, store *telemetry.Store, runner *cmdaudit.Runner) *VideoRestoreHandler {
	var restore *services.RestoreService
	if s3Client != nil {
		restore = services.NewRestoreService(cfg, jobManager, s3Client, gpuMgr, store, runner)
	}
	return &VideoRestoreHandler{
		jobManager: jobManager,
		cfg:        cfg,
		s3Client:   s3Client,
		restore:    restore,
	}
}

// RegisterVideoRestoreRoutes mounts the restoration endpoints on the /api group.
func RegisterVideoRestoreRoutes(r gin.IRouter, h *VideoRestoreHandler) {
	r.GET("/video-restore/capabilities", h.GetRestoreCapabilities)
	r.POST("/video-restore/start", h.StartVideoRestore)
	r.GET("/video-restore/:jobId/results", h.GetRestoreResults)
	r.GET("/video-restore/:jobId/result/:name", h.GetRestoreResultFile)
}

// restoreResultsJob resolves the job for the two results routes: it must exist,
// be a restore job, be visible to the caller, and be completed. Failures have
// already been written to the response.
func (h *VideoRestoreHandler) restoreResultsJob(c *gin.Context, allowQuerySID bool) (*models.ConversionJob, bool) {
	jobID := strings.TrimSpace(c.Param("jobId"))
	job, err := h.jobManager.GetJob(jobID)
	if err != nil || job.Mode != "restore" {
		c.JSON(http.StatusNotFound, gin.H{"error": "Job not found"})
		return nil, false
	}
	if !authorizeJobAccessSID(c, h.jobManager, job, allowQuerySID) {
		denyJobAccess(c)
		return nil, false
	}
	if job.Status != models.StatusCompleted {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Job not completed"})
		return nil, false
	}
	return job, true
}

// GetRestoreResults lists the original clip and every model of a completed
// restore job. Failed models are listed without fileName.
func (h *VideoRestoreHandler) GetRestoreResults(c *gin.Context) {
	job, ok := h.restoreResultsJob(c, false)
	if !ok {
		return
	}
	resp, err := services.ReadRestoreResults(h.cfg.OutputDir, job.ID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Results not found"})
		return
	}
	c.JSON(http.StatusOK, resp)
}

// GetRestoreResultFile streams one result MP4 inline with HTTP range support.
// :name is resolved against the job's manifest only ("original" or a completed
// model id); anything else is 404 and user input never reaches a path join.
func (h *VideoRestoreHandler) GetRestoreResultFile(c *gin.Context) {
	job, ok := h.restoreResultsJob(c, true)
	if !ok {
		return
	}
	path, err := services.RestoreResultPath(h.cfg.OutputDir, job.ID, c.Param("name"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Not found"})
		return
	}
	file, err := os.Open(path)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Not found"})
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Not found"})
		return
	}
	name := filepath.Base(path)
	c.Header("Content-Type", "video/mp4")
	c.Header("Content-Disposition", fmt.Sprintf("inline; filename=%q", name))
	c.Header("Accept-Ranges", "bytes")
	c.Header("Cache-Control", "private, max-age=300")
	c.Header("X-Content-Type-Options", "nosniff")
	http.ServeContent(c.Writer, c.Request, name, info.ModTime(), file)
}

// GetRestoreCapabilities reports feature flags, limits and per-model
// availability (cheap stat() checks against the configured script/venv paths
// at request time).
func (h *VideoRestoreHandler) GetRestoreCapabilities(c *gin.Context) {
	if h.restore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Video restoration is not configured on this server"})
		return
	}
	// MM236: the clip limit and the long-video mode depend on the caller's
	// plan, so the answer is per caller and must not be shared by a cache.
	c.Header("Cache-Control", "private, no-cache")
	c.Header("Vary", "Authorization")
	c.JSON(http.StatusOK, h.restore.CapabilitiesFor(h.restorePlanFor(c)))
}

// restorePlanFor is the caller's restoration allowance (MM236): the resolved
// tier's clip and long-video limits, or the deployment default when the tier
// system is off (then the pre-MM236 limits apply to everyone).
func (h *VideoRestoreHandler) restorePlanFor(c *gin.Context) services.RestorePlan {
	plan := h.restore.DefaultRestorePlan()
	if res, ok := middleware.ResolveTier(c); ok {
		if res.Limits.RestoreClipSeconds > 0 {
			plan.ClipSeconds = float64(res.Limits.RestoreClipSeconds)
		}
		plan.LongSeconds = float64(res.Limits.RestoreLongSeconds)
	}
	return plan
}

// restoreLongUpgradePath is the lowest plan above the caller's that has the
// long-video mode: "signup" when the free plan has it, else the plan's name;
// "" when no public plan does.
func (h *VideoRestoreHandler) restoreLongUpgradePath(c *gin.Context) string {
	current := tiers.TierAnonymous
	if res, ok := middleware.ResolveTier(c); ok {
		current = res.Tier
	}
	rows := map[tiers.Tier]config.RestoreTierRow{
		tiers.TierFree:    h.cfg.RestoreTiers.Free,
		tiers.TierPremium: h.cfg.RestoreTiers.Premium,
		tiers.TierPro:     h.cfg.RestoreTiers.Pro,
	}
	for _, t := range tiers.All() {
		if tiers.Rank(t) <= tiers.Rank(current) || rows[t].LongSeconds <= 0 {
			continue
		}
		if t == tiers.TierFree {
			return "signup"
		}
		return string(t)
	}
	return ""
}

// StartVideoRestore validates the request, creates the job with the full
// stage timeline pre-populated (so "queued" is visible immediately), kicks
// the pipeline goroutine, and returns 202 with the job id.
func (h *VideoRestoreHandler) StartVideoRestore(c *gin.Context) {
	if h.restore == nil || h.s3Client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Video restoration is not configured on this server"})
		return
	}
	if !h.cfg.RestoreEnabled {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Video restoration is currently disabled"})
		return
	}

	var req models.RestoreStartRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}

	key := sanitizeUploadedVideoKey(req.S3Key)
	if key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid s3Key"})
		return
	}

	// MM236: compare (the default, up to six models side by side) or long
	// (one model over a longer video, on plans that include it).
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = models.RestoreModeCompare
	}
	if mode != models.RestoreModeCompare && mode != models.RestoreModeLong {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Mode must be compare or long"})
		return
	}
	plan := h.restorePlanFor(c)
	maxSeconds := plan.ClipSeconds
	if mode == models.RestoreModeLong {
		if plan.LongSeconds <= 0 {
			c.JSON(http.StatusForbidden, gin.H{
				"error":       "restore_long_not_in_plan",
				"message":     "Long video restoration is not included in your plan",
				"upgradePath": h.restoreLongUpgradePath(c),
			})
			return
		}
		maxSeconds = plan.LongSeconds
	}

	if err := services.ValidateRestoreClipWindow(req.ClipStartSeconds, req.ClipEndSeconds, maxSeconds); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	selected, err := services.NormalizeRestoreModels(req.Models)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	includeFrames := req.IncludeFrames
	if mode == models.RestoreModeLong {
		if err := services.ValidateRestoreLongModels(selected, h.cfg.RestoreLongModels); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		includeFrames = false
	}
	for _, id := range selected {
		if available, reason := h.restore.ModelAvailability(id); !available {
			c.JSON(http.StatusBadRequest, gin.H{"error": models.RestoreModelDisplayName(id) + ": " + reason})
			return
		}
	}

	// Scale membership only — auto-resolution against the real source height
	// (and the 4x-above-1080p rejection) happens at the probe stage, where
	// the dimensions are known server-side.
	if req.Scale != 0 && req.Scale != 2 && req.Scale != 4 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Scale must be 0 (auto), 2, or 4"})
		return
	}

	headCtx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	head, err := h.s3Client.HeadObject(headCtx, &s3.HeadObjectInput{
		Bucket: aws.String(h.cfg.S3Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		log.Printf("video-restore: failed to verify uploaded video %s: %v", key, err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Uploaded video was not found"})
		return
	}
	objectSize := aws.ToInt64(head.ContentLength)
	if objectSize <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Uploaded video is empty"})
		return
	}
	if objectSize > h.cfg.MaxVideoUpload {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Video exceeds maximum upload size"})
		return
	}
	if req.FileSizeBytes > 0 && req.FileSizeBytes != objectSize {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Uploaded file size does not match the request"})
		return
	}

	// MM236: one AI job per started RESTORE_AI_JOB_SECONDS of clip, all or
	// nothing, charged only once the request is known to be startable. The
	// units go to the job below and come back if it fails.
	aiJobs := services.RestoreAIJobs(req.ClipEndSeconds-req.ClipStartSeconds, h.cfg.RestoreAIJobSeconds)
	if !middleware.SpendDeferredQuotaAll(c, models.MetricAIOps, aiJobs) {
		return // the 429 quota_exceeded (with `needed`) is written
	}

	fileName := safeFilename(firstNonEmpty(req.FileName, filepath.Base(key)))
	contentType := firstNonEmpty(aws.ToString(head.ContentType), "video/mp4")
	sessionID := sanitizeS3PathSegment(firstNonEmpty(c.GetHeader("X-MM-Session-ID"), req.SessionID))

	options := map[string]interface{}{
		"mode":             "restore",
		"models":           restoreModelStrings(selected),
		"clipStartSeconds": req.ClipStartSeconds,
		"clipEndSeconds":   req.ClipEndSeconds,
		"scale":            req.Scale,
		"includeFrames":    includeFrames,
		"restoreMode":      mode,
		"aiJobs":           aiJobs,
	}
	originalFile := models.OriginalFileInfo{Name: fileName, Size: objectSize, Type: contentType}
	job := h.jobManager.CreateJob(originalFile, options)
	_ = h.jobManager.SetMode(job.ID, "restore")
	recordJobCreated(c, h.jobManager, job, services.JobFacts{
		Tool:         "video_restore",
		Mode:         "restore",
		MediaKind:    string(models.FileTypeVideo),
		SourceFormat: formatOf(fileName),
		TargetFormat: "tar.gz",
	})
	if charges := middleware.QuotaChargesOf(c); len(charges) > 0 {
		h.jobManager.SetJobQuotaCharge(job.ID, charges)
	}
	stages := h.restore.BuildStages(selected)
	_ = h.jobManager.ReplaceStages(job.ID, stages, "queued")

	// Ledger: the job's directories (the per-model MP4s live in the output dir)
	// and the browser-uploaded source object. The result tarball is registered
	// by the pipeline once it exists. Process gets the owner via the context.
	registerJobDirs(c, job.ID, true, true)
	registerS3Object(c, key, "", job.ID, "", objectSize)
	restoreCtx := retention.WithScope(context.Background(), retentionScopeFor(c, job.ID, ""))

	go h.restore.Process(restoreCtx, services.RestoreRequest{
		JobID:            job.ID,
		S3Key:            key,
		FileName:         fileName,
		FileSizeBytes:    objectSize,
		ClipStartSeconds: req.ClipStartSeconds,
		ClipEndSeconds:   req.ClipEndSeconds,
		Models:           selected,
		Scale:            req.Scale,
		IncludeFrames:    includeFrames,
		SessionID:        sessionID,
		RequestID:        c.Writer.Header().Get("X-MM-Request-ID"),
		GPUPriority:      gpuPriorityFor(c),
		Mode:             mode,
		FrameCap:         h.cfg.RestoreFrameCap(maxSeconds),
		AIJobs:           aiJobs,
	})

	c.JSON(http.StatusAccepted, models.RestoreStartResponse{JobID: job.ID})
}

func restoreModelStrings(ids []models.RestoreModelID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, string(id))
	}
	return out
}
