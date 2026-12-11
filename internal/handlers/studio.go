package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrrobotisreal/media_manipulator_api/internal/analyticsemit"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/retention"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// StudioHandler owns the Content Studio endpoints (/api/studio/*). It embeds
// the same shared dependencies ConversionHandler uses — jobManager + cfg +
// inspector + s3 — plus a Postgres-backed repository (projects/assets) and the
// ingest/export services. We keep it separate from ConversionHandler so the
// editor's DB-backed surface doesn't bleed into the file-conversion handler.
type StudioHandler struct {
	jobManager    *services.JobManager
	cfg           *config.Config
	inspector     *services.MediaInspector
	s3Client      *s3.Client
	s3Presign     *s3.PresignClient
	repo          *services.StudioRepository
	ingest        *services.StudioIngestService
	export        *services.StudioExportService
	ai            *services.AIService
	transcription *services.TranscriptionService
	// peaksMu dedupes on-demand waveform backfill per asset id so concurrent
	// /peaks requests don't decode the same source twice.
	peaksMu sync.Map
	// MM24 deletion (SetDeletion).
	expirer      Expirer
	projectStore ProjectDeleteStore
	onDelete     func(scope string)
	// MM71: proxy rebuilds in flight, one per asset.
	rebuilds proxyRebuildRegistry
	// MM118: the tier registry for the output plan gate's `required` and the
	// export-options route (SetTierRegistry). nil = the table's default ladder.
	tierRegistry *tiers.Registry
	// MM122: saved caption looks (SetCaptionLookStore); nil = 503.
	captionLooks CaptionLookStore
}

// SetTierRegistry attaches the tier registry (MM118 output gating).
func (h *StudioHandler) SetTierRegistry(r *tiers.Registry) { h.tierRegistry = r }

// NewStudioHandler mirrors NewConversionHandler's construction: it derives the
// presign client + the studio sub-services from the shared deps so callers only
// pass the base client + pool.
func NewStudioHandler(jobManager *services.JobManager, cfg *config.Config, inspector *services.MediaInspector, s3Client *s3.Client, pool *pgxpool.Pool, transcription *services.TranscriptionService) *StudioHandler {
	var presign *s3.PresignClient
	if s3Client != nil {
		presign = s3.NewPresignClient(s3Client)
	}
	ai := services.NewAIService(cfg)
	ai.SetJobManager(jobManager)
	return &StudioHandler{
		jobManager:    jobManager,
		cfg:           cfg,
		inspector:     inspector,
		s3Client:      s3Client,
		s3Presign:     presign,
		repo:          services.NewStudioRepository(pool),
		ingest:        services.NewStudioIngestService(cfg, jobManager, s3Client),
		export:        services.NewStudioExportService(cfg, jobManager),
		ai:            ai,
		transcription: transcription,
	}
}

// RegisterStudioRoutes wires the Content Studio endpoints under /api/studio.
// Ingest + export run through the existing JobManager so /api/job/:jobId and
// /api/download/:jobId remain the single source of truth for progress + result.
func RegisterStudioRoutes(r gin.IRouter, h *StudioHandler) {
	studio := r.Group("/studio")
	// Projects (Postgres-backed, keyed by X-MM-Session-ID).
	studio.POST("/projects", h.CreateProject)
	studio.GET("/projects", h.ListProjects)
	studio.GET("/projects/:id", h.GetProject)
	studio.PUT("/projects/:id", h.SaveProject)
	studio.DELETE("/projects/:id", h.DeleteProject)
	studio.GET("/projects/:id/assets", h.ListAssets)
	// Version history (part 09): checkpoints + restore. Restore checkpoints
	// the current state first, so it is always reversible.
	studio.GET("/projects/:id/versions", h.ListStudioVersions)
	studio.POST("/projects/:id/versions", h.CreateStudioVersion)
	studio.POST("/projects/:id/versions/:versionId/restore", h.RestoreStudioVersion)
	// Source media ingest (presign -> PUT to S3 -> complete -> proxy/filmstrip job).
	studio.POST("/assets/presign", h.PresignAsset)
	studio.POST("/assets/complete", h.CompleteAsset)
	// AI-derived audio assets (clean voice / split vocals|music) → new asset.
	studio.POST("/assets/:id/derive", h.DeriveAsset)
	// Reversed preview proxy (part 17): pure ffmpeg, built in place on the
	// asset. A sibling of /derive so it rides the transcode rate bucket, not
	// the AI one.
	studio.POST("/assets/:id/reverse-proxy", h.ReverseProxy)
	// MM71: rebuild an existing video proxy with the current (1 s keyframe)
	// encode, onto a new key. Same transcode rate bucket as reverse-proxy.
	studio.POST("/assets/:id/rebuild-proxy", h.RebuildProxy)
	// Bin organization (rename/folder/label) and delete. Usage protection is the
	// client's job; see studio_assets_manage.go.
	studio.PATCH("/assets/:id", h.PatchAsset)
	studio.DELETE("/assets/:id", h.DeleteAsset)
	// Serve the preview proxy + filmstrip to the browser. Passthrough (not
	// presigned) so the <video> element gets reliable Range support + the API's
	// CORS headers (needed for crossorigin="anonymous" Web Audio in Phase 3),
	// with no mid-session URL expiry.
	studio.GET("/assets/:id/proxy", h.ServeProxy)
	studio.GET("/assets/:id/sprite", h.ServeSprite)
	studio.GET("/assets/:id/proxy-reversed", h.ServeProxyReversed)
	// Audio waveform peaks JSON (generated at ingest or backfilled on demand).
	studio.GET("/assets/:id/peaks", h.ServePeaks)
	// Raw original passthrough (used to fetch .cube LUT assets for the compositor).
	studio.GET("/assets/:id/file", h.ServeFile)
	// Export the EDL via NVENC on the dedicated GPU (MM118: MP4, MOV, MKV,
	// MP3 or WAV from the output table; GET /export-options describes it).
	studio.GET("/export-options", h.ExportOptions)
	// MM122: saved caption looks on the account (studio_caption_looks.go).
	studio.GET("/caption-looks", h.ListCaptionLooks)
	studio.POST("/caption-looks", h.CreateCaptionLook)
	studio.GET("/caption-looks/:id", h.GetCaptionLook)
	studio.PUT("/caption-looks/:id", h.SaveCaptionLook)
	studio.DELETE("/caption-looks/:id", h.DeleteCaptionLook)
	studio.POST("/projects/:id/export", h.ExportProject)
	// Export depth (part 20): persistent history, render-again with the stored
	// options, and a synchronous single-frame PNG.
	studio.GET("/projects/:id/exports", h.ListStudioExports)
	studio.POST("/projects/:id/exports/:exportId/again", h.RenderExportAgain)
	studio.POST("/projects/:id/frame", h.ExportFrame)
	// Auto-captions: transcribe the timeline-aligned audio mix with whisper.
	studio.POST("/projects/:id/captions/generate", h.GenerateCaptions)
}

func (h *StudioHandler) dbReady(c *gin.Context) bool {
	if h.repo == nil || !h.repo.Enabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Content Studio requires a database, which is currently unavailable"})
		return false
	}
	return true
}

func (h *StudioHandler) sessionID(c *gin.Context) string {
	return sanitizeS3PathSegment(firstNonEmpty(c.GetHeader("X-MM-Session-ID"), uuid.NewString()))
}

// owner is who this request may act as.
//
// FIX B13: the client-supplied X-MM-Session-ID used to be the ONLY scope on a
// project, and the read/write endpoints did not even check that. A signed-in
// caller is now identified by their mm_users id, which no client can forge;
// signed-out callers keep the session scope so the anonymous editor still
// works, and their rows are claimed by the account on first sign-in.
func (h *StudioHandler) owner(c *gin.Context) services.StudioOwner {
	out := services.StudioOwner{SessionID: h.sessionID(c)}
	if res, ok := middleware.ResolveTier(c); ok && res.User != nil {
		out.UserID = res.User.ID
	}
	return out
}

// ExportHeightLookup returns the output height a Studio export request would
// render, for ExportHeightGate. ok=false (no DB, unknown project, not the
// caller's) leaves the decision to the handler, which 404s as usual.
//
// The height is the PERSISTED project's, unless the request picks a resolution
// rung (part 20), in which case that rung is what gets rendered and what the
// tier cap applies to. Audio formats render no video, so they are never
// refused. A render-again request takes its options from the stored export row.
func (h *StudioHandler) ExportHeightLookup(c *gin.Context) (int, bool) {
	facts, ok := h.ExportFactsLookup(c)
	return facts.Height, ok
}

// ExportFactsLookup is ExportHeightLookup plus the request's resolved output
// (MM118), for StudioExportGate. A render-again request takes both from the
// stored export row (its output parts as explicit fields).
func (h *StudioHandler) ExportFactsLookup(c *gin.Context) (StudioExportFacts, bool) {
	if h == nil || h.repo == nil || !h.repo.Enabled() {
		return StudioExportFacts{}, false
	}
	projectID := strings.TrimSpace(c.Param("id"))
	if projectID == "" {
		return StudioExportFacts{}, false
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	if ok, err := h.repo.OwnsProject(ctx, projectID, h.owner(c)); err != nil || !ok {
		return StudioExportFacts{}, false
	}
	project, err := h.repo.GetProject(ctx, projectID)
	if err != nil || project == nil {
		return StudioExportFacts{}, false
	}
	var req models.StudioExportRequest
	if exportID := strings.TrimSpace(c.Param("exportId")); exportID != "" {
		stored, err := h.repo.GetExport(ctx, projectID, exportID)
		if err != nil {
			return StudioExportFacts{}, false
		}
		req = storedExportRequest(stored)
	} else {
		req = peekExportRequest(c)
	}
	facts := StudioExportFacts{Height: effectiveExportHeight(req, project.Height)}
	facts.Output, facts.OutputOK = resolveOutputOK(req)
	facts.CaptionsMode = req.CaptionsMode
	return facts, true
}

func resolveOutputOK(req models.StudioExportRequest) (services.StudioOutput, bool) {
	out, err := services.ResolveStudioOutput(exportOutputRequest(req))
	return out, err == nil
}

// requireProjectAccess is the gate on every project-scoped endpoint. It answers
// 404 rather than 403 on a miss: telling a stranger that a project id exists
// but is not theirs is a disclosure in itself.
//
// Fails CLOSED. If the ownership check itself errors the request is refused —
// the opposite posture from the quota middleware, because here the failure mode
// is handing someone else's editor document over, not blocking a conversion.
func (h *StudioHandler) requireProjectAccess(c *gin.Context, projectID string) bool {
	if projectID == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "Project not found"})
		return false
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	ok, err := h.repo.OwnsProject(ctx, projectID, h.owner(c))
	if err != nil {
		log.Printf("studio: ownership check failed for project %s: %v", projectID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to open project"})
		return false
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "Project not found"})
		return false
	}
	return true
}

