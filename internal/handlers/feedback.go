package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/feedback"
	"github.com/mrrobotisreal/media_manipulator_api/internal/lab"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// MM164 tool feedback (docs/design/TOOL_FEEDBACK.md §5, ADR-0023). Mounted
// only when FEEDBACK_ENABLED=true (the UI hides every surface on 404):
//
//	PUT  /feedback/jobs/:jobId   {verdict, reasons?, body?, reply_email?, surface, locale, website?} -> 200 Feedback
//	GET  /feedback/jobs/:jobId   -> {feedback: Feedback|null}
//	POST /feedback/general       {general_kind, body, reply_email?, page_path, locale, surface?, website?} -> 201 {id}
//
// and on the /api/admin group (feedback_admin.go). Everyone may answer, guests
// included (keyed by X-MM-Session-ID). A job answer needs the caller to own the
// job (ownership.go's rule: the account, or the guest session of a job with no
// account owner); anyone else gets the same 404 a missing job gets. The job's
// tool, mode, media kind, status, error class, duration and size bucket are
// copied by the server, never read from the body. A nil store answers 503. No
// server analytics: the UI emits the feedback_* events (MM166); the store
// writes the tool_feedback_received outbox row.

// FeedbackStore is the slice of *telemetry.Store the feedback routes use.
type FeedbackStore interface {
	JobRecordSource
	FeedbackJobRow(ctx context.Context, jobID string) (telemetry.FeedbackJobRow, bool, error)
	JobFeedbackFor(ctx context.Context, jobID, userID, sessionID string) (*telemetry.ToolFeedback, error)
	UpsertJobFeedback(ctx context.Context, in telemetry.JobFeedbackUpsert) (*telemetry.ToolFeedback, bool, error)
	InsertGeneralFeedback(ctx context.Context, in telemetry.GeneralFeedbackInsert) (*telemetry.ToolFeedback, error)
	AdminListFeedback(ctx context.Context, f telemetry.FeedbackFilter, cur *telemetry.FeedbackCursor) ([]telemetry.AdminFeedback, error)
	AdminPatchFeedback(ctx context.Context, id string, p telemetry.FeedbackPatch) (*telemetry.ToolFeedback, error)
	FeedbackSummary(ctx context.Context, days int, now time.Time) (*telemetry.FeedbackSummary, error)
}

// FeedbackHandler serves /api/feedback and /api/admin/feedback.
type FeedbackHandler struct {
	store   FeedbackStore
	jobs    *services.JobManager
	enabled bool
	logger  *slog.Logger
	now     func() time.Time
}

// NewFeedbackHandler builds the handler. store may be nil (every route 503);
// jobs may be nil (then only the durable job row is consulted).
func NewFeedbackHandler(cfg *config.Config, store FeedbackStore, jobs *services.JobManager, logger *slog.Logger) *FeedbackHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &FeedbackHandler{store: store, jobs: jobs, enabled: cfg.Feedback.Enabled, logger: logger, now: time.Now}
}

// Enabled reports whether FEEDBACK_ENABLED is on (nil = off).
func (h *FeedbackHandler) Enabled() bool { return h != nil && h.enabled }

// RegisterFeedbackRoutes mounts the user routes, only when FEEDBACK_ENABLED. A
// nil handler mounts nothing.
func RegisterFeedbackRoutes(r gin.IRouter, h *FeedbackHandler) {
	if !h.Enabled() {
		return
	}
	g := r.Group("/feedback")
	g.PUT("/jobs/:jobId", h.PutJob)
	g.GET("/jobs/:jobId", h.GetJob)
	g.POST("/general", h.General)
}

// Paths of the rate-limited feedback writes (cmd/api route table).
const (
	FeedbackJobsPathPrefix = "/api/feedback/jobs/"
	FeedbackGeneralPath    = "/api/feedback/general"
)

