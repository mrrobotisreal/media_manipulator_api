package handlers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// MM149: the first product-data admin group (design REVIEWS.md §6 D4). Every
// route sits behind middleware.RequireAdminEmail (a verified Firebase email on
// API_ADMIN_EMAILS; everyone else gets the router's own 404) and the group's
// own rate bucket, both installed by cmd/api. Future admin screens add their
// routes to the same group.
//
//	GET   /admin/reviews          ?status=&rating=&featured=&cursor=&limit=  keyset page
//	PATCH /admin/reviews/:id      {status?, reject_reason?, featured?, featured_rank?, locale?}
//	GET   /admin/reviews/summary  counts, featured, marquee_min, histogram, prompt ladder

// RegisterAdminReviewRoutes mounts the review moderation routes on the admin
// group. A nil handler mounts nothing. Independent of REVIEWS_ENABLED, so the
// admin UI (MM152) can be built and checked while collection is still dark.
func RegisterAdminReviewRoutes(admin gin.IRouter, h *ReviewHandler) {
	if h == nil {
		return
	}
	admin.GET("/reviews", h.AdminList)
	admin.GET("/reviews/summary", h.AdminSummary)
	admin.PATCH("/reviews/:id", h.AdminPatch)
}

const (
	adminReviewsDefLimit = 50
	adminReviewsMaxLimit = 100
)

// adminReviewJSON is a full review for moderation. author is set on list
// items and null on a PATCH answer.
type adminReviewJSON struct {
	reviewJSON
	UserID       string           `json:"user_id"`
	FeaturedRank *int             `json:"featured_rank"`
	IsStaff      bool             `json:"is_staff"`
	HasLink      bool             `json:"has_link"`
	ModeratedBy  *string          `json:"moderated_by"`
	ModeratedAt  *string          `json:"moderated_at"`
	Author       *adminAuthorJSON `json:"author"`
}

type adminAuthorJSON struct {
	Email         string `json:"email"`
	TierNow       string `json:"tier_now"`
	CompletedJobs int    `json:"completed_jobs"`
	SignupAt      string `json:"signup_at"`
}

func toAdminReviewJSON(r *telemetry.Review) adminReviewJSON {
	return adminReviewJSON{
		reviewJSON:   *toReviewJSON(r),
		UserID:       r.UserID,
		FeaturedRank: r.FeaturedRank,
		IsStaff:      r.IsStaff,
		HasLink:      r.HasLink,
		ModeratedBy:  strOrNil(r.ModeratedBy),
		ModeratedAt:  timeOrNil(r.ModeratedAt),
	}
}

// encodeReviewCursor / decodeReviewCursor: an opaque base64url of
// "<created_at RFC3339Nano>|<id>".
func encodeReviewCursor(r telemetry.Review) string {
	return base64.RawURLEncoding.EncodeToString([]byte(r.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + r.ID))
}

func decodeReviewCursor(s string) (*telemetry.ReviewCursor, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, false
	}
	at, id, ok := strings.Cut(string(raw), "|")
	if !ok {
		return nil, false
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return nil, false
	}
	if _, err := uuid.Parse(id); err != nil {
		return nil, false
	}
	return &telemetry.ReviewCursor{CreatedAt: t, ID: id}, true
}

func badAdminQuery(c *gin.Context, field string) {
	c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_query", "field": field})
}

// AdminList handles GET /api/admin/reviews.
//
//	200 {"reviews": [AdminReview + author{email, tier_now, completed_jobs, signup_at}], "next_cursor": string|null}
func (h *ReviewHandler) AdminList(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var f telemetry.ReviewFilter
	switch st := c.Query("status"); st {
	case "", telemetry.ReviewPending, telemetry.ReviewApproved, telemetry.ReviewRejected, telemetry.ReviewPrivate:
		f.Status = st
	default:
		badAdminQuery(c, "status")
		return
	}
	if v := c.Query("rating"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 5 {
			badAdminQuery(c, "rating")
			return
		}
		f.Rating = n
	}
	if v := c.Query("featured"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			badAdminQuery(c, "featured")
			return
		}
		f.Featured = &b
	}
	f.Limit = adminReviewsDefLimit
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			badAdminQuery(c, "limit")
			return
		}
		f.Limit = min(n, adminReviewsMaxLimit)
	}
	var cur *telemetry.ReviewCursor
	if v := c.Query("cursor"); v != "" {
		var ok bool
		if cur, ok = decodeReviewCursor(v); !ok {
			badAdminQuery(c, "cursor")
			return
		}
	}
	want := f.Limit
	f.Limit++ // one extra row says whether there is a next page
	rows, err := h.store.AdminListReviews(c.Request.Context(), f, cur)
	if err != nil {
		h.unavailable(c, "admin list", err)
		return
	}
	var next *string
	if len(rows) > want {
		rows = rows[:want]
		s := encodeReviewCursor(rows[want-1].Review)
		next = &s
	}
	out := make([]adminReviewJSON, 0, len(rows))
	for i := range rows {
		item := toAdminReviewJSON(&rows[i].Review)
		item.Author = &adminAuthorJSON{
			Email: rows[i].AuthorEmail, TierNow: rows[i].AuthorTierNow,
			CompletedJobs: rows[i].AuthorCompletedJobs, SignupAt: timeRFC(rows[i].AuthorSignupAt),
		}
		out = append(out, item)
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"reviews": out, "next_cursor": next})
}