// ----------------------------------------------------------------------- //
// PROJECTS
// ----------------------------------------------------------------------- //

func (h *StudioHandler) CreateProject(c *gin.Context) {
	if !h.dbReady(c) {
		return
	}
	var req models.StudioCreateProjectRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	clampCreateProject(&req)

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	owner := h.owner(c)
	// Saved-project cap, per the tier matrix. Only counted for signed-in
	// callers: an anonymous visitor's single local project is not an account
	// entitlement, and counting hashed sessions would punish a shared browser.
	if owner.UserID != "" {
		if res, ok := middleware.ResolveTier(c); ok && res.Limits.StudioProjects >= 0 {
			count, countErr := h.repo.CountProjectsForUser(ctx, owner.UserID)
			if countErr != nil {
				// Fail open on the CAP only — a broken count must not stop
				// someone starting an edit. Ownership still fails closed.
				log.Printf("studio: project count failed, allowing create: %v", countErr)
			} else if count >= res.Limits.StudioProjects {
				c.JSON(http.StatusForbidden, gin.H{
					"error":       "project_limit_reached",
					"message":     "You have reached the saved-project limit for your plan.",
					"limit":       res.Limits.StudioProjects,
					"used":        count,
					"upgradePath": "premium",
				})
				return
			}
		}
	}

	project, err := h.repo.CreateProject(ctx, owner, req)
	if err != nil {
		log.Printf("studio: create project failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create project"})
		return
	}
	h.registerRow(c, retention.KindStudioProject, project.ID, project.ID, 0)
	c.JSON(http.StatusCreated, project)
}

func (h *StudioHandler) ListProjects(c *gin.Context) {
	if !h.dbReady(c) {
		return
	}
	owner := h.owner(c)
	// A caller with neither an account nor a session has nothing to list. Do
	// not fall back to the generated session id from h.sessionID — that would
	// be a fresh uuid and could never match a row anyway.
	if owner.UserID == "" && strings.TrimSpace(c.GetHeader("X-MM-Session-ID")) == "" {
		c.JSON(http.StatusOK, gin.H{"projects": []models.StudioProject{}})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	projects, err := h.repo.ListRecentProjects(ctx, owner, 25)
	if err != nil {
		log.Printf("studio: list projects failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list projects"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"projects": projects})
}

func (h *StudioHandler) GetProject(c *gin.Context) {
	if !h.dbReady(c) {
		return
	}
	if !h.requireProjectAccess(c, strings.TrimSpace(c.Param("id"))) {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	project, err := h.repo.GetProject(ctx, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Project not found"})
		return
	}
	c.JSON(http.StatusOK, project)
}

func (h *StudioHandler) SaveProject(c *gin.Context) {
	if !h.dbReady(c) {
		return
	}
	var req models.StudioSaveProjectRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	clampSaveProject(&req)

	if !h.requireProjectAccess(c, strings.TrimSpace(c.Param("id"))) {
		return
	}
	applyAnonCaptionAllowlist(c, req.CaptionStyle)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	// Image clips carry no speed/reverse/freeze (Go is authoritative; the UI
	// mirrors it). A failed asset lookup must not block the save.
	if assets, aerr := h.repo.ListAssets(ctx, strings.TrimSpace(c.Param("id"))); aerr != nil {
		log.Printf("studio: save project: list assets failed (image sanitize skipped): %v", aerr)
	} else {
		byID := make(map[string]*models.StudioAsset, len(assets))
		for _, a := range assets {
			byID[a.ID] = a
		}
		req.Tracks = models.SanitizeTracksForAssets(req.Tracks, studioAssetKinds(byID))
	}
	project, err := h.repo.SaveProject(ctx, strings.TrimSpace(c.Param("id")), req)
	if err != nil {
		if err == services.ErrStudioNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "Project not found"})
			return
		}
		var conflict *services.StudioRevisionConflictError
		if errors.As(err, &conflict) {
			// Stale expectedRevision: another tab/device saved first. The
			// client resolves via its conflict dialog — "take over" is just a
			// re-send with expectedRevision = currentRevision (no force flag).
			c.JSON(http.StatusConflict, studioRevisionConflictBody(conflict))
			return
		}
		log.Printf("studio: save project failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save project"})
		return
	}
	c.JSON(http.StatusOK, project)
}

// studioRevisionConflictBody is the 409 payload for a stale save. Mirrored by
// the client's save-state machine (lib/studio/saveState.ts) — keep the keys
// stable.
func studioRevisionConflictBody(e *services.StudioRevisionConflictError) gin.H {
	return gin.H{
		"error":           "revision_conflict",
		"currentRevision": e.CurrentRevision,
		"updatedAt":       e.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// studioAssetKinds maps asset id -> media kind for SanitizeTracksForAssets.
func studioAssetKinds(assets map[string]*models.StudioAsset) map[string]models.StudioMediaKind {
	out := make(map[string]models.StudioMediaKind, len(assets))
	for id, a := range assets {
		if a != nil {
			out[id] = a.MediaKind
		}
	}
	return out
}

func (h *StudioHandler) ListAssets(c *gin.Context) {
	if !h.dbReady(c) {
		return
	}
	if !h.requireProjectAccess(c, strings.TrimSpace(c.Param("id"))) {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	assets, err := h.repo.ListAssets(ctx, strings.TrimSpace(c.Param("id")))
	if err != nil {
		log.Printf("studio: list assets failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list assets"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"assets": assets})
}

// ----------------------------------------------------------------------- //
// ASSET INGEST
// ----------------------------------------------------------------------- //

func (h *StudioHandler) PresignAsset(c *gin.Context) {
	if h.s3Presign == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "S3 uploads are not configured"})
		return
	}
	var req models.StudioAssetPresignRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	fileName := safeFilename(req.FileName)
	ext := sanitizeExtension(filepath.Ext(fileName))
	if ext == "" || !isSupportedStudioExtension(ext) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Unsupported file extension"})
		return
	}
	if req.FileSizeBytes <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "fileSizeBytes must be greater than 0"})
		return
	}
	contentType := normalizeUploadContentType(req.ContentType, ext)
	if isStudioImageExtension(ext) {
		// Browsers often send HEIC/AVIF/SVG as octet-stream or empty.
		if lc := strings.ToLower(strings.TrimSpace(contentType)); lc == "" || lc == "application/octet-stream" {
			contentType = studioImageMIMEForExt(ext)
		}
	}
	if ext == "cube" {
		// LUT asset: small, non-AV content type.
		if req.FileSizeBytes > studioMaxLUTBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "LUT file exceeds 8MB"})
			return
		}
		contentType = "application/octet-stream"
	} else {
		if req.FileSizeBytes > h.cfg.MaxVideoUpload {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "File exceeds maximum upload size"})
			return
		}
		lower := strings.ToLower(contentType)
		isImage := strings.HasPrefix(lower, "image/")
		if isStudioImageExtension(ext) {
			// Image extensions only accept image/* (no video/audio smuggling).
			if !isImage {
				c.JSON(http.StatusBadRequest, gin.H{"error": "contentType must be a video, audio, or image MIME type"})
				return
			}
		} else if !strings.HasPrefix(lower, "video/") && !strings.HasPrefix(lower, "audio/") {
			c.JSON(http.StatusBadRequest, gin.H{"error": "contentType must be a video, audio, or image MIME type"})
			return
		}
	}

	sessionID := h.sessionID(c)
	key := fmt.Sprintf("%s/%s/%s/%s.%s", h.studioPrefix(), time.Now().UTC().Format("20060102"), sessionID, uuid.NewString(), ext)
	expiresAt := time.Now().UTC().Add(h.cfg.S3PresignTTL)

	presignCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	result, err := h.s3Presign.PresignPutObject(presignCtx, &s3.PutObjectInput{
		Bucket:      aws.String(h.cfg.S3Bucket),
		Key:         aws.String(key),
		ContentType: aws.String(contentType),
	}, func(o *s3.PresignOptions) { o.Expires = h.cfg.S3PresignTTL })
	if err == nil {
		// Ledger: the browser is about to PUT this key. Register it now (size
		// unknown, fixed up by CompleteAsset); an abandoned upload is then still
		// reaped on schedule instead of living until the S3 lifecycle backstop.
		h.registerKey(c, sessionID, key, "", "", req.FileSizeBytes)
	}
	if err != nil {
		log.Printf("studio: failed to presign asset upload: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create upload URL"})
		return
	}
	c.JSON(http.StatusCreated, models.StudioAssetPresignResponse{
		UploadURL: result.URL,
		S3Key:     key,
		Bucket:    h.cfg.S3Bucket,
		ExpiresAt: expiresAt.Format(time.RFC3339),
	})
}

