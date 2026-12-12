package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
	"github.com/mrrobotisreal/media_manipulator_api/internal/analyticsemit"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
	"github.com/mrrobotisreal/media_manipulator_api/internal/validation"
)

type ConversionHandler struct {
	jobManager         *services.JobManager
	converter          *services.Converter
	cfg                *config.Config
	inspector          *services.MediaInspector
	analysisJobs       *services.AnalysisQueue
	transcription      *services.TranscriptionService
	transcode          *services.TranscodeService
	specializedTools   *services.SpecializedToolsService
	captionTranslator  *services.CaptionTranslatorService
	stitchAudioTool    *services.StitchAudioToVideoService
	s3Client           *s3.Client
	s3Presign          *s3.PresignClient
	faceDetectionStore *services.FaceDetectionStore
	aiService          *services.AIService
	tierRegistry       *tiers.Registry
	// analytics is the server-truth product-analytics feed. Attached by a setter
	// rather than a constructor parameter because NewConversionHandler's signature
	// is already at the limit of readability, and because nil is a fully supported
	// configuration — see SetAnalyticsEmitter.
	analytics *analyticsemit.Emitter
	// records is the durable job lookup the download routes fall back to when the
	// in-memory job map no longer has the job (API restart). nil = no fallback.
	records JobRecordSource
	// data serves the MM24 delete / keep-longer routes. nil = not mounted.
	data *DataHandler
	// share serves the MM32 result-link routes. nil = not mounted.
	share *ShareHandler
	// videoSummary serves the MM74 /summarize routes. nil = not mounted.
	videoSummary *VideoSummaryHandler

	// shutdown closes when the server starts shutting down, so open job event
	// streams end at once instead of holding http.Server.Shutdown for its whole
	// timeout. nil = no signal (tests, and a nil channel never fires in select).
	shutdown <-chan struct{}

	// enqueueAnalysis overrides analysisJobs.Enqueue (tests).
	enqueueAnalysis func(services.AnalysisJob)
}

// SetShutdown gives the job event streams the app context's Done channel.
// http.Server.Shutdown does not cancel the contexts of requests already being
// served, so without it an open /job/:id/events stream keeps the server up
// until the shutdown deadline (30 s) on every restart.
func (h *ConversionHandler) SetShutdown(done <-chan struct{}) {
	if h == nil {
		return
	}
	h.shutdown = done
}

// SetJobRecords attaches the durable job lookup (MM24 download-after-restart).
func (h *ConversionHandler) SetJobRecords(r JobRecordSource) {
	if h != nil {
		h.records = r
	}
}

// SetDataHandler attaches the MM24 per-item delete / keep-longer routes.
func (h *ConversionHandler) SetShareHandler(s *ShareHandler) {
	if h != nil {
		h.share = s
	}
}

// SetVideoSummaryHandler attaches the MM74 /summarize routes (mounted by
// cmd/api's setupRouter through VideoSummary()).
func (h *ConversionHandler) SetVideoSummaryHandler(v *VideoSummaryHandler) {
	if h != nil {
		h.videoSummary = v
	}
}

// VideoSummary returns the attached summary handler, or nil.
func (h *ConversionHandler) VideoSummary() *VideoSummaryHandler {
	if h == nil {
		return nil
	}
	return h.videoSummary
}

func (h *ConversionHandler) SetDataHandler(d *DataHandler) {
	if h != nil {
		h.data = d
	}
}

// SetAnalyticsEmitter attaches the server-truth analytics feed. Optional: a nil
// emitter (the default, and what an unconfigured box has) makes every emission a
// no-op. Matches the SetJobManager/SetRecorder wiring style used elsewhere.
func (h *ConversionHandler) SetAnalyticsEmitter(e *analyticsemit.Emitter) {
	if h == nil {
		return
	}
	h.analytics = e
}

func NewConversionHandler(jobManager *services.JobManager, converter *services.Converter, cfg *config.Config, inspector *services.MediaInspector, analysisJobs *services.AnalysisQueue, transcription *services.TranscriptionService, s3Client *s3.Client, faceDetectionStore *services.FaceDetectionStore, tierRegistry *tiers.Registry) *ConversionHandler {
	converter.SetJobManager(jobManager)
	converter.SetFaceDetectionStore(faceDetectionStore)
	var presign *s3.PresignClient
	if s3Client != nil {
		presign = s3.NewPresignClient(s3Client)
	}
	// Build a standalone AIService instance for the lightweight detect-only
	// preview endpoint. The converter has its own AI service for the final
	// conversion job; we keep this one separate so detect doesn't depend on a
	// job's lifecycle.
	var ai *services.AIService
	if cfg != nil && cfg.AIEnabled {
		ai = services.NewAIService(cfg)
	}
	var transcode *services.TranscodeService
	if s3Client != nil {
		transcode = services.NewTranscodeService(cfg, jobManager, inspector, transcription, s3Client)
	}
	specializedTools := services.NewSpecializedToolsService(cfg, jobManager)
	captionTranslator := services.NewCaptionTranslatorService(cfg, jobManager)
	stitchAudioTool := services.NewStitchAudioToVideoService(cfg, jobManager)
	return &ConversionHandler{
		jobManager:         jobManager,
		converter:          converter,
		cfg:                cfg,
		inspector:          inspector,
		analysisJobs:       analysisJobs,
		transcription:      transcription,
		transcode:          transcode,
		specializedTools:   specializedTools,
		captionTranslator:  captionTranslator,
		stitchAudioTool:    stitchAudioTool,
		s3Client:           s3Client,
		s3Presign:          presign,
		faceDetectionStore: faceDetectionStore,
		aiService:          ai,
		tierRegistry:       tierRegistry,
	}
}

func RegisterConversionRoutes(r gin.IRouter, h *ConversionHandler) {
	r.POST("/metadata/inspect", h.InspectMetadata)
	r.POST("/upload", h.UploadFile)
	r.POST("/video-upload/presign", h.PresignVideoUpload)
	r.POST("/video-upload/complete", h.CompleteVideoUpload)
	r.GET("/job/:jobId", h.GetJobStatus)
	r.GET("/job/:jobId/events", h.StreamJobEvents)
	r.GET("/job/:jobId/metadata", h.GetJobMetadata)
	r.GET("/job/:jobId/metadata/diff", h.GetJobMetadataDiff)
	r.GET("/job/:jobId/metadata/binary/:entryId", h.GetJobMetadataBinary)
	r.GET("/download/:jobId", h.DownloadFile)
	// MM80: owner mints a short-lived signed link for a native browser download.
	r.POST("/download/:jobId/link", h.CreateDownloadLink)
	// MM81: "Download as MP3" for a WAV result (owner; free, own rate bucket).
	r.POST("/download/:jobId/mp3", h.StartMP3Download)
	r.GET("/download/:jobId/mp3", h.MP3DownloadStatus)
	if h != nil && h.data != nil {
		// MM24: owner-scoped deletion and "keep longer".
		r.DELETE("/jobs/:jobId", h.data.DeleteJob)
		r.PATCH("/jobs/:jobId/retention", h.data.KeepJobLonger)
	}
	r.GET("/result/:jobId", h.InlineResult)
	if h != nil && h.share != nil {
		// MM32: owner-scoped share/revoke and the public, token-addressed read routes.
		r.POST("/jobs/:jobId/share", h.share.CreateShare)
		r.DELETE("/jobs/:jobId/share", h.share.RevokeShare)
		r.GET("/share/:token", h.share.GetShare)
		r.GET("/share/:token/file", h.share.GetShareFile)
	}
	r.GET("/transcript/:jobId", h.GetTranscriptResult)
	r.GET("/analysis/:jobId", h.GetAnalysisResult)

	// Lightweight preview/helper endpoint that detects faces and stashes the
	// boxes server-side. The final conversion still goes through /upload.
	r.POST("/ai/faces/detect", h.DetectFaces)

	r.POST("/video-transcode/probe", h.ProbeVideoForTranscode)
	r.POST("/video-transcode/start", h.StartVideoTranscode)
	r.GET("/video-transcode/capabilities", h.GetTranscodeCapabilities)
}

