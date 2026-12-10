package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/reviews"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// MM149 reviews (docs/design/REVIEWS.md §6, ADR-0022). User and public routes
// under /api/reviews, mounted only when REVIEWS_ENABLED=true (the UI hides
// every surface on 404):
//
//	GET    /reviews/me             {review, prompt, qualification}
//	PUT    /reviews/me             create or edit -> 200 Review
//	DELETE /reviews/me             soft delete -> 204
//	POST   /reviews/prompt-events  {action, surface, job_id?} -> 204 (ladder)
//	GET    /reviews/featured       public: {reviews: PublicReview[], total_featured}
//
// and the first product-data admin group under /api/admin (reviews_admin.go),
// mounted whenever API_ADMIN_EMAILS is set. A nil store answers 503. No server
// analytics: the UI emits the review_* events (MM151).

// ReviewStore is the slice of *telemetry.Store the review routes use.
type ReviewStore interface {
	ReviewForUser(ctx context.Context, userID string) (*telemetry.Review, error)
	UpsertReview(ctx context.Context, in telemetry.ReviewUpsert) (*telemetry.Review, bool, error)
	SoftDeleteReview(ctx context.Context, userID string) (bool, error)
	FeaturedReviews(ctx context.Context, locale string, limit int) ([]telemetry.Review, int, error)
	ReviewQualification(ctx context.Context, userID string) (reviews.Qualification, error)
	PromptState(ctx context.Context, userID string) (reviews.PromptState, error)
	ApplyPromptEvent(ctx context.Context, userID, action, surface string, now time.Time) (reviews.PromptState, bool, error)
	AdminListReviews(ctx context.Context, f telemetry.ReviewFilter, cur *telemetry.ReviewCursor) ([]telemetry.AdminReview, error)
	AdminPatchReview(ctx context.Context, id string, p telemetry.ReviewPatch, moderator string) (*telemetry.Review, error)
	ReviewSummary(ctx context.Context, lifetimeMax int) (*telemetry.ReviewSummary, error)
}

// ReviewHandler serves /api/reviews and /api/admin/reviews.
type ReviewHandler struct {
	store      ReviewStore
	enabled    bool
	thresholds reviews.Thresholds
	marqueeMin int
	admins     *middleware.AdminEmails
	logger     *slog.Logger
	now        func() time.Time
}

// NewReviewHandler builds the handler. store may be nil (every route 503).
func NewReviewHandler(cfg *config.Config, store ReviewStore, admins *middleware.AdminEmails, logger *slog.Logger) *ReviewHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &ReviewHandler{
		store:      store,
		enabled:    cfg.Reviews.Enabled,
		thresholds: reviews.ThresholdsFrom(cfg.Reviews),
		marqueeMin: cfg.Reviews.MarqueeMin,
		admins:     admins,
		logger:     logger,
		now:        time.Now,
	}
}

// Enabled reports whether REVIEWS_ENABLED is on (nil = off).
func (h *ReviewHandler) Enabled() bool { return h != nil && h.enabled }

// RegisterReviewRoutes mounts the user and public routes, only when
// REVIEWS_ENABLED. A nil handler mounts nothing.
func RegisterReviewRoutes(r gin.IRouter, h *ReviewHandler) {
	if !h.Enabled() {
		return
	}
	g := r.Group("/reviews")
	g.GET("/me", h.GetMine)
	g.PUT("/me", h.PutMine)
	g.DELETE("/me", h.DeleteMine)
	g.POST("/prompt-events", h.PromptEvent)
	g.GET("/featured", h.Featured)
}

// Paths of the rate-limited review writes (cmd/api route table).
const (
	ReviewsMePath           = "/api/reviews/me"
	ReviewsPromptEventsPath = "/api/reviews/prompt-events"
)

const (
	reviewBodyMaxBytes   = 8 * 1024
	reviewFeaturedMax    = 48
	reviewFeaturedDef    = 24
	reviewFeaturedCache  = "public, s-maxage=300"
	reviewDefaultLocale  = "en"
	reviewUnavailableMsg = "Reviews are temporarily unavailable"
)