func (h *StudioHandler) CompleteAsset(c *gin.Context) {
	if h.s3Client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "S3 uploads are not configured"})
		return
	}
	if !h.dbReady(c) {
		return
	}
	var req models.StudioAssetCompleteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	projectID := strings.TrimSpace(req.ProjectID)
	if projectID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "projectId is required"})
		return
	}
	key := h.sanitizeStudioKey(req.S3Key)
	if key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid s3Key"})
		return
	}

	// The project id comes from the request body here, so it is exactly as
	// untrusted as a path parameter and gets the same gate.
	if !h.requireProjectAccess(c, projectID) {
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), h.cfg.CommandTimeout)
	defer cancel()

	if _, err := h.repo.GetProject(ctx, projectID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Project not found"})
		return
	}

	head, err := h.s3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(h.cfg.S3Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		log.Printf("studio: failed to verify uploaded asset %s: %v", key, err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Uploaded file was not found"})
		return
	}
	objectSize := aws.ToInt64(head.ContentLength)
	if objectSize <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Uploaded file is empty"})
		return
	}
	if objectSize > h.cfg.MaxVideoUpload {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "File exceeds maximum upload size"})
		return
	}

	contentType := firstNonEmpty(aws.ToString(head.ContentType), req.ContentType, "application/octet-stream")
	fileName := safeFilename(req.FileName)
	if fileName == "" || fileName == "upload" {
		fileName = "media_" + filepath.Base(key)
	}

	// LUT (.cube) assets skip probe + ingest entirely: stored raw, served via
	// /file, applied by the lut effect. Return an already-completed job so the
	// media bin flips it to "ready" immediately.
	if sanitizeExtension(filepath.Ext(key)) == "cube" {
		asset := &models.StudioAsset{
			ProjectID:        projectID,
			OriginalFileName: fileName,
			S3KeyOriginal:    key,
			MediaKind:        models.StudioMediaKindLUT,
			DurationSeconds:  0,
			HasAudio:         false,
			ProbeJSON:        map[string]any{},
		}
		created, err := h.repo.CreateAsset(ctx, asset)
		if err != nil {
			log.Printf("studio: create LUT asset failed: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to record asset"})
			return
		}
		h.registerKey(c, "", key, "", projectID, objectSize)
		h.registerRow(c, retention.KindStudioAsset, created.ID, projectID, objectSize)
		job := h.jobManager.CreateJob(
			models.OriginalFileInfo{Name: fileName, Size: objectSize, Type: "application/octet-stream"},
			map[string]interface{}{"mode": "studio_lut"},
		)
		_ = h.jobManager.UpdateJobResult(job.ID, "/api/studio/assets/"+created.ID+"/file")
		_ = h.jobManager.UpdateJobStatus(job.ID, models.StatusCompleted)
		c.JSON(http.StatusOK, models.StudioAssetCompleteResponse{Asset: created, JobID: job.ID})
		return
	}

	// Stage the original under the ingest job's upload dir so the background
	// job can read it. (Cleanup worker reaps it later; export re-downloads from
	// S3, so the local copy is disposable.)
	originalFile := models.OriginalFileInfo{Name: fileName, Size: objectSize, Type: contentType}
	job := h.jobManager.CreateJob(originalFile, map[string]interface{}{"mode": "studio_ingest"})
	_ = h.jobManager.SetMode(job.ID, "studio_ingest")

	jobUploadDir := filepath.Join(h.cfg.UploadDir, job.ID)
	if err := os.MkdirAll(jobUploadDir, 0o755); err != nil {
		h.jobManager.UpdateJobError(job.ID, "Failed to create upload directory")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to prepare upload"})
		return
	}
	registerJobDirs(c, job.ID, true, false) // the ingest job's staged original
	uploadPath := filepath.Join(jobUploadDir, "original_"+fileName)
	if err := h.downloadS3Object(ctx, key, uploadPath); err != nil {
		log.Printf("studio: failed to download uploaded asset %s: %v", key, err)
		h.jobManager.UpdateJobError(job.ID, "Failed to download uploaded file")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to download uploaded file"})
		return
	}

	fileType, _ := h.inspector.DetectFile(ctx, uploadPath, contentType)
	kind, supported := studioKindForFileType(fileType)
	if !supported {
		h.jobManager.UpdateJobError(job.ID, "Unsupported media type")
		c.JSON(http.StatusBadRequest, gin.H{"error": "Uploaded object is not a supported video, audio, or image file"})
		return
	}

	var asset *models.StudioAsset
	var totalSeconds float64
	if kind == models.StudioMediaKindImage {
		doc := inspectMetadata(ctx, uploadPath, string(models.FileTypeImage))
		details := studioImageDetails(doc)
		iw, ih, _ := studioImageDimensions(details)
		if iw <= 0 || ih <= 0 {
			log.Printf("studio: image probe failed for %s: %v", key, doc.Warnings)
			h.jobManager.UpdateJobError(job.ID, "Uploaded image could not be read")
			c.JSON(http.StatusBadRequest, gin.H{"error": "Uploaded image could not be read"})
			return
		}
		if int64(iw)*int64(ih) > studioMaxImagePixels {
			h.jobManager.UpdateJobError(job.ID, "Image dimensions are too large")
			c.JSON(http.StatusBadRequest, gin.H{"error": "Image dimensions are too large"})
			return
		}
		asset = &models.StudioAsset{
			ProjectID:        projectID,
			OriginalFileName: fileName,
			S3KeyOriginal:    key,
			MediaKind:        kind,
			DurationSeconds:  0,
			HasAudio:         false,
			ProbeJSON:        details,
			Width:            &iw,
			Height:           &ih,
		}
	} else {
		probe, probeErr := services.ProbeVideoReport(ctx, uploadPath)
		if probeErr != nil || probe == nil {
			log.Printf("studio: probe failed for %s: %v", key, probeErr)
			probe = &models.VideoProbeResponse{}
		}
		totalSeconds = probe.DurationSeconds
		// Voiceover (MediaRecorder) uploads are audio-only WebM/Opus, which
		// content sniffing reports as video/webm. Trust the probe: no video
		// stream means an audio asset (no video proxy, no filmstrip).
		kind = studioEffectiveKind(kind, probe)

		asset = &models.StudioAsset{
			ProjectID:        projectID,
			OriginalFileName: fileName,
			S3KeyOriginal:    key,
			MediaKind:        kind,
			DurationSeconds:  probe.DurationSeconds,
			VideoCodec:       probe.VideoCodec,
			AudioCodec:       probe.AudioCodec,
			HasAudio:         probe.HasAudio,
			ProbeJSON:        probe,
		}
		if probe.Width > 0 {
			w := probe.Width
			asset.Width = &w
		}
		if probe.Height > 0 {
			hh := probe.Height
			asset.Height = &hh
		}
		if probe.FPS > 0 {
			f := probe.FPS
			asset.FPS = &f
		}
		if sr, ch := studioAudioParams(probe); sr > 0 || ch > 0 {
			if sr > 0 {
				asset.SampleRate = &sr
			}
			if ch > 0 {
				asset.Channels = &ch
			}
		}
	}

	created, err := h.repo.CreateAsset(ctx, asset)
	if err != nil {
		log.Printf("studio: create asset failed: %v", err)
		h.jobManager.UpdateJobError(job.ID, "Failed to record asset")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to record asset"})
		return
	}

	h.registerKey(c, "", key, "", projectID, objectSize)
	h.registerRow(c, retention.KindStudioAsset, created.ID, projectID, objectSize)

	go h.runIngestJob(retentionScopeFor(c, job.ID, projectID), job.ID, created, key, kind, uploadPath, totalSeconds)

	c.JSON(http.StatusOK, models.StudioAssetCompleteResponse{Asset: created, JobID: job.ID})
}

// studioEffectiveKind corrects a sniffed "video" kind for containers that hold
// only audio (audio-only WebM/MP4 from MediaRecorder). Anything with a video
// stream, or a probe that found no audio, keeps the sniffed kind.
func studioEffectiveKind(kind models.StudioMediaKind, probe *models.VideoProbeResponse) models.StudioMediaKind {
	if kind != models.StudioMediaKindVideo || probe == nil {
		return kind
	}
	if probe.HasAudio && probe.VideoCodec == "" && probe.Width == 0 && probe.Height == 0 {
		return models.StudioMediaKindAudio
	}
	return kind
}

func (h *StudioHandler) runIngestJob(scope retention.Scope, jobID string, asset *models.StudioAsset, originalKey string, kind models.StudioMediaKind, inputPath string, totalSeconds float64) {
	if err := h.jobManager.UpdateJobStatus(jobID, models.StatusProcessing); err != nil {
		log.Printf("studio ingest: failed to mark job %s processing: %v", jobID, err)
		return
	}
	ctx, cancel := context.WithTimeout(retention.WithScope(context.Background(), scope), h.cfg.CommandTimeout)
	defer cancel()

	res, err := h.ingest.Generate(ctx, jobID, originalKey, asset.ID, kind, asset.HasAudio, inputPath, totalSeconds)
	if err != nil {
		log.Printf("studio ingest: job %s failed: %v", jobID, err)
		_ = h.jobManager.UpdateJobError(jobID, err.Error())
		return
	}
	if err := h.repo.SetAssetDerived(ctx, asset.ID, res.ProxyKey, res.SpriteKey); err != nil {
		log.Printf("studio ingest: failed to persist derivatives for asset %s: %v", asset.ID, err)
		_ = h.jobManager.UpdateJobError(jobID, "Failed to record proxy")
		return
	}
	if res.PeaksKey != "" {
		if err := h.repo.SetAssetPeaks(ctx, asset.ID, res.PeaksKey); err != nil {
			// Non-fatal: the /peaks route backfills on first request.
			log.Printf("studio ingest: failed to persist peaks for asset %s: %v", asset.ID, err)
		}
	}
	_ = h.jobManager.UpdateJobResult(jobID, "/api/studio/assets/"+asset.ID+"/proxy")
	if err := h.jobManager.UpdateJobStatus(jobID, models.StatusCompleted); err != nil {
		log.Printf("studio ingest: failed to mark job %s completed: %v", jobID, err)
	}
}

// ----------------------------------------------------------------------- //
// AI-DERIVED AUDIO (clean voice / split vocals|music)
// ----------------------------------------------------------------------- //