func (h *ConversionHandler) UploadFile(c *gin.Context) {
	file, fileHeader, err := h.multipartFile(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	defer file.Close()

	options, err := parseOptions(c.Request.FormValue("options"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if msg := invalidCutoutFill(options); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	// MM201: an unknown stem count, or six while the switch is off, is refused
	// here, before any allowance is spent, byte saved or GPU asked for.
	if msg := invalidStemCount(options, h.cfg); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	// MM200: speaker labels while the switch is off, or a speaker count
	// outside automatic/2-8, is refused before any allowance is spent.
	if msg := invalidTranscribeSpeakers(options, h.cfg); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	// MM195: an upscale size other than 2, 4 or 8, or 8 while its switch is
	// off, is refused before any allowance is spent.
	if msg := invalidUpscaleScale(options, h.cfg); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg, "reason": "upscale_scale"})
		return
	}

	// MM18: refuse an explicit over-cap output height before anything is saved.
	if refuseOutputHeight(c, requestedOutputHeight(options)) {
		return
	}

	// MM90: spend exactly one allowance, chosen by the job: `ai_ops` for a
	// model-run AI operation or a transcription, `ops` for everything else.
	// False means the 429 is already written. A later refusal below refunds
	// the unit, and a job that fails refunds it through recordJobCreated.
	if !middleware.SpendDeferredQuota(c, QuotaMetricForJob(options)) {
		return
	}

	// The job id is chosen up front so the upload lands inside its job directory
	// (uploads/<jobId>/) from the first byte; a directory is the retention unit.
	jobID := newJobID()
	incomingPath := stagedUploadPath(h.cfg.UploadDir, jobID, "incoming", safeFilename(fileHeader.Filename))
	if err := h.saveUploadedFile(file, incomingPath); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save file"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), h.cfg.CommandTimeout)
	defer cancel()
	fileType, mimeType := h.inspector.DetectFile(ctx, incomingPath, fileHeader.GetHeader("Content-Type"))
	if fileType == models.FileTypeUnknown {
		discardStaged(incomingPath)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Unsupported file type"})
		return
	}
	// MM195: an upscale whose result would be over the limit is refused here,
	// before a job exists or a GPU is asked for; the 4xx gives the unit back.
	if fileType == models.FileTypeImage && refuseUpscaleOutput(c, h.cfg, options, incomingPath) {
		discardStaged(incomingPath)
		return
	}

	// MM81: a stem job asking for "auto" gets its concrete format now.
	resolveStemFormatOption(ctx, h.cfg, options, fileHeader.Filename, mimeType, incomingPath)

	originalFile := models.OriginalFileInfo{Name: fileHeader.Filename, Size: fileHeader.Size, Type: mimeType}
	job := h.jobManager.CreateJobWithID(jobID, originalFile, options)
	recordJobCreated(c, h.jobManager, job, h.conversionJobFacts(job, fileType))

	jobUploadDir := filepath.Join(h.cfg.UploadDir, job.ID)
	jobOutputDir := filepath.Join(h.cfg.OutputDir, job.ID)
	if err := os.MkdirAll(jobUploadDir, 0755); err != nil {
		h.jobManager.UpdateJobError(job.ID, "Failed to create upload directory")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to prepare upload"})
		return
	}
	if err := os.MkdirAll(jobOutputDir, 0755); err != nil {
		h.jobManager.UpdateJobError(job.ID, "Failed to create output directory")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to prepare output"})
		return
	}
	registerJobDirs(c, job.ID, true, true)

	uploadPath := filepath.Join(jobUploadDir, "original_"+safeFilename(fileHeader.Filename))
	if err := os.Rename(incomingPath, uploadPath); err != nil {
		h.jobManager.UpdateJobError(job.ID, "Failed to finalize uploaded file")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to finalize upload"})
		return
	}

	h.writeOriginalMetadata(ctx, job.ID, uploadPath, fileType, fileHeader.Filename, mimeType, jobOutputDir)

	// Duration and resolution caps.
	report := probeUpload(ctx, h.cfg, fileType, uploadPath)
	if rejection := overLimit(c, h.cfg, report); rejection != nil {
		_ = h.jobManager.UpdateJobError(job.ID, rejection.UserMessage)
		_ = os.RemoveAll(jobUploadDir)
		c.JSON(rejection.HTTPStatus, gin.H{"error": rejection.UserMessage, "reason": rejection.Reason})
		return
	}
	// MM185: a compress-to-a-target-size job is checked before encoding.
	if msg := refuseTarget(c, fileType, options, report); msg != "" {
		_ = h.jobManager.UpdateJobError(job.ID, msg)
		_ = os.RemoveAll(jobUploadDir)
		return
	}

	// Skip background analysis for PDFs — the analysis queue targets image,
	// video, and audio media and has nothing to do with documents.
	var after *pendingAnalysis
	if fileType != models.FileTypeDocument {
		after = h.planAnalysis(job, services.AnalysisJob{JobID: job.ID, InputPath: uploadPath, OutputDir: jobOutputDir, FileType: fileType, MimeType: mimeType})
	}
	go h.processConversion(job, uploadPath, jobOutputDir, after)

	c.JSON(http.StatusOK, models.UploadResponse{JobID: job.ID})
}

func (h *ConversionHandler) GetJobStatus(c *gin.Context) {
	jobID := strings.TrimSpace(c.Param("jobId"))
	if jobID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Job ID is required"})
		return
	}
	job, err := h.jobManager.GetJob(jobID)
	if err != nil {
		// MM237: a job a restart cut off is failed in its durable record.
		if rec, ok := h.recordedJobStatus(c, jobID, true); ok {
			c.JSON(http.StatusOK, rec)
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "Job not found"})
		return
	}
	if !authorizeJobStatus(c, h.jobManager, job) { // MA08
		denyJobAccess(c)
		return
	}
	h.jobManager.TouchJobPoll(jobID) // MM31: a tab is watching this job
	c.JSON(http.StatusOK, h.withMetadataFields(job))
}