// IsFeedbackJobPath reports whether path is /api/feedback/jobs/<one segment>.
func IsFeedbackJobPath(path string) bool {
	rest, ok := strings.CutPrefix(path, FeedbackJobsPathPrefix)
	return ok && rest != "" && !strings.Contains(rest, "/")
}

const (
	feedbackBodyMaxBytes   = 16 * 1024
	feedbackSessionMax     = 128
	feedbackUnavailableMsg = "Feedback is temporarily unavailable"
)

func (h *FeedbackHandler) ready(c *gin.Context) bool {
	if h == nil || h.store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "feedback_unavailable", "message": feedbackUnavailableMsg})
		return false
	}
	return true
}

func (h *FeedbackHandler) unavailable(c *gin.Context, what string, err error) {
	// Never the text, the email or an id: the error alone.
	h.logger.Warn("feedback: "+what+" failed", "error", err.Error())
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "feedback_unavailable", "message": feedbackUnavailableMsg})
}

func invalidFeedback(c *gin.Context, field, msg string, extra gin.H) {
	body := gin.H{"error": "invalid_feedback", "field": field, "message": msg}
	for k, v := range extra {
		body[k] = v
	}
	c.JSON(http.StatusUnprocessableEntity, body)
}

// feedbackViewer is who is answering: a signed-in account, or a guest session.
type feedbackViewer struct {
	userID  string
	session string
	tier    string
}

func feedbackViewerOf(c *gin.Context) feedbackViewer {
	var v feedbackViewer
	tier := ""
	if res, ok := middleware.ResolveTier(c); ok {
		tier = string(res.Tier)
		if res.User != nil {
			v.userID = res.User.ID
		}
	}
	if s := callerSession(c); s != "" && len(s) <= feedbackSessionMax && utf8.ValidString(s) {
		v.session = s
	}
	v.tier = feedback.StoredTier(tier, v.userID != "")
	return v
}

// --- DTO ----------------------------------------------------------------------

// feedbackJSON is the viewer's own record (PUT/GET /api/feedback/jobs/:jobId).
// It carries no inbox status, admin note or identity.
type feedbackJSON struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	JobID      *string  `json:"job_id"`
	Verdict    *string  `json:"verdict"`
	Reasons    []string `json:"reasons"`
	Body       *string  `json:"body"`
	ReplyEmail *string  `json:"reply_email"`
	Tool       *string  `json:"tool"`
	Surface    string   `json:"surface"`
	Locale     string   `json:"locale"`
	CreatedAt  string   `json:"created_at"`
	UpdatedAt  string   `json:"updated_at"`
}

func toFeedbackJSON(f *telemetry.ToolFeedback) *feedbackJSON {
	if f == nil {
		return nil
	}
	reasons := f.Reasons
	if reasons == nil {
		reasons = []string{}
	}
	return &feedbackJSON{
		ID: f.ID, Kind: f.Kind, JobID: strOrNil(f.JobID), Verdict: strOrNil(f.Verdict), Reasons: reasons,
		Body: strOrNil(f.Body), ReplyEmail: strOrNil(f.ReplyEmail), Tool: strOrNil(f.Tool), Surface: f.Surface,
		Locale: f.Locale, CreatedAt: timeRFC(f.CreatedAt), UpdatedAt: timeRFC(f.UpdatedAt),
	}
}

// --- job ownership and facts ----------------------------------------------------

// requireFeedbackJob answers 404 unless the caller owns the job (ownership.go:
// the durable record merged with the in-memory owner map, then ownsRecord).
// Lab jobs are never answerable (MM138: Lab stays out of every product
// surface). A caller with no identity at all also gets the 404.
func (h *FeedbackHandler) requireFeedbackJob(c *gin.Context, jobID string, v feedbackViewer) bool {
	if v.userID == "" && v.session == "" {
		denyJobAccess(c)
		return false
	}
	rec, err := h.store.JobRecord(c.Request.Context(), jobID)
	if err != nil {
		h.unavailable(c, "job lookup", err)
		return false
	}
	rec = mergeJobOwner(rec, h.jobs, jobID)
	if lab.IsLabTool(rec.Tool) || lab.IsLabTool(rec.Mode) || !ownsRecord(rec, v.userID, v.session) {
		denyJobAccess(c)
		return false
	}
	return true
}