// DeriveAsset creates a new audio asset from an AI transform of an existing
// audio-bearing one (DeepFilterNet voice cleanup or Demucs stem split). The new
// asset is created immediately (status processing) and ingested in the
// background; the response mirrors CompleteAsset ({asset, jobId}).
func (h *StudioHandler) DeriveAsset(c *gin.Context) {
	if h.s3Client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "S3 is not configured"})
		return
	}
	if !h.dbReady(c) {
		return
	}
	var req models.StudioAssetDeriveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	op := strings.TrimSpace(req.Operation)
	if !slices.Contains(models.StudioDeriveOperations, op) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Unsupported operation"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	src, err := h.repo.GetAsset(ctx, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Asset not found"})
		return
	}
	// Derive spends GPU time and writes a new asset into someone's project, so
	// it is gated on that project. Checked via the asset's own projectId rather
	// than a client-supplied one.
	if !h.requireProjectAccess(c, src.ProjectID) {
		return
	}
	if !src.HasAudio {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Asset has no audio to process"})
		return
	}

	sessionID := h.sessionID(c)
	derivedKey := fmt.Sprintf("%s/%s/%s/%s.wav", h.studioPrefix(), time.Now().UTC().Format("20060102"), sessionID, uuid.NewString())
	asset := &models.StudioAsset{
		ProjectID:        src.ProjectID,
		OriginalFileName: deriveAssetName(src.OriginalFileName, op),
		S3KeyOriginal:    derivedKey,
		MediaKind:        models.StudioMediaKindAudio,
		DurationSeconds:  src.DurationSeconds, // DeepFilter/Demucs preserve length
		HasAudio:         true,
		ProbeJSON:        map[string]any{},
	}
	created, err := h.repo.CreateAsset(ctx, asset)
	if err != nil {
		log.Printf("studio derive: create asset failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to record asset"})
		return
	}

	job := h.jobManager.CreateJob(
		models.OriginalFileInfo{Name: asset.OriginalFileName, Size: 0, Type: "audio/wav"},
		map[string]interface{}{"mode": "studio_derive"},
	)
	_ = h.jobManager.SetMode(job.ID, "studio_derive")
	recordJobCreated(c, h.jobManager, job, services.JobFacts{
		Tool:         "studio_derive",
		Mode:         "studio_derive",
		MediaKind:    string(models.FileTypeAudio),
		SourceFormat: formatOf(asset.OriginalFileName),
		TargetFormat: "wav",
	})

	registerJobDirs(c, job.ID, true, false) // derive work dir lives under uploads/<jobId>/
	h.registerKey(c, sessionID, derivedKey, "", src.ProjectID, 0)
	h.registerRow(c, retention.KindStudioAsset, created.ID, src.ProjectID, 0)
	go h.runDeriveJob(retentionScopeFor(c, job.ID, src.ProjectID), job.ID, created, src.S3KeyOriginal, derivedKey, op)
	c.JSON(http.StatusOK, models.StudioAssetCompleteResponse{Asset: created, JobID: job.ID})
}

func (h *StudioHandler) runDeriveJob(scope retention.Scope, jobID string, asset *models.StudioAsset, srcKey, derivedKey, op string) {
	runDerive(scope, h.jobManager, h.deriveSteps(), h.cfg.UploadDir, h.cfg.CommandTimeout, jobID, asset, srcKey, derivedKey, op)
}

// deriveSteps is the I/O of runDerive, injectable so every failure path is
// testable without S3, the GPU or Postgres.
type deriveSteps struct {
	// download fetches the source asset's original to path.
	download func(ctx context.Context, key, path string) error
	// transform runs the AI step for op (DeepFilterNet or Demucs).
	transform func(ctx context.Context, jobID, op, inPath, outPath string) error
	// audio stores the result as the derived asset (ingestStudioAudio).
	audio studioAudioSteps
	// remove deletes the derived asset after a failure (MM227).
	remove func(assetID string)
}

func (h *StudioHandler) deriveSteps() deriveSteps {
	return deriveSteps{
		download:  h.downloadS3Object,
		transform: h.deriveTransform,
		audio:     h.studioAudioSteps(),
		remove:    h.removeFailedDerive,
	}
}

// deriveTransform runs the AI step of a derive operation.
func (h *StudioHandler) deriveTransform(ctx context.Context, jobID, op, inPath, outPath string) error {
	if op == models.StudioDeriveVoiceClean {
		return h.ai.CleanVoice(ctx, jobID, inPath, outPath, false)
	}
	if mode, ok := services.StudioDeriveDemucsMode(op); ok {
		return h.ai.SeparateVocals(ctx, jobID, inPath, outPath, mode)
	}
	return fmt.Errorf("no AI step for derive operation %q", op)
}

// runDerive is the derive job. DeriveAsset created the asset row (and its
// ledger rows) before starting it, so every failure removes that asset again
// (MM227): the job is failed first, so the client sees the error at once and
// drops the bin entry, then st.remove deletes the row, the derived WAV and any
// proxy or peaks already written under it, through the bin's own delete path.
func runDerive(scope retention.Scope, jobs *services.JobManager, st deriveSteps, uploadDir string, timeout time.Duration,
	jobID string, asset *models.StudioAsset, srcKey, derivedKey, op string) {
	fail := func(msg string) {
		_ = jobs.UpdateJobError(jobID, msg)
		st.remove(asset.ID)
	}
	if err := jobs.UpdateJobStatus(jobID, models.StatusProcessing); err != nil {
		log.Printf("studio derive: failed to mark job %s processing: %v", jobID, err)
		st.remove(asset.ID)
		return
	}
	ctx, cancel := context.WithTimeout(retention.WithScope(context.Background(), scope), timeout)
	defer cancel()

	workDir := filepath.Join(uploadDir, jobID, "derive")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		fail("Failed to prepare workspace")
		return
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	inPath := filepath.Join(workDir, "in"+strings.ToLower(filepath.Ext(srcKey)))
	if err := st.download(ctx, srcKey, inPath); err != nil {
		log.Printf("studio derive: download source failed: %v", err)
		fail("Failed to download source media")
		return
	}
	outPath := filepath.Join(workDir, "out.wav")

	if err := st.transform(ctx, jobID, op, inPath, outPath); err != nil {
		log.Printf("studio derive: %s failed for job %s: %v", op, jobID, err)
		fail(err.Error())
		return
	}

	if msg, err := ingestStudioAudio(ctx, st.audio, jobID, asset, derivedKey, outPath); err != nil {
		log.Printf("studio derive: %s for job %s: %v", msg, jobID, err)
		fail(msg)
		return
	}
	_ = jobs.UpdateJobResult(jobID, "/api/studio/assets/"+asset.ID+"/proxy")
	if err := jobs.UpdateJobStatus(jobID, models.StatusCompleted); err != nil {
		log.Printf("studio derive: failed to mark job %s completed: %v", jobID, err)
	}
}

// ReverseProxy handles POST /api/studio/assets/:id/reverse-proxy: builds the
// reversed preview proxy for a video/audio asset (the derive-job pattern, but
// pure ffmpeg and in place — the asset row gains s3_key_proxy_reversed instead
// of a new asset being created). Idempotent: an asset that already has one
// returns a completed no-op job. Response mirrors CompleteAsset
// ({asset, jobId}); the client polls the job like an ingest.
func (h *StudioHandler) ReverseProxy(c *gin.Context) {
	if h.s3Client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "S3 is not configured"})
		return
	}
	if !h.dbReady(c) {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	src, err := h.repo.GetAsset(ctx, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Asset not found"})
		return
	}
	if !h.requireProjectAccess(c, src.ProjectID) {
		return
	}
	if src.MediaKind != models.StudioMediaKindVideo && src.MediaKind != models.StudioMediaKindAudio {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Only video and audio assets can be reversed"})
		return
	}
	if src.S3KeyProxy == "" {
		c.JSON(http.StatusConflict, gin.H{"error": "The preview proxy is not ready yet"})
		return
	}

	job := h.jobManager.CreateJob(
		models.OriginalFileInfo{Name: src.OriginalFileName, Size: 0, Type: "video/mp4"},
		map[string]interface{}{"mode": "studio_reverse_proxy"},
	)
	_ = h.jobManager.SetMode(job.ID, "studio_reverse_proxy")
	recordJobCreated(c, h.jobManager, job, services.JobFacts{
		Tool:         "studio_reverse_proxy",
		Mode:         "studio_reverse_proxy",
		MediaKind:    string(models.FileTypeVideo),
		SourceFormat: formatOf(src.OriginalFileName),
		TargetFormat: "mp4",
	})
	if src.S3KeyProxyReversed != "" {
		_ = h.jobManager.UpdateJobResult(job.ID, "/api/studio/assets/"+src.ID+"/proxy-reversed")
		_ = h.jobManager.UpdateJobStatus(job.ID, models.StatusCompleted)
		c.JSON(http.StatusOK, models.StudioAssetCompleteResponse{Asset: src, JobID: job.ID})
		return
	}
	registerJobDirs(c, job.ID, true, false)
	go h.runReverseProxyJob(retentionScopeFor(c, job.ID, src.ProjectID), job.ID, src)
	c.JSON(http.StatusOK, models.StudioAssetCompleteResponse{Asset: src, JobID: job.ID})
}

func (h *StudioHandler) runReverseProxyJob(scope retention.Scope, jobID string, asset *models.StudioAsset) {
	if err := h.jobManager.UpdateJobStatus(jobID, models.StatusProcessing); err != nil {
		log.Printf("studio reverse: failed to mark job %s processing: %v", jobID, err)
		return
	}
	ctx, cancel := context.WithTimeout(retention.WithScope(context.Background(), scope), h.cfg.CommandTimeout)
	defer cancel()

	workDir := filepath.Join(h.cfg.UploadDir, jobID, "reverse")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		_ = h.jobManager.UpdateJobError(jobID, "Failed to prepare workspace")
		return
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	// Reverse the PROXY, not the original: it is already 720p, so the segmented
	// reverse stays small and fast.
	inPath := filepath.Join(workDir, "proxy"+strings.ToLower(filepath.Ext(asset.S3KeyProxy)))
	if err := h.downloadS3Object(ctx, asset.S3KeyProxy, inPath); err != nil {
		log.Printf("studio reverse: download proxy failed: %v", err)
		_ = h.jobManager.UpdateJobError(jobID, "Failed to download preview proxy")
		return
	}
	key, err := h.ingest.GenerateReversedProxy(ctx, jobID, asset.S3KeyOriginal, asset.ID, asset.S3KeyProxy, asset.MediaKind, asset.HasAudio, inPath, asset.DurationSeconds)
	if err != nil {
		log.Printf("studio reverse: job %s failed: %v", jobID, err)
		_ = h.jobManager.UpdateJobError(jobID, err.Error())
		return
	}
	if err := h.repo.SetAssetReversedProxy(ctx, asset.ID, key); err != nil {
		_ = h.jobManager.UpdateJobError(jobID, "Failed to record reversed proxy")
		return
	}
	_ = h.jobManager.UpdateJobResult(jobID, "/api/studio/assets/"+asset.ID+"/proxy-reversed")
	if err := h.jobManager.UpdateJobStatus(jobID, models.StatusCompleted); err != nil {
		log.Printf("studio reverse: failed to mark job %s completed: %v", jobID, err)
	}
}