// resolveCompletedResult is the shared lookup behind /download/:jobId and
// /result/:jobId: it finds the job, enforces ownership, requires completion and
// locates the output file. On failure it has already written the response.
// allowQuerySID lets the inline route accept ?sid= for media elements.
func (h *ConversionHandler) resolveCompletedResult(c *gin.Context, allowQuerySID bool) (job *models.ConversionJob, path string, info os.FileInfo, ok bool) {
	return h.resolveCompletedResultAuth(c, allowQuerySID, false)
}

// resolveCompletedResultAuth is resolveCompletedResult where granted=true means
// the caller already proved access another way (an MM80 signed download token
// for exactly this job) and the ownership check is skipped. Existence,
// completion and the file check still apply.
func (h *ConversionHandler) resolveCompletedResultAuth(c *gin.Context, allowQuerySID, granted bool) (job *models.ConversionJob, path string, info os.FileInfo, ok bool) {
	jobID := strings.TrimSpace(c.Param("jobId"))
	if jobID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Job ID is required"})
		return nil, "", nil, false
	}
	job, err := h.jobManager.GetJob(jobID)
	if err != nil {
		// MM24: after an API restart the in-memory map is empty but history (served
		// from Postgres and the ledger) still lists the download link.
		if h.records != nil {
			return h.resolveRecordedResult(c, jobID, allowQuerySID, granted)
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "Job not found"})
		return nil, "", nil, false
	}
	if !granted && !authorizeJobAccessSID(c, h.jobManager, job, allowQuerySID) {
		denyJobAccess(c)
		return nil, "", nil, false
	}
	if job.Status != models.StatusCompleted {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Job not completed"})
		return nil, "", nil, false
	}
	path = h.outputPath(job, filepath.Join(h.cfg.OutputDir, job.ID))
	info, err = os.Stat(path)
	if err != nil || info.IsDir() {
		c.JSON(http.StatusNotFound, gin.H{"error": "Converted file not found"})
		return nil, "", nil, false
	}
	return job, path, info, true
}

// InlineResult serves a completed job's result with its real MIME type, HTTP
// range support and an inline disposition when the type is safe to render.
// Unsafe types (svg, html, archives, unknown) fall back to an octet-stream
// attachment.
func (h *ConversionHandler) InlineResult(c *gin.Context) {
	job, outputPath, info, ok := h.resolveCompletedResult(c, true)
	if !ok {
		return
	}
	mime := h.ensureResultMime(job, outputPath)
	file, err := os.Open(outputPath)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Converted file not found"})
		return
	}
	defer file.Close()
	serveResultFile(c, file, info, mime, h.resultName(c, job), true, "private, max-age=300")
}

// serveResultFile writes one result file with MM05's rules: real MIME, HTTP range
// support and an inline disposition only when wantInline is true AND the type is
// safe to render; everything else (svg, html, archives, unknown) is an
// octet-stream attachment. Shared by GET /api/result/:jobId and the MM32 public
// GET /api/share/:token/file so the two can never drift.
func serveResultFile(c *gin.Context, file *os.File, info os.FileInfo, mime, name string, wantInline bool, cacheControl string) {
	if wantInline && inlineSafeMime(mime) {
		c.Header("Content-Type", mime)
		c.Header("Content-Disposition", fmt.Sprintf("inline; filename=%q", name))
	} else {
		c.Header("Content-Type", "application/octet-stream")
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	}
	c.Header("Accept-Ranges", "bytes")
	c.Header("Cache-Control", cacheControl)
	c.Header("X-Content-Type-Options", "nosniff")
	http.ServeContent(c.Writer, c.Request, name, info.ModTime(), file)
}

func (h *ConversionHandler) DownloadFile(c *gin.Context) {
	// MM80: ?token= is a signed download link (see download_link.go). A request
	// that carries one is authorized by the token ALONE: an invalid, expired or
	// other-job token is refused even if headers are present. Requests without
	// ?token= take the original header path, byte for byte.
	granted := false
	if token := c.Query("token"); token != "" {
		if !h.acceptDownloadToken(c, token) {
			denyJobAccess(c)
			return
		}
		granted = true
	}
	job, outputPath, info, ok := h.resolveCompletedResultAuth(c, false, granted)
	if !ok {
		return
	}
	h.ensureResultMime(job, outputPath)
	servedFormat := ""
	if claims, ok := downloadTokenClaims(c); ok && claims.Variant != "" {
		// MM81: a link to a derived file (the cached MP3 of a WAV result). Only
		// ever reachable through a sealed token, minted after the owner check.
		vpath, vinfo, vok := variantFile(outputPath, claims.Variant)
		if !vok {
			c.JSON(http.StatusNotFound, gin.H{"error": "Converted file not found"})
			return
		}
		outputPath, info, servedFormat = vpath, vinfo, claims.Variant
		if claims.Name == "" {
			c.Set(ctxResultName, swapExt(h.resultName(c, job), "."+claims.Variant))
		}
	}
	if claims, ok := downloadTokenClaims(c); ok && claims.Name != "" {
		// The owner's save-as name, sealed into the token at mint time.
		c.Set(ctxResultName, claims.Name)
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", h.resultName(c, job)))
	c.Header("Content-Type", "application/octet-stream")
	if granted {
		// The URL carries a credential: no shared cache may keep the response.
		c.Header("Cache-Control", "private, no-store")
		c.Header("Referrer-Policy", "no-referrer")
		// Stream through nginx at the client's pace instead of spooling a
		// multi-GB result into proxy temp files first (same as the SSE routes).
		c.Header("X-Accel-Buffering", "no")
	}
	// c.File is http.ServeFile -> ServeContent: real Content-Length, Accept-Ranges,
	// 206/416 for Range, so a browser download can resume after a network drop.
	c.File(outputPath)
	if !isFirstByteRequest(c.Request.Header.Get("Range")) {
		// A resume (Range starting past byte 0) is the same download continuing,
		// not a new one; counting it would inflate server_download_served.
		return
	}

	// Server truth for a download. Emitted AFTER c.File so it reflects a response
	// that was actually written, and emitted here rather than trusted from the
	// client because the browser's `download_completed` is fired during page
	// teardown and can be lost — this is the number that cannot be.
	//
	// The size comes from the stat, not from the job: a job's ResultSizeBytes is
	// absent on jobs from before MM182 and on recorded (post-restart) results,
	// while the file on disk is what the visitor received.
	h.emitDownloadServedAs(c, job, info.Size(), servedFormat)
}

// mediaKindFromMIME derives the analytics media kind from a stored MIME type.
//
// A download request has no detected models.FileType to hand — that lives in the creating
// handler's request, which is long gone — only the MIME string the browser sent at upload
// time. mediaKindFor cannot be reused because it takes a FileType ('video'), not a MIME
// ('video/quicktime'), and passing the latter through it silently yields an empty kind.
//
// An unrecognised prefix returns empty rather than "unknown": the analytics service treats
// an empty media kind as NULL ("not applicable"), which is the honest answer, whereas
// "unknown" claims we looked and could not tell.
func mediaKindFromMIME(mime string) string {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "image"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	case strings.HasPrefix(mime, "audio/"):
		return "audio"
	case mime == "application/pdf":
		return "document"
	default:
		return ""
	}
}