// jobFacts copies the job's facts. The in-memory job (authoritative while the
// API runs; the durable row is written asynchronously, so it can still say
// "processing" right after the result arrives) wins for status, error,
// duration and input size; the durable row fills what memory no longer has.
func (h *FeedbackHandler) jobFacts(ctx context.Context, jobID string) (telemetry.FeedbackJobFacts, bool, error) {
	var f telemetry.FeedbackJobFacts
	var errMsg string
	var inputBytes int64
	found := false
	if h.jobs != nil {
		if job, err := h.jobs.GetJob(jobID); err == nil && job != nil {
			found = true
			f.Status, errMsg, f.Mode = string(job.Status), job.Error, job.Mode
			inputBytes = job.OriginalFile.Size
			if job.CompletedAt != nil && !job.CreatedAt.IsZero() {
				ms := max(int(job.CompletedAt.Sub(job.CreatedAt).Milliseconds()), 0)
				f.DurationMS = &ms
			}
			if mf, ok := h.jobs.JobFactsOf(jobID); ok {
				f.Tool, f.MediaKind = mf.Tool, mf.MediaKind
				if mf.Mode != "" {
					f.Mode = mf.Mode
				}
			}
		}
	}
	row, ok, err := h.store.FeedbackJobRow(ctx, jobID)
	if err != nil {
		return f, false, err
	}
	if ok {
		if !found {
			f.Status, errMsg, f.DurationMS = row.Status, row.ErrorMessage, row.DurationMS
		}
		if f.Tool == "" {
			f.Tool = row.Tool
		}
		if f.Mode == "" {
			f.Mode = row.Mode
		}
		if f.MediaKind == "" {
			f.MediaKind = row.MediaKind
		}
		if inputBytes <= 0 {
			inputBytes = row.InputBytes
		}
		found = true
	}
	if errMsg == "" && ok {
		errMsg = row.ErrorMessage
	}
	f.ErrorCode = feedback.ErrorCode(f.Status, errMsg)
	f.InputSizeBucket = feedback.SizeBucket(inputBytes)
	f.Tool, f.Mode, f.MediaKind = clip(f.Tool, 64), clip(f.Mode, 64), clip(f.MediaKind, 16)
	return f, found, nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// --- PUT / GET /api/feedback/jobs/:jobId -----------------------------------------

type feedbackPutBody struct {
	Verdict    string    `json:"verdict"`
	Reasons    *[]string `json:"reasons"`
	Body       *string   `json:"body"`
	ReplyEmail *string   `json:"reply_email"`
	Surface    string    `json:"surface"`
	Locale     string    `json:"locale"`
	// Website is the honeypot: a field humans never see.
	Website string `json:"website"`
}

// validateFeedbackPut turns the body into a JobFeedbackUpsert (job, identity
// and facts are filled by the caller). It writes the 422 itself.
func validateFeedbackPut(c *gin.Context, b feedbackPutBody, signedIn bool) (telemetry.JobFeedbackUpsert, bool) {
	var out telemetry.JobFeedbackUpsert
	if !feedback.IsVerdict(b.Verdict) {
		invalidFeedback(c, "verdict", "verdict must be up, down or failed", nil)
		return out, false
	}
	out.Verdict = b.Verdict
	if b.Reasons != nil {
		rs, bad, ok := feedback.NormalizeReasons(b.Verdict, *b.Reasons)
		if !ok {
			invalidFeedback(c, "reasons", "a reason is not allowed for this verdict", gin.H{"reason": bad})
			return out, false
		}
		out.Reasons, out.SetReasons = rs, true
	}
	if b.Body != nil {
		body := feedback.NormalizeBody(*b.Body)
		if body.TooLong() {
			invalidFeedback(c, "body", "Feedback is at most 1000 characters", gin.H{"max": feedback.BodyMax})
			return out, false
		}
		out.Body, out.SetBody = body.Text, true
	}
	if b.ReplyEmail != nil && !signedIn {
		email, ok := feedback.NormalizeEmail(*b.ReplyEmail)
		if !ok {
			invalidFeedback(c, "reply_email", "reply_email must be an email address", nil)
			return out, false
		}
		out.ReplyEmail, out.SetReplyEmail = email, true
	}
	if !feedback.IsResultSurface(b.Surface) {
		invalidFeedback(c, "surface", "surface must be result, studio_export, photo_export, vector_export or failed", nil)
		return out, false
	}
	out.Surface = b.Surface
	if out.Locale = normalizeReviewLocale(b.Locale); out.Locale == "" {
		invalidFeedback(c, "locale", "locale must be a language tag", nil)
		return out, false
	}
	return out, true
}

// PutJob handles PUT /api/feedback/jobs/:jobId (create or change the viewer's
// answer for one result).
//
//	200 Feedback
//	404 {"error":"Job not found"}             not the caller's job (or no such job)
//	422 {"error":"invalid_feedback","field"}  verdict, reasons, body, reply_email, surface, locale
//	422 {"error":"verdict_mismatch","job_status"}  failed needs a failed job; up/down a completed one
//
// A filled honeypot (website) answers 200 with an unsaved echo.
func (h *FeedbackHandler) PutJob(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	jobID := strings.TrimSpace(c.Param("jobId"))
	var b feedbackPutBody
	if !readFeedbackBody(c, &b) {
		return
	}
	v := feedbackViewerOf(c)
	if strings.TrimSpace(b.Website) != "" {
		h.honeypotEcho(c, jobID, b)
		return
	}
	in, ok := validateFeedbackPut(c, b, v.userID != "")
	if !ok {
		return
	}
	if !reviewJobIDRe.MatchString(jobID) {
		denyJobAccess(c)
		return
	}
	if !h.requireFeedbackJob(c, jobID, v) {
		return
	}
	facts, found, err := h.jobFacts(c.Request.Context(), jobID)
	if err != nil {
		h.unavailable(c, "job facts", err)
		return
	}
	if !found || !feedback.VerdictFitsJob(in.Verdict, facts.Status) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "verdict_mismatch", "job_status": facts.Status,
			"message": "failed is for a failed job; up and down are for a completed one"})
		return
	}
	in.JobID, in.UserID, in.Tier, in.Facts = jobID, v.userID, v.tier, facts
	if v.userID == "" {
		in.SessionID = v.session
	}
	rec, _, err := h.store.UpsertJobFeedback(c.Request.Context(), in)
	if err != nil {
		h.unavailable(c, "save", err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, toFeedbackJSON(rec))
}