func (h *StudioHandler) uploadLocalToS3(ctx context.Context, localPath, key, contentType string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = h.s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(h.cfg.S3Bucket),
		Key:         aws.String(key),
		Body:        f,
		ContentType: aws.String(contentType),
	})
	if err == nil {
		// Ledger: the derived .wav (real size now known).
		var size int64
		if st, statErr := f.Stat(); statErr == nil {
			size = st.Size()
		}
		retention.RegisterS3FromContext(ctx, key, "", size)
	}
	return err
}

func deriveAssetName(orig, op string) string {
	base := strings.TrimSuffix(orig, filepath.Ext(orig))
	if suffix, ok := models.StudioDeriveNameSuffixes[op]; ok && op != "" {
		return base + suffix
	}
	return base + models.StudioDeriveNameSuffixes[""]
}

// ----------------------------------------------------------------------- //
// SERVE PROXY + SPRITE (range-forwarding S3 passthrough)
// ----------------------------------------------------------------------- //

func (h *StudioHandler) ServeProxy(c *gin.Context)  { h.serveAssetDerivative(c, "proxy") }
func (h *StudioHandler) ServeSprite(c *gin.Context) { h.serveAssetDerivative(c, "sprite") }

// ServeProxyReversed streams the reversed preview proxy (part 17); 404 until
// the reverse_proxy job has produced it.
func (h *StudioHandler) ServeProxyReversed(c *gin.Context) {
	h.serveAssetDerivative(c, "proxy_reversed")
}
func (h *StudioHandler) ServeFile(c *gin.Context) { h.serveAssetDerivative(c, "file") }

func (h *StudioHandler) serveAssetDerivative(c *gin.Context, which string) {
	if h.s3Client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "S3 is not configured"})
		return
	}
	if !h.dbReady(c) {
		return
	}
	// NOT owner-scoped, deliberately. These bytes are fetched by <video>,
	// <audio> and <img> elements, which cannot attach an Authorization or
	// X-MM-Session-ID header — gating them would break playback in the editor
	// for exactly the signed-in users the scoping is meant to protect. They are
	// capability URLs: unguessable asset uuids, no listing endpoint, and no
	// project metadata in the response. The editor document itself (the thing
	// B13 was about) IS owner-scoped, above.
	ctx := c.Request.Context()
	asset, err := h.repo.GetAsset(ctx, strings.TrimSpace(c.Param("id")))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Asset not found"})
		return
	}

	var key string
	switch which {
	case "sprite":
		key = asset.ThumbnailSpriteURL // stores the sprite's S3 key
	case "file":
		key = asset.S3KeyOriginal
	case "proxy_reversed":
		key = asset.S3KeyProxyReversed
	default:
		key = asset.S3KeyProxy
	}
	contentType := studioDerivativeContentType(asset, which, key)
	if key == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": which + " is not ready yet"})
		return
	}

	getIn := &s3.GetObjectInput{Bucket: aws.String(h.cfg.S3Bucket), Key: aws.String(key)}
	if rng := c.GetHeader("Range"); rng != "" {
		getIn.Range = aws.String(rng)
	}
	out, err := h.s3Client.GetObject(ctx, getIn)
	if err != nil {
		log.Printf("studio: failed to fetch %s for asset %s: %v", which, asset.ID, err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Failed to fetch media"})
		return
	}
	defer out.Body.Close()

	if out.ContentType != nil && *out.ContentType != "" {
		contentType = *out.ContentType
	}
	if which == "file" && asset.MediaKind == models.StudioMediaKindImage && strings.EqualFold(sanitizeExtension(filepath.Ext(key)), "svg") {
		// Never let an uploaded SVG render as a document on the API origin.
		contentType = "application/octet-stream"
	}
	c.Header("Content-Type", contentType)
	c.Header("Accept-Ranges", "bytes")
	c.Header("Cache-Control", studioDerivativeCacheControl(which))
	// Validators (MM70): S3's ETag + Last-Modified. Browser HTTP caches need a
	// validator to keep and recombine 206 partial responses, so without these
	// a proxy range re-read on a seek could go back over the network.
	// Proxy keys are write-once: a rebuild (MM71) writes a new generation key
	// and the editor versions the URL (?v=g<N>, ignored here) to match.
	if out.ETag != nil && *out.ETag != "" {
		c.Header("ETag", *out.ETag)
	}
	if out.LastModified != nil {
		c.Header("Last-Modified", out.LastModified.UTC().Format(http.TimeFormat))
	}
	if out.ContentLength != nil {
		c.Header("Content-Length", strconv.FormatInt(*out.ContentLength, 10))
	}
	status := http.StatusOK
	if out.ContentRange != nil && *out.ContentRange != "" {
		c.Header("Content-Range", *out.ContentRange)
		status = http.StatusPartialContent
	}
	c.Status(status)
	if _, err := io.Copy(c.Writer, out.Body); err != nil {
		log.Printf("studio: stream %s for asset %s interrupted: %v", which, asset.ID, err)
	}
}

// studioDerivativeCacheControl is the Cache-Control for an asset derivative
// (MM70). Preview proxies and filmstrips are written once per asset and never
// rewritten in place, and the Darkroom preview re-reads the same byte ranges on
// every seek, cut and replay — each one a full round trip to this server (and
// across an ocean for a traveling user). A week of private caching lets the
// browser's media cache answer repeat ranges locally. Stays `private`: the URL
// is a capability, not a public asset. Originals keep the hour.
func studioDerivativeCacheControl(which string) string {
	switch which {
	case "proxy", "proxy_reversed", "sprite":
		return "private, max-age=604800"
	default:
		return "private, max-age=3600"
	}
}

// studioDerivativeContentType is the default Content-Type for an asset
// derivative ("proxy", "sprite", "file") before S3's stored type is applied.
func studioDerivativeContentType(asset *models.StudioAsset, which, key string) string {
	ext := strings.ToLower(sanitizeExtension(filepath.Ext(key)))
	isImage := asset != nil && asset.MediaKind == models.StudioMediaKindImage
	switch which {
	case "sprite":
		if isImage && ext == "png" {
			return "image/png"
		}
		return "image/jpeg"
	case "file":
		if isImage {
			return studioImageMIMEForExt(ext)
		}
		return "application/octet-stream"
	default:
		if isImage {
			if ext == "png" {
				return "image/png"
			}
			return "image/jpeg"
		}
		if asset != nil && asset.MediaKind == models.StudioMediaKindAudio {
			return "audio/mp4"
		}
		return "video/mp4"
	}
}

// ServePeaks streams the asset's waveform peaks JSON. If the asset has no peaks
// key yet (pre-existing asset, or ingest peaks step failed), it generates them
// from the original synchronously (deduped per asset), persists the key, then
// serves. Returns 404 if the asset has no audio or generation fails.
func (h *StudioHandler) ServePeaks(c *gin.Context) {
	if h.s3Client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "S3 is not configured"})
		return
	}
	if !h.dbReady(c) {
		return
	}
	ctx := c.Request.Context()
	assetID := strings.TrimSpace(c.Param("id"))
	asset, err := h.repo.GetAsset(ctx, assetID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Asset not found"})
		return
	}
	if !asset.HasAudio {
		c.JSON(http.StatusNotFound, gin.H{"error": "Asset has no audio"})
		return
	}

	key := asset.S3KeyPeaks
	if key == "" {
		generated, gerr := h.backfillPeaks(ctx, asset, h.retentionOwner(c, ""))
		if gerr != nil {
			log.Printf("studio: peaks backfill failed for asset %s: %v", assetID, gerr)
			c.JSON(http.StatusNotFound, gin.H{"error": "Waveform is not available"})
			return
		}
		key = generated
	}

	out, err := h.s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(h.cfg.S3Bucket), Key: aws.String(key)})
	if err != nil {
		log.Printf("studio: failed to fetch peaks for asset %s: %v", assetID, err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Failed to fetch waveform"})
		return
	}
	defer out.Body.Close()
	c.Header("Content-Type", "application/json")
	c.Header("Cache-Control", "public, max-age=86400")
	if out.ContentLength != nil {
		c.Header("Content-Length", strconv.FormatInt(*out.ContentLength, 10))
	}
	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, out.Body); err != nil {
		log.Printf("studio: stream peaks for asset %s interrupted: %v", assetID, err)
	}
}

// backfillPeaks generates + persists peaks for an asset that has none, deduping
// concurrent requests per asset id via peaksMu.
func (h *StudioHandler) backfillPeaks(ctx context.Context, asset *models.StudioAsset, backfillOwner retention.Owner) (string, error) {
	muIface, _ := h.peaksMu.LoadOrStore(asset.ID, &sync.Mutex{})
	mu := muIface.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	// Another request may have generated it while we waited on the lock.
	if fresh, err := h.repo.GetAsset(ctx, asset.ID); err == nil && fresh.S3KeyPeaks != "" {
		return fresh.S3KeyPeaks, nil
	}

	genCtx, cancel := context.WithTimeout(ctx, h.cfg.CommandTimeout)
	defer cancel()
	genCtx = retention.WithScope(genCtx, retention.Scope{Owner: backfillOwner, ProjectID: asset.ProjectID})

	// Disposable scratch, removed below: TempDir, not a loose file in UPLOAD_DIR.
	tmp := filepath.Join(h.cfg.TempDir, fmt.Sprintf("studio_peaks_%s%s", asset.ID, strings.ToLower(filepath.Ext(asset.S3KeyOriginal))))
	if err := h.downloadS3Object(genCtx, asset.S3KeyOriginal, tmp); err != nil {
		return "", fmt.Errorf("download original: %w", err)
	}
	defer func() { _ = os.Remove(tmp) }()

	data, err := h.ingest.GeneratePeaksBytes(genCtx, "", tmp, asset.DurationSeconds)
	if err != nil {
		return "", err
	}
	key, err := h.ingest.UploadPeaks(genCtx, asset.S3KeyOriginal, asset.ID, data)
	if err != nil {
		return "", err
	}
	if err := h.repo.SetAssetPeaks(genCtx, asset.ID, key); err != nil {
		log.Printf("studio: failed to persist backfilled peaks for asset %s: %v", asset.ID, err)
	}
	return key, nil
}

// ----------------------------------------------------------------------- //
// EXPORT
// ----------------------------------------------------------------------- //

func (h *StudioHandler) ExportProject(c *gin.Context) {
	var req models.StudioExportRequest
	_ = c.ShouldBindJSON(&req) // body is optional
	h.launchExport(c, strings.TrimSpace(c.Param("id")), req)
}