var (
	reviewLocaleRe = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]{2,8}){0,2}$`)
	reviewToolRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	reviewJobIDRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// normalizeReviewLocale lowercases a BCP-47-ish tag ("pt-BR" -> "pt-br");
// "" when it is not one.
func normalizeReviewLocale(s string) string {
	s = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(s, "_", "-")))
	if len(s) > 16 || !reviewLocaleRe.MatchString(s) {
		return ""
	}
	return s
}

func (h *ReviewHandler) ready(c *gin.Context) bool {
	if h == nil || h.store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "reviews_unavailable", "message": reviewUnavailableMsg})
		return false
	}
	return true
}

func (h *ReviewHandler) unavailable(c *gin.Context, what string, err error) {
	h.logger.Warn("reviews: "+what+" failed", "error", err.Error())
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "reviews_unavailable", "message": reviewUnavailableMsg})
}

// reviewCaller is the signed-in, synced caller.
type reviewCaller struct {
	res       middleware.TierResolution
	principal *middleware.Principal
}

func (h *ReviewHandler) caller(c *gin.Context) (*reviewCaller, bool) {
	p, signedIn := middleware.PrincipalFrom(c)
	res, ok := middleware.ResolveTier(c)
	if !signedIn || p == nil || !ok || res.User == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "sign_in_required", "message": "Sign in to review Media Manipulator"})
		return nil, false
	}
	return &reviewCaller{res: res, principal: p}, true
}

// tierAtSubmit is the plan recorded on the review (free|premium|pro). The
// operator tier is never stored: it falls back to the account's own plan.
func tierAtSubmit(res middleware.TierResolution) string {
	t := res.Tier
	if t == tiers.TierOperator {
		t = tiers.Resolve(true, res.User)
	}
	switch t {
	case tiers.TierPremium, tiers.TierPro:
		return string(t)
	}
	return string(tiers.TierFree)
}

// --- DTOs -------------------------------------------------------------------

// reviewJSON is the author's own review (GET/PUT /api/reviews/me).
type reviewJSON struct {
	ID            string  `json:"id"`
	Rating        int     `json:"rating"`
	Body          *string `json:"body"`
	Locale        string  `json:"locale"`
	Tool          *string `json:"tool"`
	JobID         *string `json:"job_id"`
	DisplayMode   string  `json:"display_mode"`
	DisplayName   *string `json:"display_name"`
	Role          *string `json:"role"`
	TierAtSubmit  string  `json:"tier_at_submit"`
	ConsentPublic bool    `json:"consent_public"`
	Status        string  `json:"status"`
	RejectReason  *string `json:"reject_reason"`
	Featured      bool    `json:"featured"`
	Source        string  `json:"source"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
	EditedAt      *string `json:"edited_at"`
}

func strOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func timeRFC(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func timeOrNil(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := timeRFC(*t)
	return &s
}

func toReviewJSON(r *telemetry.Review) *reviewJSON {
	if r == nil {
		return nil
	}
	return &reviewJSON{
		ID: r.ID, Rating: r.Rating, Body: strOrNil(r.Body), Locale: r.Locale, Tool: strOrNil(r.Tool),
		JobID: strOrNil(r.JobID), DisplayMode: r.DisplayMode, DisplayName: strOrNil(r.DisplayName),
		Role: strOrNil(r.Role), TierAtSubmit: r.TierAtSubmit, ConsentPublic: r.ConsentPublic, Status: r.Status,
		RejectReason: strOrNil(r.RejectReason), Featured: r.Featured, Source: r.Source,
		CreatedAt: timeRFC(r.CreatedAt), UpdatedAt: timeRFC(r.UpdatedAt), EditedAt: timeOrNil(r.EditedAt),
	}
}

// PublicReview is one marquee card. It carries no user id, email, job id or
// tier source: only what the card renders. display_name null = Anonymous;
// tier is the plan at the time of the review; id seeds the monogram hue.
type PublicReview struct {
	ID          string  `json:"id"`
	Rating      int     `json:"rating"`
	Body        string  `json:"body"`
	Locale      string  `json:"locale"`
	Tool        *string `json:"tool"`
	DisplayName *string `json:"display_name"`
	Role        *string `json:"role"`
	Tier        string  `json:"tier"`
	CreatedAt   string  `json:"created_at"`
}

func toPublicReview(r telemetry.Review) PublicReview {
	return PublicReview{
		ID: r.ID, Rating: r.Rating, Body: r.Body, Locale: r.Locale, Tool: strOrNil(r.Tool),
		DisplayName: strOrNil(r.DisplayName), Role: strOrNil(r.Role), Tier: r.TierAtSubmit, CreatedAt: timeRFC(r.CreatedAt),
	}
}

type promptJSON struct {
	Eligible       bool    `json:"eligible"`
	Reason         string  `json:"reason"`
	NextEligibleAt *string `json:"next_eligible_at"`
}

type qualificationJSON struct {
	CompletedJobs   int `json:"completed_jobs"`
	DistinctDays    int `json:"distinct_days"`
	AccountAgeHours int `json:"account_age_hours"`
}

type reviewsMeJSON struct {
	Review        *reviewJSON       `json:"review"`
	Prompt        promptJSON        `json:"prompt"`
	Qualification qualificationJSON `json:"qualification"`
}

// --- user routes ------------------------------------------------------------

// GetMine handles GET /api/reviews/me.
//
//	200 {"review": Review|null,
//	     "prompt": {"eligible", "reason", "next_eligible_at"},
//	     "qualification": {"completed_jobs", "distinct_days", "account_age_hours"}}
func (h *ReviewHandler) GetMine(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	who, ok := h.caller(c)
	if !ok {
		return
	}
	ctx, uid := c.Request.Context(), who.res.User.ID
	rev, err := h.store.ReviewForUser(ctx, uid)
	if err != nil {
		h.unavailable(c, "read review", err)
		return
	}
	qual, err := h.store.ReviewQualification(ctx, uid)
	if err != nil {
		h.unavailable(c, "qualification", err)
		return
	}
	state, err := h.store.PromptState(ctx, uid)
	if err != nil {
		h.unavailable(c, "prompt state", err)
		return
	}
	now := h.now()
	d := reviews.Decide(reviews.Input{
		EmailVerified:    who.principal.EmailVerified,
		AccountCreatedAt: who.res.User.CreatedAt,
		PaidTier:         reviews.IsPaidTier(string(who.res.Tier)),
		HasReview:        rev != nil,
		Qual:             qual,
		State:            state,
		Now:              now,
	}, h.thresholds)
	age := int(now.Sub(who.res.User.CreatedAt) / time.Hour)
	if age < 0 {
		age = 0
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, reviewsMeJSON{
		Review:        toReviewJSON(rev),
		Prompt:        promptJSON{Eligible: d.Eligible, Reason: d.Reason, NextEligibleAt: timeOrNil(d.NextEligibleAt)},
		Qualification: qualificationJSON{CompletedJobs: qual.CompletedJobs, DistinctDays: qual.DistinctDays, AccountAgeHours: age},
	})
}

type reviewPutBody struct {
	Rating        int     `json:"rating"`
	Body          *string `json:"body"`
	Tool          *string `json:"tool"`
	JobID         *string `json:"job_id"`
	DisplayMode   string  `json:"display_mode"`
	Role          *string `json:"role"`
	ConsentPublic *bool   `json:"consent_public"`
	Locale        string  `json:"locale"`
	Source        string  `json:"source"`
}

func invalidReview(c *gin.Context, field, msg string, extra gin.H) {
	body := gin.H{"error": "invalid_review", "field": field, "message": msg}
	for k, v := range extra {
		body[k] = v
	}
	c.JSON(http.StatusUnprocessableEntity, body)
}

func readReviewBody(c *gin.Context, v any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, reviewBodyMaxBytes)
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "review_too_large", "maxBytes": reviewBodyMaxBytes})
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