// emitDownloadServed reports one served result to the analytics service.
func (h *ConversionHandler) emitDownloadServed(c *gin.Context, job *models.ConversionJob, bytes int64) {
	h.emitDownloadServedAs(c, job, bytes, "")
}

// emitDownloadServedAs is emitDownloadServed with the delivered format when it
// differs from the job's (MM81: the MP3 of a WAV result reports "mp3").
func (h *ConversionHandler) emitDownloadServedAs(c *gin.Context, job *models.ConversionJob, bytes int64, format string) {
	if h == nil || !h.analytics.Enabled() || job == nil {
		return
	}
	props := map[string]any{"job_id": job.ID}
	if bytes > 0 {
		props["bytes"] = bytes
	}
	if format == "" {
		format = strings.TrimPrefix(h.getOutputExtension(job), ".")
	}
	if format != "" {
		props["output_format"] = format
	}
	tier := ""
	if res, ok := middleware.ResolveTier(c); ok {
		tier = string(res.Tier)
	}
	// Identity comes from the request headers. A signed-link download (MM80) is a
	// header-less browser navigation, so it uses the ids sealed into the token
	// by the owner's link request instead.
	visitor := strings.TrimSpace(c.GetHeader("X-MM-Visitor-ID"))
	session := strings.TrimSpace(c.GetHeader("X-MM-Session-ID"))
	if claims, ok := downloadTokenClaims(c); ok {
		if visitor == "" {
			visitor = claims.VisitorID
		}
		if session == "" {
			session = claims.SessionID
		}
		if claims.Tier != "" {
			tier = claims.Tier
		}
		props["via"] = "signed_link"
	}
	h.analytics.Emit(analyticsemit.Event{
		EventName:  analyticsemit.ServerDownloadServed,
		EventTS:    time.Now().UTC(),
		VisitorID:  visitor,
		SessionID:  session,
		Context:    analyticsemit.Context(conversionToolFor(job), mediaKindFromMIME(job.OriginalFile.Type), job.ID, tier),
		Properties: props,
	})
}

func (h *ConversionHandler) GetTranscriptResult(c *gin.Context) {
	jobID := strings.TrimSpace(c.Param("jobId"))
	if jobID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Job ID is required"})
		return
	}
	job, err := h.jobManager.GetJob(jobID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Job not found"})
		return
	}
	if !authorizeJobAccess(c, h.jobManager, job) {
		denyJobAccess(c)
		return
	}
	resultPath := filepath.Join(h.cfg.OutputDir, jobID, "transcribe_result.json")
	if _, err := os.Stat(resultPath); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Transcript result not found"})
		return
	}
	c.File(resultPath)
}

func (h *ConversionHandler) GetAnalysisResult(c *gin.Context) {
	jobID := strings.TrimSpace(c.Param("jobId"))
	if jobID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Job ID is required"})
		return
	}
	job, err := h.jobManager.GetJob(jobID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Job not found"})
		return
	}
	if !authorizeJobAccess(c, h.jobManager, job) {
		denyJobAccess(c)
		return
	}
	resultPath := filepath.Join(h.cfg.OutputDir, jobID, "analysis.json")
	if _, err := os.Stat(resultPath); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Analysis result not yet available"})
		return
	}
	c.File(resultPath)
}

// processConversion runs a conversion job. after, when non-nil, is the
// upload's analysis, enqueued only once the job has completed (an AI-tool job,
// MM94) so it never competes with the job's own GPU step.
func (h *ConversionHandler) processConversion(job *models.ConversionJob, inputPath string, outputDir string, after *pendingAnalysis) {
	if err := h.jobManager.UpdateJobStatus(job.ID, models.StatusProcessing); err != nil {
		log.Printf("failed to update job %s status: %v", job.ID, err)
		return
	}
	if isTranscribeMode(job) {
		h.processTranscription(job, inputPath, outputDir)
		return
	}
	if mode := specializedMode(job); mode != "" {
		h.processSpecializedTool(job, mode, inputPath, outputDir)
		return
	}
	outputPath := h.outputPath(job, outputDir)
	if err := h.converter.ConvertFile(job, inputPath, outputPath); err != nil {
		log.Printf("conversion failed for job %s: %v", job.ID, err)
		_ = h.jobManager.UpdateJobError(job.ID, err.Error())
		return
	}
	h.ensureResultMime(job, outputPath)
	h.recordStripped(job)
	h.recordResultSize(job, outputPath)
	if err := h.jobManager.UpdateJobResult(job.ID, "/api/download/"+job.ID); err != nil {
		log.Printf("failed to update job %s result: %v", job.ID, err)
		_ = h.jobManager.UpdateJobError(job.ID, "Failed to update job result")
		return
	}
	if err := h.jobManager.UpdateJobStatus(job.ID, models.StatusCompleted); err != nil {
		log.Printf("failed to mark job %s completed: %v", job.ID, err)
		return
	}
	if after != nil {
		h.enqueue(after.job)
	}
}

func (h *ConversionHandler) processTranscription(job *models.ConversionJob, inputPath, outputDir string) {
	if h.transcription == nil {
		_ = h.jobManager.UpdateJobError(job.ID, "Transcription service is not available")
		return
	}
	fileType := models.GetFileType(job.OriginalFile.Type)
	if fileType != models.FileTypeVideo && fileType != models.FileTypeAudio {
		_ = h.jobManager.UpdateJobError(job.ID, "Transcription only supports video or audio files")
		return
	}
	opts := transcribeOptionsFromJob(job.Options)
	outputPath := h.outputPath(job, outputDir)

	ctx, cancel := context.WithTimeout(context.Background(), h.cfg.CommandTimeout)
	defer cancel()
	if _, err := h.transcription.Transcribe(ctx, job, inputPath, outputPath, opts); err != nil {
		log.Printf("transcription failed for job %s: %v", job.ID, err)
		_ = h.jobManager.UpdateJobError(job.ID, err.Error())
		return
	}
	h.ensureResultMime(job, outputPath)
	h.recordResultSize(job, outputPath)
	if err := h.jobManager.UpdateJobResult(job.ID, "/api/download/"+job.ID); err != nil {
		log.Printf("failed to update job %s result: %v", job.ID, err)
		_ = h.jobManager.UpdateJobError(job.ID, "Failed to update job result")
		return
	}
	if err := h.jobManager.UpdateJobStatus(job.ID, models.StatusCompleted); err != nil {
		log.Printf("failed to mark job %s completed: %v", job.ID, err)
	}
}