// launchExport is the shared body of POST /export and POST /exports/:id/again:
// ownership, validation, the output-height gate, the part-09 checkpoint, the
// studio_exports row, and the async render job. It writes the response.
func (h *StudioHandler) launchExport(c *gin.Context, projectID string, req models.StudioExportRequest) {
	if h.s3Client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "S3 is not configured"})
		return
	}
	if !h.dbReady(c) {
		return
	}
	loadCtx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	if !h.requireProjectAccess(c, projectID) {
		return
	}
	output, msg := validateExportRequest(&req)
	if msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	// MM118 output plan: the quota dispatcher already ran StudioExportGate;
	// this is the authoritative check (render-again replays land here too, so a
	// downgraded account cannot replay an output its plan lost).
	if refuseStudioFormat(c, h.tierRegistry, output, req.CaptionsMode) {
		return
	}
	project, err := h.repo.GetProject(loadCtx, projectID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Project not found"})
		return
	}
	assets, err := h.repo.ListAssets(loadCtx, projectID)
	if err != nil {
		log.Printf("studio export: list assets failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load project media"})
		return
	}
	assetByID := make(map[string]*models.StudioAsset, len(assets))
	for _, a := range assets {
		assetByID[a.ID] = a
	}
	// Output height: read from the PERSISTED project (never the request's
	// geometry) plus the resolution rung the request picked. The quota
	// dispatcher already ran ExportHeightGate; this is the authoritative check,
	// before the checkpoint and before any job exists. Audio formats render no
	// video and are never height-gated.
	if refuseOutputHeight(c, effectiveExportHeight(req, project.Height)) {
		return
	}
	// Sanitize the (possibly pre-v2 or hand-edited) EDL before building the
	// render plan so the export compiler can trust every value.
	project.Tracks = models.SanitizeTracksForAssets(models.SanitizeTracks(project.Tracks), studioAssetKinds(assetByID))
	refs, duration, ok := services.CollectExportRefs(project, assetByID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Project has no clip to export"})
		return
	}
	format := output.Label()
	if output.AudioOnly() {
		refs = services.AudioOnlyRefs(refs)
		if len(refs) == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Project has no audio to export"})
			return
		}
	}
	// MM120 ProRes size guard: a predictable-size output that would exceed
	// the per-file cap or the output disk is refused here, before the
	// checkpoint and before any job exists (the quota unit is refunded).
	outW, outH := services.OutputDimensions(project.Width, project.Height, req.Resolution)
	if refuseStudioOutputSize(c, output, outW, outH, project.FPS, duration, h.cfg.MaxFileSize, h.cfg.OutputDir) {
		return
	}

	// Version-history auto-checkpoint (part 09): snapshot the EDL this render
	// will represent, before the job starts. Best-effort — a failed checkpoint
	// must never block an export the user already paid quota for.
	if _, vErr := h.repo.CreateVersion(loadCtx, projectID, models.StudioVersionKindAuto, "Before export", h.versionAutoKeep(c)); vErr != nil {
		log.Printf("studio export: auto-checkpoint failed for project %s: %v", projectID, vErr)
	}

	exportCfg := buildStudioExportConfig(project, assetByID, req)
	enforceCaptionWordEdit(c, &exportCfg)
	quality := normalizeExportQuality(req.Preset)
	ext, mime, mediaKind := output.File()
	baseName := safeFilename(firstNonEmpty(req.FileName, project.Name, "export")) + ext

	job := h.jobManager.CreateJob(
		models.OriginalFileInfo{Name: baseName, Size: 0, Type: mime},
		map[string]interface{}{"mode": "studio_export", "format": strings.TrimPrefix(ext, ".")},
	)
	recordJobCreated(c, h.jobManager, job, services.JobFacts{
		Tool:      "studio_export",
		Mode:      "studio_export",
		MediaKind: mediaKind,
		// The source is a multi-track timeline, not one file.
		TargetFormat: strings.TrimPrefix(ext, "."),
	})
	jobOutputDir := filepath.Join(h.cfg.OutputDir, job.ID)
	if err := os.MkdirAll(jobOutputDir, 0o755); err != nil {
		h.jobManager.UpdateJobError(job.ID, "Failed to create output directory")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to prepare export"})
		return
	}
	// MM22: every export output (video, HEVC, mp3/wav) lands in outputs/<jobId>/
	// and is registered here, under the requesting owner, so it expires with the
	// owner's retention window. The downloaded sources live under uploads/<jobId>/.
	registerJobDirs(c, job.ID, true, true)
	// converted.<ext> is what ConversionHandler.DownloadFile resolves for this
	// job (its extension follows Options["format"]), so /api/download/:jobId
	// serves it unchanged.
	outputPath := filepath.Join(jobOutputDir, "converted"+ext)

	// History row, inserted before the job runs so a page leave (or an API
	// restart) can never lose track of a render. Best-effort: the render must
	// not fail because bookkeeping did.
	exportCaptions := effectiveCaptionsMode(req.CaptionsMode, len(exportCfg.captions) > 0 && !output.AudioOnly())
	row := models.StudioExport{
		ProjectID: projectID, JobID: job.ID, FileName: strings.TrimSuffix(baseName, ext), Preset: quality,
		Format: format, Resolution: req.Resolution, CaptionsMode: exportCaptions, Loudness: exportCfg.loudness,
		Container: output.Container, VideoCodec: output.VideoCodec, AudioCodec: output.AudioCodec,
	}
	if output.AudioBitrate > 0 {
		b := output.AudioBitrate
		row.AudioBitrate = &b
	}
	ch := output.AudioChannels
	row.AudioChannels = &ch
	if _, iErr := h.repo.InsertExport(loadCtx, row); iErr != nil {
		log.Printf("studio export: history row failed for job %s: %v", job.ID, iErr)
	}

	spec := studioRenderSpec{
		format: format, output: output, outHeight: req.Resolution,
		width: project.Width, height: project.Height, fps: project.FPS, duration: duration, quality: quality,
	}
	go h.runExportJob(job.ID, refs, exportCfg, spec, outputPath)

	c.JSON(http.StatusOK, models.UploadResponse{JobID: job.ID})
}

// studioRenderSpec is the geometry + format a render job needs beyond the refs.
type studioRenderSpec struct {
	format    string                // the derived label (history, analytics)
	output    services.StudioOutput // MM118: what the args builder renders
	outHeight int                   // requested output height; 0 = canvas
	width     int
	height    int
	fps       float64
	duration  float64
	quality   string
}

func (h *StudioHandler) runExportJob(jobID string, refs []services.StudioClipRef, exportCfg studioExportConfig, spec studioRenderSpec, outputPath string) {
	// Settle the studio_exports row on EVERY exit path. errClass is a coarse
	// class (analyticsemit.ErrorType), never raw ffmpeg text.
	succeeded, errClass := false, ""
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := h.repo.SettleExport(sctx, jobID, succeeded, errClass); err != nil {
			log.Printf("studio export: settle history row for job %s failed: %v", jobID, err)
		}
	}()
	failJob := func(msg string) {
		errClass = analyticsemit.ErrorType(msg)
		_ = h.jobManager.UpdateJobError(jobID, msg)
	}

	width, height, fps, duration, quality := spec.width, spec.height, spec.fps, spec.duration, spec.quality
	if err := h.jobManager.UpdateJobStatus(jobID, models.StatusProcessing); err != nil {
		log.Printf("studio export: failed to mark job %s processing: %v", jobID, err)
		errClass = analyticsemit.ErrorType("")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.cfg.CommandTimeout)
	defer cancel()

	// Download each distinct source once; clips that share an asset reuse the
	// same local file (referenced as repeated ffmpeg inputs).
	localByKey := make(map[string]string)
	var cleanup []string
	defer func() {
		for _, p := range cleanup {
			_ = os.Remove(p)
		}
	}()
	for _, r := range refs {
		if r.Clip.Title != nil {
			continue // assetless title clip (part 16) — no source to download
		}
		key := r.Asset.S3KeyOriginal
		if _, done := localByKey[key]; done {
			continue
		}
		local := filepath.Join(h.cfg.UploadDir, jobID, fmt.Sprintf("export_%d%s", len(localByKey), strings.ToLower(filepath.Ext(key))))
		if err := h.downloadS3Object(ctx, key, local); err != nil {
			log.Printf("studio export: download original failed: %v", err)
			failJob("Failed to download source media")
			return
		}
		localByKey[key] = local
		cleanup = append(cleanup, local)
	}

	// Download each referenced LUT (.cube) once, keyed by lut asset id.
	lutLocalByAssetID := make(map[string]string, len(exportCfg.lutKeys))
	for assetID, key := range exportCfg.lutKeys {
		local := filepath.Join(h.cfg.UploadDir, jobID, fmt.Sprintf("export_lut_%s.cube", sanitizeS3PathSegment(assetID)))
		if err := h.downloadS3Object(ctx, key, local); err != nil {
			log.Printf("studio export: download LUT %s failed: %v", assetID, err)
			continue // a missing LUT just skips that effect
		}
		lutLocalByAssetID[assetID] = local
		cleanup = append(cleanup, local)
	}

	// Build the render plan via the shared seam (also driven by
	// cmd/parity-render): one ffmpeg input per ref (shared assets repeat the
	// same local path). Video clips composite; audio-bearing clips on non-muted
	// tracks mix in.
	plan := services.AssembleExportPlan(refs, services.StudioPlanSpec{
		Width: width, Height: height, FPS: fps, Duration: duration,
		Ducking: exportCfg.ducking, VoiceTrackID: exportCfg.voiceTrackID, Loudness: exportCfg.loudness, MasterGain: exportCfg.masterGain,
		LocalByKey: localByKey, LutPaths: lutLocalByAssetID,
	})
	plan.Format = spec.format
	output := spec.output
	plan.Output = &output
	plan.OutHeight = spec.outHeight

	// Caption burn-in: write the .ass into the job output dir and point the plan
	// at it (the compiler appends the subtitles filter after the overlay cascade).
	// Authored at the CANVAS size; the output-resolution scale is applied after
	// the burn, so captions scale with the frame. Audio-only formats and the
	// none/sidecar modes have exportCfg.captions empty.
	if len(exportCfg.captions) > 0 && !spec.output.AudioOnly() {
		assPath := filepath.Join(filepath.Dir(outputPath), "captions.ass")
		ass := services.BuildASS(exportCfg.captions, exportCfg.captionStyle, width, height, "")
		if err := os.WriteFile(assPath, []byte(ass), 0o644); err != nil {
			log.Printf("studio export: write ASS failed: %v", err)
		} else {
			plan.CaptionsASSPath = assPath
			plan.CaptionsFontsDir = captionFontsDir(h.cfg.ContentStudioFontsDir)
			cleanup = append(cleanup, assPath)
		}
	}

	// MM119 embedded captions: write the cues as SRT next to the output; the
	// args builder adds it as the last input and encodes it in the
	// container's subtitle codec. A failed write drops the track, not the
	// export (the same rule as the burn-in .ass).
	if len(exportCfg.embeddedCues) > 0 && spec.output.SubtitleCodec() != "" {
		srtPath := filepath.Join(filepath.Dir(outputPath), "captions.srt")
		if err := os.WriteFile(srtPath, []byte(services.BuildStudioSRT(exportCfg.embeddedCues)), 0o644); err != nil {
			log.Printf("studio export: write SRT failed: %v", err)
		} else {
			plan.EmbeddedSubs = &services.StudioEmbeddedSubs{Path: srtPath, Language: services.StudioSubtitleLanguage(exportCfg.captionsLanguage)}
			cleanup = append(cleanup, srtPath)
		}
	}

	// Keyframe sidecar (part 15): the generated sendcmd script is written next
	// to the output and referenced by the graph (sendcmd=f=…). Best-effort —
	// a failed write drops the animation ramps, not the export.
	if cmds := services.GenerateStudioSendCmd(plan); cmds != "" {
		cmdPath := filepath.Join(filepath.Dir(outputPath), "keyframes.cmd")
		if err := os.WriteFile(cmdPath, []byte(cmds), 0o644); err != nil {
			log.Printf("studio export: write keyframe sidecar failed: %v", err)
		} else {
			plan.SendCmdPath = cmdPath
			cleanup = append(cleanup, cmdPath)
		}
	}

	// Part 10 (ADR ws/0003): server render telemetry. Emitted BEFORE the
	// terminal status update in both branches — the terminal transition
	// consumes the job's remembered analytics identity.
	renderStart := time.Now()
	stats, err := h.export.RunExport(ctx, jobID, plan, quality, outputPath)
	renderSeconds := time.Since(renderStart).Seconds()
	if err != nil {
		log.Printf("studio export: job %s failed: %v", jobID, err)
		h.jobManager.EmitStudioRender(jobID, stats, renderSeconds, duration, err)
		failJob(err.Error())
		return
	}
	h.jobManager.EmitStudioRender(jobID, stats, renderSeconds, duration, nil)
	if err := h.jobManager.UpdateJobResult(jobID, "/api/download/"+jobID); err != nil {
		failJob("Failed to update job result")
		return
	}
	if err := h.jobManager.UpdateJobStatus(jobID, models.StatusCompleted); err != nil {
		log.Printf("studio export: failed to mark job %s completed: %v", jobID, err)
	}
	succeeded = true
}