// validateReviewPut turns the body into a ReviewUpsert (identity fields are
// filled by the caller). It writes the 422 itself.
func validateReviewPut(c *gin.Context, b reviewPutBody) (telemetry.ReviewUpsert, bool) {
	var out telemetry.ReviewUpsert
	if b.Rating < 1 || b.Rating > 5 {
		invalidReview(c, "rating", "rating must be 1 to 5", nil)
		return out, false
	}
	out.Rating = b.Rating
	if b.Body != nil {
		res := reviews.NormalizeBody(*b.Body)
		if res.TooShort || res.TooLong {
			invalidReview(c, "body", "A review is 20 to 500 characters (or leave it empty to rate only)",
				gin.H{"min": reviews.BodyMin, "max": reviews.BodyMax})
			return out, false
		}
		out.Body, out.HasLink = res.Body, res.HasLink
	}
	if b.Tool != nil && strings.TrimSpace(*b.Tool) != "" {
		t := strings.TrimSpace(*b.Tool)
		if !reviewToolRe.MatchString(t) {
			invalidReview(c, "tool", "tool must be a tool id", nil)
			return out, false
		}
		out.Tool = t
	}
	if b.JobID != nil && strings.TrimSpace(*b.JobID) != "" {
		j := strings.TrimSpace(*b.JobID)
		if !reviewJobIDRe.MatchString(j) {
			invalidReview(c, "job_id", "job_id must be a job id", nil)
			return out, false
		}
		out.JobID = j
	}
	mode := strings.TrimSpace(b.DisplayMode)
	if mode == "" {
		mode = reviews.DisplayNameInitial
	}
	if !reviews.IsDisplayMode(mode) {
		invalidReview(c, "display_mode", "display_mode must be name_initial, first_name or anonymous", nil)
		return out, false
	}
	out.DisplayMode = mode
	if b.Role != nil {
		role, ok := reviews.NormalizeRole(*b.Role)
		if !ok {
			invalidReview(c, "role", "role is at most 40 characters", gin.H{"max": reviews.RoleMax})
			return out, false
		}
		out.Role = role
		if reviews.HasLink(role) {
			out.HasLink = true
		}
	}
	if b.ConsentPublic == nil {
		invalidReview(c, "consent_public", "consent_public is required", nil)
		return out, false
	}
	out.ConsentPublic = *b.ConsentPublic
	if out.Locale = normalizeReviewLocale(b.Locale); out.Locale == "" {
		invalidReview(c, "locale", "locale must be a language tag", nil)
		return out, false
	}
	if !reviews.IsSurface(b.Source) {
		invalidReview(c, "source", "source must be result, studio_export, photo_export, vector_export, account or link", nil)
		return out, false
	}
	out.Source = b.Source
	return out, true
}

// fullNameFor is the name the display snapshot is rendered from: the account's
// display_name, else the Firebase profile name.
func fullNameFor(who *reviewCaller) string {
	if n := strings.TrimSpace(who.res.User.DisplayName); n != "" {
		return n
	}
	if who.principal.Claims != nil {
		if n, ok := who.principal.Claims["name"].(string); ok {
			return n
		}
	}
	return ""
}