func (h *ConversionHandler) processSpecializedTool(job *models.ConversionJob, mode, inputPath, outputDir string) {
	if h.specializedTools == nil {
		_ = h.jobManager.UpdateJobError(job.ID, "Specialized tools service is not available")
		return
	}
	outputPath := h.outputPath(job, outputDir)
	ctx, cancel := context.WithTimeout(context.Background(), h.cfg.CommandTimeout)
	defer cancel()
	if err := h.specializedTools.Run(ctx, job, mode, inputPath, outputPath); err != nil {
		log.Printf("specialized tool %s failed for job %s: %v", mode, job.ID, err)
		_ = h.jobManager.UpdateJobError(job.ID, err.Error())
		return
	}
	h.ensureResultMime(job, outputPath)
	h.recordResultSize(job, outputPath)
	if err := h.jobManager.UpdateJobResult(job.ID, "/api/download/"+job.ID); err != nil {
		log.Printf("failed to update job %s result: %v", job.ID, err)
		_ = h.jobManager.UpdateJobError(job.ID, "Failed to update job result")
		return
	}
	if err := h.jobManager.UpdateJobStatus(job.ID, models.StatusCompleted); err != nil {
		log.Printf("failed to mark job %s completed: %v", job.ID, err)
	}
}

// recordResultSize stores the byte size of the file GET /api/download/:jobId
// will serve for a finished standard job (MM182), so the result page can show
// "before, after, saved" and job_completed carries output_bytes. It runs before
// the job is marked completed, so the completion snapshot already has it. A
// stat failure leaves the size unset (the field is omitted); it never fails the
// job.
func (h *ConversionHandler) recordResultSize(job *models.ConversionJob, outputPath string) {
	if job == nil || h.jobManager == nil {
		return
	}
	st, err := os.Stat(outputPath)
	if err != nil || st.IsDir() {
		log.Printf("result size: job %s: %v", job.ID, err)
		return
	}
	_ = h.jobManager.SetResultSize(job.ID, st.Size())
}

func isTranscribeMode(job *models.ConversionJob) bool {
	if job == nil || job.Options == nil {
		return false
	}
	mode, _ := job.Options["mode"].(string)
	return strings.EqualFold(strings.TrimSpace(mode), "transcribe")
}

// specializedMode returns the specialized-tool mode for a job, if any, in its
// canonical lowercase form. Returns "" for non-specialized jobs.
func specializedMode(job *models.ConversionJob) string {
	if job == nil || job.Options == nil {
		return ""
	}
	mode, _ := job.Options["mode"].(string)
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case services.SpecializedModeAudioWaveform,
		services.SpecializedModeExtractAudio,
		services.SpecializedModeExtractVideoOnly,
		services.SpecializedModeExtractFrames,
		services.SpecializedModeTrimVideo:
		return mode
	}
	return ""
}

func (h *ConversionHandler) multipartFile(c *gin.Context) (io.ReadCloser, *multipartFileHeader, error) {
	uploadCap := maxUploadBytes(c, h.cfg)
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, uploadCap)
	if err := c.Request.ParseMultipartForm(uploadCap); err != nil {
		return nil, nil, fmt.Errorf("failed to parse form")
	}
	file, fileHeader, err := c.Request.FormFile("file")
	if err != nil {
		return nil, nil, fmt.Errorf("no file provided")
	}
	return file, &multipartFileHeader{Filename: fileHeader.Filename, Size: fileHeader.Size, Header: fileHeader.Header}, nil
}

type multipartFileHeader struct {
	Filename string
	Size     int64
	Header   map[string][]string
}

func (h multipartFileHeader) GetHeader(key string) string { return http.Header(h.Header).Get(key) }

func (h *ConversionHandler) saveUploadedFile(file io.Reader, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, file)
	return err
}

func (h *ConversionHandler) getOutputExtension(job *models.ConversionJob) string {
	if isTranscribeMode(job) {
		if format, ok := job.Options["format"].(string); ok && format != "" {
			return "." + strings.TrimPrefix(strings.ToLower(format), ".")
		}
		return ".txt"
	}
	if mode := specializedMode(job); mode != "" {
		return specializedExtension(job, mode)
	}
	if mode, _ := job.Options["mode"].(string); strings.EqualFold(strings.TrimSpace(mode), "caption_translator") {
		if fmtStr, _ := job.Options["format"].(string); strings.TrimSpace(fmtStr) != "" {
			return "." + strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fmtStr)), ".")
		}
		return ".srt"
	}
	if mode, _ := job.Options["mode"].(string); strings.EqualFold(strings.TrimSpace(mode), "stitch_audio_to_video") {
		return ".mp4"
	}
	if isVoiceJob(job) {
		return ".mp3"
	}
	switch models.GetFileType(job.OriginalFile.Type) {
	case models.FileTypeImage:
		if ext := aiImageExtension(job); ext != "" {
			return ext
		}
		if format, ok := job.Options["format"].(string); ok && format != "" {
			return "." + strings.TrimPrefix(format, ".")
		}
		return ".jpg"
	case models.FileTypeVideo:
		// MM81: vocals from a video's audio track are an audio stem.
		if ext := aiAudioExtension(job); ext != "" {
			return ext
		}
		if ext := aiVideoExtension(job); ext != "" {
			return ext
		}
		if format, ok := job.Options["format"].(string); ok && format != "" {
			return "." + strings.TrimPrefix(format, ".")
		}
		return ".mp4"
	case models.FileTypeAudio:
		if ext := aiAudioExtension(job); ext != "" {
			return ext
		}
		if format, ok := job.Options["format"].(string); ok && format != "" {
			return "." + strings.TrimPrefix(format, ".")
		}
		return ".mp3"
	case models.FileTypeDocument:
		return pdfOutputExtension(job)
	default:
		return ".bin"
	}
}

// pdfOutputExtension is the deterministic output extension for the PDF -> image
// pathway. It must mirror parsePDFRenderOptions in the services package: an
// "all" page selection produces a .zip of per-page images, while "first"
// produces a single .jpg/.png. Because it depends only on the options (not on
// the actual page count), the frontend can predict the download name too.
func pdfOutputExtension(job *models.ConversionJob) string {
	format := "jpg"
	if f, ok := job.Options["format"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(f)) {
		case "png":
			format = "png"
		case "jpg", "jpeg":
			format = "jpg"
		}
	}
	sel := "all"
	if s, ok := job.Options["pageSelection"].(string); ok && strings.EqualFold(strings.TrimSpace(s), "first") {
		sel = "first"
	}
	if sel == "all" {
		return ".zip"
	}
	return "." + format
}