// ----------------------------------------------------------------------- //
// AUTO-CAPTIONS
// ----------------------------------------------------------------------- //

// GenerateCaptions transcribes the project's timeline-aligned audio mix with
// whisper and persists the resulting cues. Job-based: responds {jobId}; the
// client refetches the project on completion.
func (h *StudioHandler) GenerateCaptions(c *gin.Context) {
	if h.s3Client == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "S3 is not configured"})
		return
	}
	if !h.dbReady(c) {
		return
	}
	if h.transcription == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Caption generation is unavailable"})
		return
	}
	var req models.StudioCaptionsGenerateRequest
	_ = c.ShouldBindJSON(&req)

	loadCtx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	projectID := strings.TrimSpace(c.Param("id"))
	if !h.requireProjectAccess(c, projectID) {
		return
	}
	project, err := h.repo.GetProject(loadCtx, projectID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Project not found"})
		return
	}
	assets, err := h.repo.ListAssets(loadCtx, projectID)
	if err != nil {
		log.Printf("studio captions: list assets failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load project media"})
		return
	}
	assetByID := make(map[string]*models.StudioAsset, len(assets))
	for _, a := range assets {
		assetByID[a.ID] = a
	}
	project.Tracks = models.SanitizeTracksForAssets(models.SanitizeTracks(project.Tracks), studioAssetKinds(assetByID))
	refs, duration, ok := services.CollectExportRefs(project, assetByID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Project has no media to transcribe"})
		return
	}
	hasAudio := false
	for _, r := range refs {
		if !r.TrackMuted && r.Asset.HasAudio {
			hasAudio = true
			break
		}
	}
	if !hasAudio {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Project has no audio to transcribe"})
		return
	}

	job := h.jobManager.CreateJob(
		models.OriginalFileInfo{Name: "captions.vtt", Size: 0, Type: "audio/wav"},
		map[string]interface{}{"mode": "studio_captions"},
	)
	_ = h.jobManager.SetMode(job.ID, "studio_captions")
	recordJobCreated(c, h.jobManager, job, services.JobFacts{
		Tool:         "studio_captions",
		Mode:         "studio_captions",
		MediaKind:    string(models.FileTypeAudio),
		TargetFormat: "vtt",
	})
	registerJobDirs(c, job.ID, true, false) // caption work dir under uploads/<jobId>/
	go h.runCaptionsJob(job, projectID, refs, duration, strings.TrimSpace(req.Language))
	c.JSON(http.StatusOK, gin.H{"jobId": job.ID})
}

func (h *StudioHandler) runCaptionsJob(job *models.ConversionJob, projectID string, refs []services.StudioClipRef, duration float64, language string) {
	jobID := job.ID
	if err := h.jobManager.UpdateJobStatus(jobID, models.StatusProcessing); err != nil {
		log.Printf("studio captions: failed to mark job %s processing: %v", jobID, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.cfg.CommandTimeout)
	defer cancel()

	workDir := filepath.Join(h.cfg.UploadDir, jobID, "captions")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		_ = h.jobManager.UpdateJobError(jobID, "Failed to prepare workspace")
		return
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	// Download each distinct audio-bearing source once, then build an audio-only
	// plan (timeline-aligned, so segment times == timeline times).
	localByKey := make(map[string]string)
	for _, r := range refs {
		if r.TrackMuted || !r.Asset.HasAudio || r.Clip.Freeze != nil {
			continue
		}
		key := r.Asset.S3KeyOriginal
		if _, done := localByKey[key]; done {
			continue
		}
		local := filepath.Join(workDir, fmt.Sprintf("src_%d%s", len(localByKey), strings.ToLower(filepath.Ext(key))))
		if err := h.downloadS3Object(ctx, key, local); err != nil {
			log.Printf("studio captions: download source failed: %v", err)
			_ = h.jobManager.UpdateJobError(jobID, "Failed to download source media")
			return
		}
		localByKey[key] = local
	}

	plan := services.StudioExportPlan{Duration: duration}
	for _, r := range refs {
		if r.TrackMuted || !r.Asset.HasAudio || r.Clip.Freeze != nil {
			continue
		}
		volume := 1.0
		if r.Clip.Volume != nil {
			volume = *r.Clip.Volume
		}
		if volume <= 0 && len(r.Clip.VolumeKeyframes) == 0 {
			continue
		}
		pan := 0.0
		if r.Clip.Pan != nil {
			pan = *r.Clip.Pan
		}
		idx := len(plan.Inputs)
		plan.Inputs = append(plan.Inputs, services.ExportInput{Path: localByKey[r.Asset.S3KeyOriginal]})
		seg := services.StudioExportAudioSeg{
			InputIndex: idx, SourceIn: r.Clip.SourceIn, SourceOut: r.Clip.SourceOut,
			TimelineStart: r.Clip.TimelineStart, Volume: volume,
			VolumeKeyframes: r.Clip.VolumeKeyframes, Pan: pan,
		}
		services.ApplyAudioSpeed(&seg, r.Clip) // captions follow the retimed audio
		plan.Audio = append(plan.Audio, seg)
	}
	if len(plan.Audio) == 0 {
		_ = h.jobManager.UpdateJobError(jobID, "Project has no audio to transcribe")
		return
	}

	mixPath := filepath.Join(workDir, "mix.wav")
	if err := h.export.RunAudioMix(ctx, jobID, plan, mixPath); err != nil {
		log.Printf("studio captions: audio mix failed for job %s: %v", jobID, err)
		_ = h.jobManager.UpdateJobError(jobID, err.Error())
		return
	}

	transcriptPath := filepath.Join(workDir, "transcript.vtt")
	result, err := h.transcription.Transcribe(ctx, job, mixPath, transcriptPath, services.TranscribeOptions{Format: "vtt", Language: language, WordTimestamps: true})
	if err != nil {
		log.Printf("studio captions: transcribe failed for job %s: %v", jobID, err)
		_ = h.jobManager.UpdateJobError(jobID, err.Error())
		return
	}

	// MM121: word-timed cues; words that start inside a trailing silence are
	// whisper's invented filler and are dropped.
	cues := services.SegmentsToCuesUntil(result.Segments, uuid.NewString, services.DetectTrailingSilence(ctx, mixPath))
	if err := h.repo.SaveCaptions(ctx, projectID, cues); err != nil {
		log.Printf("studio captions: save failed for job %s: %v", jobID, err)
		_ = h.jobManager.UpdateJobError(jobID, "Failed to save captions")
		return
	}
	// MM119: remember the cue language for the embedded subtitle stream's
	// tag. Best-effort: a missing tag is `und`, not a failed caption job.
	if err := h.repo.SetCaptionsLanguage(ctx, projectID, result.Language); err != nil {
		log.Printf("studio captions: save language failed for job %s: %v", jobID, err)
	}

	_ = h.jobManager.UpdateJobResult(jobID, "/api/studio/projects/"+projectID)
	if err := h.jobManager.UpdateJobStatus(jobID, models.StatusCompleted); err != nil {
		log.Printf("studio captions: failed to mark job %s completed: %v", jobID, err)
	}
}

// ----------------------------------------------------------------------- //
// HELPERS
// ----------------------------------------------------------------------- //

func (h *StudioHandler) downloadS3Object(ctx context.Context, key, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	result, err := h.s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(h.cfg.S3Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return err
	}
	defer result.Body.Close()
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, result.Body)
	return err
}