// AdminPatch handles PATCH /api/admin/reviews/:id.
//
//	body {status?: pending|approved|rejected, reject_reason?, featured?, featured_rank?: int|null, locale?}
//	200  AdminReview (author null); moderated_by/at stamped
//	404  {"error":"review_not_found"}
//	422  {"error": "featured_requires_approved" | "reject_reason_required" | "not_publishable" | "invalid_status" | "invalid_patch", ...}
func (h *ReviewHandler) AdminPatch(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	if _, err := uuid.Parse(id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "review_not_found"})
		return
	}
	var raw map[string]json.RawMessage
	if !readReviewBody(c, &raw) {
		return
	}
	var p telemetry.ReviewPatch
	bad := func(field string) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_patch", "field": field})
	}
	for k, v := range raw {
		switch k {
		case "status", "reject_reason", "locale":
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				bad(k)
				return
			}
			switch k {
			case "status":
				p.Status = &s
			case "reject_reason":
				p.RejectReason = &s
			case "locale":
				if s = normalizeReviewLocale(s); s == "" {
					bad(k)
					return
				}
				p.Locale = &s
			}
		case "featured":
			var b bool
			if err := json.Unmarshal(v, &b); err != nil {
				bad(k)
				return
			}
			p.Featured = &b
		case "featured_rank":
			p.SetRank = true
			if !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				var n int
				if err := json.Unmarshal(v, &n); err != nil || n < 0 || n > 1_000_000 {
					bad(k)
					return
				}
				p.FeaturedRank = &n
			}
		default:
			bad(k)
			return
		}
	}
	if len(raw) == 0 {
		bad("body")
		return
	}
	r, err := h.store.AdminPatchReview(c.Request.Context(), id, p, middleware.AdminEmailFrom(c))
	switch {
	case errors.Is(err, telemetry.ErrReviewNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "review_not_found"})
	case errors.Is(err, telemetry.ErrReviewFeaturedNeedsApproved):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "featured_requires_approved", "message": "Only an approved review can be featured"})
	case errors.Is(err, telemetry.ErrReviewRejectNeedsReason):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "reject_reason_required",
			"allowed": []string{"spam", "personal_info", "off_topic", "abusive", "duplicate", "other"}})
	case errors.Is(err, telemetry.ErrReviewNotPublishable):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "not_publishable", "message": "Private feedback (no public consent or no text) cannot be approved"})
	case errors.Is(err, telemetry.ErrReviewBadStatus):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_status", "allowed": []string{"pending", "approved", "rejected"}})
	case err != nil:
		h.unavailable(c, "admin patch", err)
	default:
		c.JSON(http.StatusOK, toAdminReviewJSON(r))
	}
}

// AdminSummary handles GET /api/admin/reviews/summary.
//
//	200 {"counts_by_status": {pending, approved, rejected, private}, "featured": N, "marquee_min": 8,
//	     "rating_histogram": {"1".."5"}, "avg_rating_all": float|null,
//	     "prompt_state": {"shown_total", "opted_out", "capped"}}
func (h *ReviewHandler) AdminSummary(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	s, err := h.store.ReviewSummary(c.Request.Context(), h.thresholds.LifetimeMax)
	if err != nil {
		h.unavailable(c, "admin summary", err)
		return
	}
	hist := map[string]int{}
	for k, v := range s.RatingHistogram {
		hist[strconv.Itoa(k)] = v
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"counts_by_status": s.CountsByStatus,
		"featured":         s.Featured,
		"marquee_min":      h.marqueeMin,
		"rating_histogram": hist,
		"avg_rating_all":   s.AvgRatingAll,
		"prompt_state":     gin.H{"shown_total": s.ShownTotal, "opted_out": s.OptedOut, "capped": s.Capped},
	})
}