// specializedExtension returns the output extension for the specialized
// tool modes. We branch by mode so each output type uses the user-selected
// container — and so "both" / "frames" jobs cleanly produce a single .zip
// that the existing /api/download handler can serve.
func specializedExtension(job *models.ConversionJob, mode string) string {
	switch mode {
	case services.SpecializedModeAudioWaveform:
		if nested, ok := job.Options["waveform"].(map[string]any); ok {
			sel, _ := nested["outputSelection"].(string)
			switch strings.ToLower(strings.TrimSpace(sel)) {
			case "both":
				return ".zip"
			case "image":
				if fmtStr, _ := nested["imageFormat"].(string); strings.TrimSpace(fmtStr) != "" {
					return "." + strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fmtStr)), ".")
				}
				return ".png"
			default: // video
				if fmtStr, _ := nested["videoFormat"].(string); strings.TrimSpace(fmtStr) != "" {
					return "." + strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fmtStr)), ".")
				}
				return ".mp4"
			}
		}
		return ".mp4"
	case services.SpecializedModeExtractAudio:
		if fmtStr, _ := job.Options["format"].(string); strings.TrimSpace(fmtStr) != "" {
			return "." + strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fmtStr)), ".")
		}
		return ".mp3"
	case services.SpecializedModeExtractVideoOnly:
		if fmtStr, _ := job.Options["format"].(string); strings.TrimSpace(fmtStr) != "" {
			return "." + strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fmtStr)), ".")
		}
		return ".mp4"
	case services.SpecializedModeExtractFrames:
		return ".zip"
	case services.SpecializedModeTrimVideo:
		if fmtStr, _ := job.Options["format"].(string); strings.TrimSpace(fmtStr) != "" {
			return "." + strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fmtStr)), ".")
		}
		return ".mp4"
	}
	return ".bin"
}

// aiImageExtension forces AI ops that need a specific container to use it.
// remove_background writes PNG, WebP or JPG (MM218: services.CutoutFormat, PNG
// when the format is omitted or anything else); ai_upscale prefers PNG for
// safety. Other ops fall back to the user's chosen format.
func aiImageExtension(job *models.ConversionJob) string {
	op, enabled := aiOperation(job)
	if !enabled {
		return ""
	}
	switch op {
	case services.AIImageOpRemoveBackground:
		format, _ := job.Options["format"].(string)
		return "." + services.CutoutFormat(format)
	case services.AIImageOpUpscale:
		return ".png"
	}
	return ""
}

// transcribeOptionsFromJob reads a transcription job's options (format,
// language and, MM200, speakers, speakerCount and wordTimings). The service
// runs the speaker pass only while TRANSCRIBE_SPEAKERS_ENABLED is on.
func transcribeOptionsFromJob(options map[string]interface{}) services.TranscribeOptions {
	format, _ := options["format"].(string)
	language, _ := options["language"].(string)
	speakers, _ := options["speakers"].(bool)
	words, _ := options["wordTimings"].(bool)
	count, _ := speakerCountOption(options["speakerCount"])
	return services.TranscribeOptions{Format: format, Language: language, Speakers: speakers, SpeakerCount: count, WordTimestamps: words}
}

// speakerCountOption reads "Number of speakers": absent, null, 0 or "auto"
// is automatic (0); otherwise a whole number (a JSON number, or a string
// from a hand-typed link). ok is false for anything else.
func speakerCountOption(raw interface{}) (int, bool) {
	switch v := raw.(type) {
	case nil:
		return 0, true
	case float64:
		if v != math.Trunc(v) {
			return 0, false
		}
		return int(v), true
	case string:
		t := strings.TrimSpace(strings.ToLower(v))
		if t == "" || t == "auto" {
			return 0, true
		}
		n, err := strconv.Atoi(t)
		return n, err == nil
	}
	return 0, false
}

// invalidTranscribeSpeakers is the 400 message for a transcription asking for
// speaker labels while TRANSCRIBE_SPEAKERS_ENABLED is off, or with a speaker
// count other than automatic or 2 to 8 (MM200); "" when the job can run.
// A "speakers" or "wordTimings" value that is not a boolean is refused too,
// so a typo cannot silently run a different job from the one asked for.
func invalidTranscribeSpeakers(options map[string]interface{}, cfg *config.Config) string {
	if !strings.EqualFold(strings.TrimSpace(stringOption(options, "mode")), "transcribe") {
		return ""
	}
	if raw, ok := options["wordTimings"]; ok && raw != nil {
		if _, isBool := raw.(bool); !isBool {
			return "wordTimings must be true or false"
		}
	}
	raw, present := options["speakers"]
	if !present || raw == nil {
		return ""
	}
	on, isBool := raw.(bool)
	if !isBool {
		return "speakers must be true or false"
	}
	if !on {
		return ""
	}
	if cfg == nil || !cfg.TranscribeSpeakersEnabled {
		return "speaker labels are not available yet"
	}
	n, ok := speakerCountOption(options["speakerCount"])
	if !ok || !services.ValidTranscribeSpeakerCount(n) {
		return fmt.Sprintf("speakerCount must be auto or %d to %d", services.MinTranscribeSpeakers, services.MaxTranscribeSpeakers)
	}
	return ""
}

func stringOption(options map[string]interface{}, key string) string {
	v, _ := options[key].(string)
	return v
}

// invalidCutoutFill is the 400 message for a remove_background upload whose
// `ai.backgroundFill` is not white or black (MM218), refused before any
// allowance is spent or byte is saved; "" when the options are fine.
func invalidCutoutFill(options map[string]interface{}) string {
	ai, ok := options["ai"].(map[string]interface{})
	if !ok {
		return ""
	}
	op, _ := ai["operation"].(string)
	if !strings.EqualFold(strings.TrimSpace(op), services.AIImageOpRemoveBackground) {
		return ""
	}
	raw, present := ai["backgroundFill"]
	if !present || raw == nil {
		return ""
	}
	fill, isString := raw.(string)
	if !isString || !services.ValidCutoutFill(fill) {
		return fmt.Sprintf("unsupported background fill %v: use white or black", raw)
	}
	return ""
}

// aiVideoExtension forces AI video ops that need a specific container to use
// it. Frame interpolation outputs MP4 in v1 because libx264+AAC is the safest
// everywhere-default for stitched RIFE output.
func aiVideoExtension(job *models.ConversionJob) string {
	op, enabled := aiOperation(job)
	if !enabled {
		return ""
	}
	switch op {
	case "frame_interpolation":
		return ".mp4"
	}
	return ""
}

// aiAudioExtension is the extension of a vocals/no_vocals stem. An explicit
// format (e.g. "wav", which older UIs send) is honored exactly as before; an
// empty format or "auto" follows the input (MM81, services.ResolveStemFormat):
// lossy stays lossy in the same format, lossless becomes FLAC, video becomes
// MP3. /upload already rewrites "auto" to the concrete format (with the probed
// codec, see resolveStemFormatOption); this fallback covers any other caller.
// Other AI audio ops honor the requested format.
func aiAudioExtension(job *models.ConversionJob) string {
	op, enabled := aiOperation(job)
	if !enabled {
		return ""
	}
	// MM201: a stem split is a ZIP; each stem inside it has the format below.
	if op == services.AIAudioOpSplitStems {
		return ".zip"
	}
	if services.IsStemOperation(op) {
		format, _ := job.Options["format"].(string)
		if !services.IsAutoFormat(format) {
			return "." + strings.TrimPrefix(format, ".")
		}
		return "." + services.ResolveStemFormat(job.OriginalFile.Name, job.OriginalFile.Type, "")
	}
	return ""
}