// PutMine handles PUT /api/reviews/me (create or edit).
//
//	body {rating 1-5, body?, tool?, job_id?, display_mode, role?, consent_public, locale, source}
//	200  Review (status pending, or private without consent or text)
//	403  {"error":"review_requires_verified_email"} | {"error":"review_requires_usage"} (0 completed jobs)
//	422  {"error":"invalid_review","field":...}
//
// An edit returns any status to pending/private and clears featured. On
// create only, the review_submitted outbox row is written in the same
// transaction (no text, no identity).
func (h *ReviewHandler) PutMine(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	who, ok := h.caller(c)
	if !ok {
		return
	}
	if !who.principal.EmailVerified {
		c.JSON(http.StatusForbidden, gin.H{"error": "review_requires_verified_email", "message": "Verify your email address to post a review"})
		return
	}
	var b reviewPutBody
	if !readReviewBody(c, &b) {
		return
	}
	in, ok := validateReviewPut(c, b)
	if !ok {
		return
	}
	ctx, uid := c.Request.Context(), who.res.User.ID
	qual, err := h.store.ReviewQualification(ctx, uid)
	if err != nil {
		h.unavailable(c, "qualification", err)
		return
	}
	if qual.CompletedJobs < 1 {
		c.JSON(http.StatusForbidden, gin.H{"error": "review_requires_usage", "message": "Finish at least one job before reviewing, so your review says what you used"})
		return
	}
	in.UserID = uid
	in.DisplayName = reviews.DisplayName(in.DisplayMode, fullNameFor(who))
	in.TierAtSubmit = tierAtSubmit(who.res)
	in.IsStaff = who.res.Tier == tiers.TierOperator || h.admins.Contains(who.principal.Email)
	rev, _, err := h.store.UpsertReview(ctx, in)
	if err != nil {
		h.unavailable(c, "save review", err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, toReviewJSON(rev))
}

// DeleteMine handles DELETE /api/reviews/me: 204 (soft delete; idempotent).
func (h *ReviewHandler) DeleteMine(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	who, ok := h.caller(c)
	if !ok {
		return
	}
	if _, err := h.store.SoftDeleteReview(c.Request.Context(), who.res.User.ID); err != nil {
		h.unavailable(c, "delete review", err)
		return
	}
	c.Status(http.StatusNoContent)
}

type promptEventBody struct {
	Action  string `json:"action"`
	Surface string `json:"surface"`
	JobID   string `json:"job_id"`
}

// PromptEvent handles POST /api/reviews/prompt-events.
//
//	body {action: shown|not_now|never|abandoned, surface, job_id?}
//	204  applied (design §3.3; a shown within 12 h is ignored)
//	422  {"error":"invalid_prompt_event","field":...}
func (h *ReviewHandler) PromptEvent(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	who, ok := h.caller(c)
	if !ok {
		return
	}
	var b promptEventBody
	if !readReviewBody(c, &b) {
		return
	}
	if !reviews.IsClientAction(b.Action) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_prompt_event", "field": "action"})
		return
	}
	if !reviews.IsSurface(b.Surface) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_prompt_event", "field": "surface"})
		return
	}
	if _, _, err := h.store.ApplyPromptEvent(c.Request.Context(), who.res.User.ID, b.Action, b.Surface, h.now().UTC()); err != nil {
		h.unavailable(c, "prompt event", err)
		return
	}
	c.Status(http.StatusNoContent)
}

// Featured handles GET /api/reviews/featured?locale=&limit= (public).
//
//	200 {"reviews": PublicReview[], "total_featured": N}  Cache-Control: public, s-maxage=300
func (h *ReviewHandler) Featured(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	locale := normalizeReviewLocale(c.Query("locale"))
	if locale == "" {
		locale = reviewDefaultLocale
	}
	limit := reviewFeaturedDef
	if v, err := strconv.Atoi(c.Query("limit")); err == nil && v > 0 {
		limit = v
	}
	if limit > reviewFeaturedMax {
		limit = reviewFeaturedMax
	}
	rows, total, err := h.store.FeaturedReviews(c.Request.Context(), locale, limit)
	if err != nil {
		h.unavailable(c, "featured", err)
		return
	}
	out := make([]PublicReview, 0, len(rows))
	for _, r := range rows {
		out = append(out, toPublicReview(r))
	}
	c.Header("Cache-Control", reviewFeaturedCache)
	c.JSON(http.StatusOK, gin.H{"reviews": out, "total_featured": total})
}