// honeypotEcho answers a bot exactly like a save, storing nothing.
func (h *FeedbackHandler) honeypotEcho(c *gin.Context, jobID string, b feedbackPutBody) {
	now := h.now().UTC()
	echo := &telemetry.ToolFeedback{ID: uuid.NewString(), Kind: feedback.KindResult, JobID: clip(jobID, 64),
		Verdict: clip(b.Verdict, 16), Reasons: []string{}, Surface: clip(b.Surface, 32), Locale: clip(b.Locale, 16),
		CreatedAt: now, UpdatedAt: now}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, toFeedbackJSON(echo))
}

// GetJob handles GET /api/feedback/jobs/:jobId.
//
//	200 {"feedback": Feedback|null}   (a reopened result shows the saved vote)
//	404 not the caller's job
func (h *FeedbackHandler) GetJob(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	jobID := strings.TrimSpace(c.Param("jobId"))
	v := feedbackViewerOf(c)
	if !reviewJobIDRe.MatchString(jobID) {
		denyJobAccess(c)
		return
	}
	if !h.requireFeedbackJob(c, jobID, v) {
		return
	}
	sess := ""
	if v.userID == "" {
		sess = v.session
	}
	rec, err := h.store.JobFeedbackFor(c.Request.Context(), jobID, v.userID, sess)
	if err != nil {
		h.unavailable(c, "read", err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"feedback": toFeedbackJSON(rec)})
}