// invalidStemCount is the 400 message for a split_stems upload whose
// `ai.stems` is not 2, 4 or 6, or is 6 while AI_DEMUCS_6S_ENABLED is off
// (MM201); "" for every other job and for a count that can run.
func invalidStemCount(options map[string]interface{}, cfg *config.Config) string {
	op, enabled := aiOperation(&models.ConversionJob{Options: options})
	if !enabled || op != services.AIAudioOpSplitStems {
		return ""
	}
	ai, _ := options["ai"].(map[string]interface{})
	msg := services.StemCountError(ai["stems"], cfg != nil && cfg.Demucs6SEnabled)
	if msg == "" {
		// Normalise "4" (a hand-typed link) to the number the converter reads.
		stems, _, _ := services.ParseStemCount(ai["stems"])
		ai["stems"] = stems
	}
	return msg
}

// isStemSplitJob reports whether a job is an MM201 stem split.
func isStemSplitJob(job *models.ConversionJob) bool {
	op, enabled := aiOperation(job)
	return enabled && op == services.AIAudioOpSplitStems
}

// resolveStemFormatOption (MM81) turns a stem job's empty or "auto" format into
// the concrete one before the job is created, so the converter's validation,
// the output name, history's target format and analytics all agree. The codec
// is probed (the existing validation.Probe) only when the extension cannot tell
// lossy from lossless (.m4a may be AAC or ALAC). Other jobs are untouched.
func resolveStemFormatOption(ctx context.Context, cfg *config.Config, options map[string]interface{}, name, mime, path string) {
	if options == nil {
		return
	}
	op, enabled := aiOperation(&models.ConversionJob{Options: options})
	if !enabled || !services.IsStemOperation(op) {
		return
	}
	format, _ := options["format"].(string)
	if !services.IsAutoFormat(format) {
		return
	}
	codec := ""
	if path != "" && services.NeedsCodecProbe(name) {
		codec = stemCodecProbe(ctx, cfg, path)
	}
	options["format"] = services.ResolveStemFormat(name, mime, codec)
}

// stemCodecProbe returns the first audio stream's codec ("" when unknown). A
// variable so tests never shell out to ffprobe.
var stemCodecProbe = func(ctx context.Context, cfg *config.Config, path string) string {
	timeout := time.Duration(0)
	if cfg != nil {
		timeout = cfg.CommandTimeout
	}
	report, err := validation.Probe(ctx, "ffprobe", path, timeout)
	if err != nil || report == nil {
		return ""
	}
	return report.AudioCodec
}

// shouldEnqueueAnalysis reports whether an upload also gets the background
// "product intelligence" analysis (analysis_queue.go). Transcription and the
// specialized tools never did.
//
// AI-tool jobs get it again (MM94, reversing the 2026-11-02 stopgap 81258aa):
// every AI tool and every Ollama call now takes a GPU slot from the shared
// scheduler, and the analysis runs at background priority, so it can no longer
// fill the AI tool's card behind the scheduler's back. It is still enqueued
// only once the AI job has COMPLETED (analysisAfterJob), never alongside it;
// see analysisTiming.
func shouldEnqueueAnalysis(job *models.ConversionJob) bool {
	if isTranscribeMode(job) || specializedMode(job) != "" {
		return false
	}
	return true
}

// analysisTiming is when an upload's analysis is enqueued.
type analysisTiming int

const (
	analysisNone     analysisTiming = iota
	analysisAtUpload                // plain conversion: at upload, background priority
	analysisAfterJob                // AI-tool job: after the job completes
)

// analysisTimingFor decides whether and when an upload is analysed.
func analysisTimingFor(job *models.ConversionJob) analysisTiming {
	if !shouldEnqueueAnalysis(job) {
		return analysisNone
	}
	if _, ok := aiOperation(job); ok {
		return analysisAfterJob
	}
	return analysisAtUpload
}

// enqueue hands one analysis to the background queue.
func (h *ConversionHandler) enqueue(aj services.AnalysisJob) {
	if h.enqueueAnalysis != nil {
		h.enqueueAnalysis(aj)
		return
	}
	if h.analysisJobs != nil {
		h.analysisJobs.Enqueue(aj)
	}
}

// pendingAnalysis is an analysis that waits for its job to complete.
type pendingAnalysis struct {
	job services.AnalysisJob
}

// planAnalysis enqueues the upload's analysis now (plain conversion) or
// returns it for processConversion to enqueue on completion (AI-tool job).
func (h *ConversionHandler) planAnalysis(job *models.ConversionJob, aj services.AnalysisJob) *pendingAnalysis {
	switch analysisTimingFor(job) {
	case analysisAtUpload:
		h.enqueue(aj)
	case analysisAfterJob:
		return &pendingAnalysis{job: aj}
	}
	return nil
}

func aiOperation(job *models.ConversionJob) (string, bool) {
	ai, ok := job.Options["ai"].(map[string]interface{})
	if !ok {
		return "", false
	}
	enabled, _ := ai["enabled"].(bool)
	op, _ := ai["operation"].(string)
	op = strings.ToLower(strings.TrimSpace(op))
	if !enabled || op == "" || op == "none" {
		return "", false
	}
	return op, true
}

func (h *ConversionHandler) getOutputFilename(job *models.ConversionJob) string {
	if name, ok := photoJobResultName(job); ok {
		return name
	}
	name := strings.TrimSuffix(safeFilename(job.OriginalFile.Name), filepath.Ext(job.OriginalFile.Name))
	if name == "" {
		name = "converted"
	}
	if isVideoSummaryJob(job) {
		return name + "_summary.md"
	}
	if isTranscribeMode(job) {
		return fmt.Sprintf("%s_transcript%s", name, h.getOutputExtension(job))
	}
	if mode := specializedMode(job); mode != "" {
		suffix := map[string]string{
			services.SpecializedModeAudioWaveform:    "_waveform",
			services.SpecializedModeExtractAudio:     "_audio",
			services.SpecializedModeExtractVideoOnly: "_silent",
			services.SpecializedModeExtractFrames:    "_frames",
			services.SpecializedModeTrimVideo:        "_trimmed",
		}[mode]
		return fmt.Sprintf("%s%s%s", name, suffix, h.getOutputExtension(job))
	}
	if mode, _ := job.Options["mode"].(string); strings.EqualFold(strings.TrimSpace(mode), "caption_translator") {
		return fmt.Sprintf("%s_translated%s", name, h.getOutputExtension(job))
	}
	if mode, _ := job.Options["mode"].(string); strings.EqualFold(strings.TrimSpace(mode), "stitch_audio_to_video") {
		return fmt.Sprintf("%s_stitched%s", name, h.getOutputExtension(job))
	}
	if isImageRestoreMode(job) {
		return fmt.Sprintf("%s_restoration_results.tar.gz", name)
	}
	if isVoiceJob(job) {
		return fmt.Sprintf("%s_voice.mp3", name)
	}
	// MM201: the stems ZIP is <name>_stems.zip.
	if isStemSplitJob(job) {
		return fmt.Sprintf("%s_stems.zip", name)
	}
	if models.GetFileType(job.OriginalFile.Type) == models.FileTypeDocument {
		ext := h.getOutputExtension(job)
		if ext == ".zip" {
			return fmt.Sprintf("%s_pages.zip", name)
		}
		return fmt.Sprintf("%s_converted%s", name, ext)
	}
	return fmt.Sprintf("%s_converted%s", name, h.getOutputExtension(job))
}