func (h *StudioHandler) studioPrefix() string {
	prefix := strings.Trim(h.cfg.ContentStudioS3Prefix, "/")
	if prefix == "" {
		return "studio"
	}
	return prefix
}

// sanitizeStudioKey validates a client-supplied S3 key, requiring the layout
// <prefix>/<date>/<session>/<uuid>.<ext> with a supported media extension. Same
// path-escape guards as sanitizeUploadedVideoKey.
func (h *StudioHandler) sanitizeStudioKey(key string) string {
	prefix := h.studioPrefix()
	key = strings.TrimSpace(key)
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "\\") || strings.Contains(key, "..") || strings.HasSuffix(key, "/") {
		return ""
	}
	parts := strings.Split(key, "/")
	if len(parts) != 4 || parts[0] != prefix || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return ""
	}
	if sanitizeS3PathSegment(parts[2]) != parts[2] {
		return ""
	}
	ext := sanitizeExtension(filepath.Ext(parts[3]))
	if ext == "" || !isSupportedStudioExtension(ext) {
		return ""
	}
	return key
}

func isSupportedStudioExtension(ext string) bool {
	switch ext {
	case "mp4", "mov", "m4v", "webm", "mkv", "avi", "flv", "wmv", "mpeg", "mpg",
		"mp3", "wav", "aac", "m4a", "ogg", "flac",
		"cube": // 3D LUT asset
		return true
	default:
		return isStudioImageExtension(ext)
	}
}

// studioImageMIMEs maps still-image extensions to their canonical MIME type.
var studioImageMIMEs = map[string]string{
	"jpg": "image/jpeg", "jpeg": "image/jpeg", "png": "image/png",
	"webp": "image/webp", "gif": "image/gif", "bmp": "image/bmp",
	"tif": "image/tiff", "tiff": "image/tiff", "heic": "image/heic",
	"heif": "image/heif", "avif": "image/avif", "svg": "image/svg+xml",
}

func isStudioImageExtension(ext string) bool {
	_, ok := studioImageMIMEs[strings.ToLower(ext)]
	return ok
}

// studioImageMIMEForExt returns the image MIME for ext, or
// application/octet-stream when ext is not a still-image extension.
func studioImageMIMEForExt(ext string) string {
	if m, ok := studioImageMIMEs[strings.ToLower(ext)]; ok {
		return m
	}
	return "application/octet-stream"
}

// studioMaxLUTBytes caps .cube uploads (LUTs are tiny; an 8MB ceiling is
// generous even for a 64³ float table).
const studioMaxLUTBytes int64 = 8 << 20

// studioAudioParams pulls sample rate + channel count from the first audio
// stream in a probe report.
func studioAudioParams(probe *models.VideoProbeResponse) (sampleRate, channels int) {
	for _, s := range probe.Streams {
		if s.CodecType == "audio" {
			if v, err := strconv.Atoi(strings.TrimSpace(s.SampleRate)); err == nil {
				sampleRate = v
			}
			channels = s.Channels
			break
		}
	}
	return sampleRate, channels
}

// studioExportConfig carries the EDL v2 project-level export inputs resolved up
// front (before the async render job runs).
type studioExportConfig struct {
	lutKeys      map[string]string // lutAssetId → S3 key of the .cube
	ducking      *services.StudioDucking
	loudness     string
	voiceTrackID string
	masterGain   *float64 // part 19: project master fader (nil = unity)
	// Caption burn-in (when enabled + present).
	captions     []models.StudioCaptionCue
	captionStyle *models.StudioCaptionStyle
	// MM119 embedded captions: the cues muxed as a subtitle stream, and the
	// caption language for its tag ("" = untagged).
	embeddedCues     []models.StudioCaptionCue
	captionsLanguage string
}

// buildStudioExportConfig resolves ducking, loudness and the LUT assets the EDL
// references so the render job can download them and build the plan.
func buildStudioExportConfig(project *models.StudioProject, assetByID map[string]*models.StudioAsset, req models.StudioExportRequest) studioExportConfig {
	cfg := studioExportConfig{lutKeys: map[string]string{}, loudness: normalizeLoudness(req.Loudness)}
	if a := project.Audio; a != nil && a.DuckingEnabled && strings.TrimSpace(a.DuckVoiceTrackID) != "" {
		cfg.ducking = &services.StudioDucking{AmountDb: a.DuckAmountDb, AttackMs: a.DuckAttackMs, ReleaseMs: a.DuckReleaseMs}
		cfg.voiceTrackID = a.DuckVoiceTrackID
	}
	if a := project.Audio; a != nil {
		cfg.masterGain = a.MasterGain
	}
	// Part 20 captions choice: only the legacy ('' = burn in when enabled) and
	// explicit burn_in modes put captions into the render. none and sidecar
	// leave the picture clean (sidecar SRT/VTT are generated client-side).
	// An explicit burn_in honors the project's captions even when its
	// "captions enabled" toggle is off: the export dialog choice is the intent.
	mode := req.CaptionsMode
	burn := (mode == "" && project.CaptionsEnabled) || mode == models.StudioCaptionsBurnIn
	if burn && len(project.Captions) > 0 {
		cfg.captions = project.Captions
		cfg.captionStyle = project.CaptionStyle
	}
	// MM119 embedded: the cues become a plain-text subtitle stream, never
	// pixels. Unlike an explicit burn_in it respects the "captions enabled"
	// toggle (decided): a project with captions switched off exports without
	// a track.
	if mode == models.StudioCaptionsEmbedded && project.CaptionsEnabled && len(project.Captions) > 0 {
		cfg.embeddedCues = project.Captions
		cfg.captionsLanguage = project.CaptionsLanguage
	}
	for _, track := range project.Tracks {
		for _, clip := range track.Clips {
			for _, e := range clip.Effects {
				if e.Type == models.StudioEffectLUT && e.LutAssetID != nil {
					if asset, ok := assetByID[*e.LutAssetID]; ok && asset.S3KeyOriginal != "" {
						cfg.lutKeys[*e.LutAssetID] = asset.S3KeyOriginal
					}
				}
			}
		}
	}
	return cfg
}

func normalizeLoudness(preset string) string {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "streaming", "podcast", "broadcast":
		return strings.ToLower(strings.TrimSpace(preset))
	default:
		return ""
	}
}

// The EDL flattening (CollectExportRefs) and plan assembly (AssembleExportPlan)
// moved to internal/services/studio_export_plan.go in part 13, shared with the
// parity-render CLI.

func normalizeExportQuality(preset string) string {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "low", "high":
		return strings.ToLower(strings.TrimSpace(preset))
	default:
		return "medium"
	}
}

func clampCreateProject(req *models.StudioCreateProjectRequest) {
	req.Name = clampProjectName(req.Name)
	req.FPS = clampFPS(req.FPS)
	req.Width = clampDim(req.Width, 1920, 7680)
	req.Height = clampDim(req.Height, 1080, 4320)
}

func clampSaveProject(req *models.StudioSaveProjectRequest) {
	req.Name = clampProjectName(req.Name)
	req.FPS = clampFPS(req.FPS)
	req.Width = clampDim(req.Width, 1920, 7680)
	req.Height = clampDim(req.Height, 1080, 4320)
	if req.Tracks == nil {
		req.Tracks = []models.StudioTrack{}
	}
}

func clampProjectName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "Untitled project"
	}
	if len(name) > 200 {
		return name[:200]
	}
	return name
}

func clampFPS(fps float64) float64 {
	if fps <= 0 {
		return 30
	}
	if fps > 240 {
		return 240
	}
	return fps
}

func clampDim(v, fallback, max int) int {
	if v <= 0 {
		return fallback
	}
	if v > max {
		return max
	}
	return v
}

// --- retention ledger (MM22) ------------------------------------------------

// retentionOwner is the ledger owner for a Darkroom request. The studio always
// has a session (h.sessionID invents one when the header is missing), and a
// signed-in caller is the account, so rows move with the user on claim.
func (h *StudioHandler) retentionOwner(c *gin.Context, sessionID string) retention.Owner {
	o := retentionOwnerFor(c)
	if o.SessionID == "" {
		o.SessionID = firstNonEmpty(sessionID, h.sessionID(c))
	}
	return o
}

// registerRow records a studio_project / studio_asset row.
func (h *StudioHandler) registerRow(c *gin.Context, kind, id, projectID string, size int64) {
	retention.Default().Register(detachedCtx(c), retention.RegisterInput{
		Kind: kind, Locator: id, Owner: h.retentionOwner(c, ""), ProjectID: projectID, SizeBytes: size,
	})
}

// registerKey records a Darkroom source S3 object.
func (h *StudioHandler) registerKey(c *gin.Context, sessionID, key, parent, projectID string, size int64) {
	retention.Default().RegisterS3(detachedCtx(c), h.retentionOwner(c, sessionID), key, parent, "", projectID, size)
}

// enforceCaptionWordEdit (MM122 decision 3): emphasis is a Premium+ feature
// (Limits.CaptionWordEdit). The sanitizer cannot tell a crafted flag from an
// edited one, so the export enforces it: the burned-in cues of a caller
// (always the project owner: exports need project access) whose plan lacks
// the editor lose their emphasis. Retiming is UI-only (it changes nothing but
// timing). A tier system that is off passes through.
func enforceCaptionWordEdit(c *gin.Context, cfg *studioExportConfig) {
	if len(cfg.captions) == 0 {
		return
	}
	res, ok := middleware.ResolveTier(c)
	if !ok || res.Limits.CaptionWordEdit {
		return
	}
	cfg.captions = models.StripCaptionEmphasis(cfg.captions)
}

// applyAnonCaptionAllowlist (MM121, design §6.4): an anonymous caller gets
// three caption looks and the animations they use. A crafted body naming a
// locked look or animation is rewritten to the nearest allowed one before the
// save, so the export (which re-reads the stored style) can never render it.
// Signed-in callers (any plan) and a tier system that is off pass through.
func applyAnonCaptionAllowlist(c *gin.Context, st *models.StudioCaptionStyle) {
	if st == nil {
		return
	}
	res, ok := middleware.ResolveTier(c)
	if !ok || res.Tier != tiers.TierAnonymous {
		return
	}
	if changed := models.ApplyAnonCaptionAllowlist(st); len(changed) > 0 {
		log.Printf("studio: anonymous caption style downgraded: %s", strings.Join(changed, ", "))
	}
}