// --- POST /api/feedback/general ---------------------------------------------------

type feedbackGeneralBody struct {
	GeneralKind string  `json:"general_kind"`
	Body        string  `json:"body"`
	ReplyEmail  *string `json:"reply_email"`
	PagePath    string  `json:"page_path"`
	Locale      string  `json:"locale"`
	// Surface is the entry the box was opened from: footer (default) or account.
	Surface string `json:"surface"`
	Website string `json:"website"`
}

// General handles POST /api/feedback/general (the "Send feedback" box).
//
//	201 {"id"}
//	422 {"error":"invalid_feedback","field"}  general_kind, body (10-1000), reply_email, page_path, locale, surface
//
// A filled honeypot answers 201 with a fresh id and stores nothing. The reply
// email is kept for guests only; a signed-in author is reachable through the
// account.
func (h *FeedbackHandler) General(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var b feedbackGeneralBody
	if !readFeedbackBody(c, &b) {
		return
	}
	if strings.TrimSpace(b.Website) != "" {
		c.JSON(http.StatusCreated, gin.H{"id": uuid.NewString()})
		return
	}
	v := feedbackViewerOf(c)
	if !feedback.IsGeneralKind(b.GeneralKind) {
		invalidFeedback(c, "general_kind", "general_kind must be idea, problem or other", nil)
		return
	}
	body := feedback.NormalizeBody(b.Body)
	if body.Runes < feedback.GeneralBodyMin || body.TooLong() {
		invalidFeedback(c, "body", "Feedback is 10 to 1000 characters", gin.H{"min": feedback.GeneralBodyMin, "max": feedback.BodyMax})
		return
	}
	in := telemetry.GeneralFeedbackInsert{GeneralKind: b.GeneralKind, Body: body.Text, HasLink: body.HasLink,
		UserID: v.userID, Tier: v.tier}
	if v.userID == "" {
		in.SessionID = v.session
		if b.ReplyEmail != nil {
			email, ok := feedback.NormalizeEmail(*b.ReplyEmail)
			if !ok {
				invalidFeedback(c, "reply_email", "reply_email must be an email address", nil)
				return
			}
			in.ReplyEmail = email
		}
	}
	path, ok := feedback.NormalizePagePath(b.PagePath)
	if !ok {
		invalidFeedback(c, "page_path", "page_path must be a site path", nil)
		return
	}
	in.PagePath = path
	if in.Locale = normalizeReviewLocale(b.Locale); in.Locale == "" {
		invalidFeedback(c, "locale", "locale must be a language tag", nil)
		return
	}
	in.Surface = strings.TrimSpace(b.Surface)
	if in.Surface == "" {
		in.Surface = feedback.SurfaceFooter
	}
	if !feedback.IsGeneralSurface(in.Surface) {
		invalidFeedback(c, "surface", "surface must be footer or account", nil)
		return
	}
	rec, err := h.store.InsertGeneralFeedback(c.Request.Context(), in)
	if err != nil {
		h.unavailable(c, "save general", err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"id": rec.ID})
}

// readFeedbackBody reads a bounded JSON body (413 over 16 KiB, 400 on bad JSON).
func readFeedbackBody(c *gin.Context, v any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, feedbackBodyMaxBytes)
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "feedback_too_large", "maxBytes": feedbackBodyMaxBytes})
			return false
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return false
	}
	if err := json.Unmarshal(raw, v); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return false
	}
	return true
}