func (h *ConversionHandler) outputPath(job *models.ConversionJob, outputDir string) string {
	// MM138: a Lab job's result is the model's one declared file.
	if name, ok := labResultFile(job); ok {
		return filepath.Join(outputDir, name)
	}
	// MM96: Aperture jobs (photo_export, stateless photo_heal) write their
	// result under the recorded ResultFileName ("<name> (retouched).<ext>",
	// "healed.png"), not converted<ext>.
	if name, ok := photoJobResultName(job); ok {
		return filepath.Join(outputDir, name)
	}
	// MM74: a video summary's downloadable result is summary.md.
	if isVideoSummaryJob(job) {
		return filepath.Join(outputDir, services.SummaryMarkdownFile)
	}
	if isTranscribeMode(job) {
		return filepath.Join(outputDir, "transcript"+h.getOutputExtension(job))
	}
	if mode := specializedMode(job); mode != "" {
		prefix := map[string]string{
			services.SpecializedModeAudioWaveform:    "waveform",
			services.SpecializedModeExtractAudio:     "audio",
			services.SpecializedModeExtractVideoOnly: "silent",
			services.SpecializedModeExtractFrames:    "frames",
			services.SpecializedModeTrimVideo:        "trimmed",
		}[mode]
		return filepath.Join(outputDir, prefix+h.getOutputExtension(job))
	}
	if mode, _ := job.Options["mode"].(string); strings.EqualFold(strings.TrimSpace(mode), "caption_translator") {
		return filepath.Join(outputDir, "translated"+h.getOutputExtension(job))
	}
	if mode, _ := job.Options["mode"].(string); strings.EqualFold(strings.TrimSpace(mode), "stitch_audio_to_video") {
		return filepath.Join(outputDir, "stitched"+h.getOutputExtension(job))
	}
	// AI Image Restoration packages a single results tarball that the
	// image-restore pipeline leaves in the job output dir; the shared
	// /api/download/:jobId endpoint serves it.
	if isImageRestoreMode(job) {
		return filepath.Join(outputDir, "image_restoration_results.tar.gz")
	}
	// Voice jobs (MM77) leave speech.wav + speech.mp3; the MP3 is the download.
	if isVoiceJob(job) {
		return filepath.Join(outputDir, services.VoiceResultMP3)
	}
	return filepath.Join(outputDir, "converted"+h.getOutputExtension(job))
}

// isVoiceJob reports whether a job is a voice_tts / voice_convert / voice_shift
// job (MM77).
func isVoiceJob(job *models.ConversionJob) bool {
	if job == nil || job.Options == nil {
		return false
	}
	mode, _ := job.Options["mode"].(string)
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case services.VoiceToolTTS, services.VoiceToolConvert, services.VoiceToolShift:
		return true
	}
	return false
}

// isVideoSummaryJob reports whether a job is an MM74 video summary.
func isVideoSummaryJob(job *models.ConversionJob) bool {
	return job != nil && strings.EqualFold(strings.TrimSpace(job.Mode), models.VideoSummaryMode)
}

// isImageRestoreMode reports whether a job is an AI Image Restoration job.
func isImageRestoreMode(job *models.ConversionJob) bool {
	if job == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(job.Mode), "image_restore") {
		return true
	}
	mode, _ := job.Options["mode"].(string)
	return strings.EqualFold(strings.TrimSpace(mode), "image_restore")
}

func parseOptions(optionsStr string) (map[string]interface{}, error) {
	options := map[string]interface{}{}
	if strings.TrimSpace(optionsStr) == "" {
		return options, nil
	}
	if err := json.Unmarshal([]byte(optionsStr), &options); err != nil {
		return nil, fmt.Errorf("invalid options format")
	}
	return options, nil
}

func safeFilename(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	name = strings.NewReplacer("/", "_", "\\", "_", "\x00", "", "\n", "_", "\r", "_").Replace(name)
	if name == "" || name == "." {
		return "upload"
	}
	return name
}

// DetectFaces runs the face-privacy script in --detect-only mode against the
// uploaded image, stores the resulting boxes in the in-memory session cache,
// and returns the session ID + normalized boxes to the UI. The uploaded bytes
// are removed before returning — we only keep the SHA256 hash + metadata so
// the eventual /api/upload job can validate the user didn't swap images.
func (h *ConversionHandler) DetectFaces(c *gin.Context) {
	if h.aiService == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "AI service is not enabled"})
		return
	}
	if h.faceDetectionStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Face detection store is not configured"})
		return
	}

	file, fileHeader, err := h.multipartFile(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	defer file.Close()

	tempPath := filepath.Join(h.cfg.TempDir, fmt.Sprintf("detect_faces_%d_%s", time.Now().UnixNano(), safeFilename(fileHeader.Filename)))
	if err := h.saveUploadedFile(file, tempPath); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save temporary file"})
		return
	}
	defer func() { _ = os.Remove(tempPath) }()

	ctx, cancel := context.WithTimeout(c.Request.Context(), h.cfg.CommandTimeout)
	defer cancel()

	fileType, _ := h.inspector.DetectFile(ctx, tempPath, fileHeader.GetHeader("Content-Type"))
	if fileType != models.FileTypeImage {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Face detection only supports image files"})
		return
	}

	sha, err := hashFile(tempPath)
	if err != nil {
		log.Printf("face detect hash failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to hash uploaded image"})
		return
	}

	resp, err := h.aiService.DetectFaces(ctx, tempPath, gpuPriorityFor(c))
	if err != nil {
		log.Printf("face detect failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Face detection failed"})
		return
	}

	session := h.faceDetectionStore.NewSession()
	session.ImageSHA256 = sha
	session.OriginalFileName = fileHeader.Filename
	session.ImageWidth = resp.ImageWidth
	session.ImageHeight = resp.ImageHeight
	session.Faces = resp.Faces
	h.faceDetectionStore.Store(session)

	resp.FaceDetectionSessionID = session.ID
	resp.ExpiresAt = session.ExpiresAt
	c.JSON(http.StatusOK, resp)
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// photoJobResultName returns the on-disk result name of an Aperture job
// (MM96): the photo handler records it as ResultFileName before the worker
// writes the file. Only a single safe path segment is honoured.
func photoJobResultName(job *models.ConversionJob) (string, bool) {
	if job == nil || job.Options == nil {
		return "", false
	}
	tool, _ := job.Options["tool"].(string)
	if tool != PhotoToolExport && tool != PhotoToolHeal {
		return "", false
	}
	name := job.ResultFileName
	if name == "" || name != filepath.Base(name) || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return "", false
	}
	return name, true
}
