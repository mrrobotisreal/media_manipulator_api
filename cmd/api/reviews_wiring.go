package main

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/handlers"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// reviewHandler and adminEmailsVal are the MM149 reviews handler and the
// API_ADMIN_EMAILS allowlist; main builds them, setupRouter mounts them. nil
// (tests) mounts nothing. Package variables like contactHandler, so
// setupRouter's signature stays as every test spells it.
var (
	reviewHandler  *handlers.ReviewHandler
	adminEmailsVal *middleware.AdminEmails
)

// Admin route-bucket path prefix (its own bucket, design REVIEWS.md §6).
const adminPathPrefix = "/api/admin/"

// newReviewsWiring builds the reviews handler and the admin allowlist. A
// disabled store leaves the handler's store nil: every route answers 503.
func newReviewsWiring(cfg *config.Config, store *telemetry.Store, logging *slog.Logger) (*handlers.ReviewHandler, *middleware.AdminEmails) {
	admins := middleware.NewAdminEmails(cfg.Admin.Emails)
	var rs handlers.ReviewStore
	if store.Enabled() {
		rs = store
	}
	if cfg.Reviews.Enabled {
		logging.Info("reviews: enabled")
	} else {
		logging.Info("reviews: disabled (REVIEWS_ENABLED unset)")
	}
	if admins.Count() > 0 {
		logging.Info("api admin: enabled", "allowlisted_accounts", admins.Count())
	} else {
		logging.Info("api admin: disabled (API_ADMIN_EMAILS empty)")
	}
	return handlers.NewReviewHandler(cfg, rs, admins, logging), admins
}

// mountReviews registers /api/reviews/* (only when REVIEWS_ENABLED) and the
// /api/admin group (only when API_ADMIN_EMAILS is non-empty; every caller who
// is not a verified listed email gets the router's own 404).
func mountReviews(api *gin.RouterGroup) {
	if reviewHandler == nil {
		return
	}
	handlers.RegisterReviewRoutes(api, reviewHandler)
	if adminEmailsVal.Count() > 0 {
		admin := api.Group("/admin")
		admin.Use(middleware.RequireAdminEmail(adminEmailsVal))
		handlers.RegisterAdminReviewRoutes(admin, reviewHandler)
	}
}

// reviewRouteGuard applies the review and admin buckets. It returns false
// when the request is not one of them (the dispatcher carries on).
//
//	PUT/DELETE /api/reviews/me      reviews_me       REVIEWS_ME_PER_USER_PER_HOUR (10)
//	POST /api/reviews/prompt-events reviews_prompt   REVIEWS_PROMPT_EVENTS_PER_USER_PER_HOUR (30)
//	any /api/admin/*                api_admin        API_ADMIN_PER_USER_PER_HOUR (1200)
//
// The session limit is the per-user bucket for a synced account (MA08); the
// routes are signed-in only, so there is no IP bucket. GET /api/reviews/featured
// is covered by GlobalIPRPS and the 5-minute cache.
func reviewRouteGuards(cfg *config.Config, guard func(routeKey, tool string, sessionLimit, ipLimit int) gin.HandlerFunc) func(c *gin.Context) bool {
	me := guard("reviews_me", "reviews", cfg.Reviews.MeWritesPerUserPerHour, 0)
	prompt := guard("reviews_prompt", "reviews", cfg.Reviews.PromptEventsPerUserPerHour, 0)
	admin := guard("api_admin", "api_admin", cfg.Admin.RequestsPerUserPerHour, 0)
	// With API_ADMIN_EMAILS empty the group does not exist, so its paths must
	// stay a plain 404 (never a 429 that would reveal a bucket).
	adminOn := len(cfg.Admin.Emails) > 0
	return func(c *gin.Context) bool {
		path, method := c.Request.URL.Path, c.Request.Method
		switch {
		case path == handlers.ReviewsMePath && (method == http.MethodPut || method == http.MethodDelete):
			me(c)
		case path == handlers.ReviewsPromptEventsPath && method == http.MethodPost:
			prompt(c)
		case adminOn && strings.HasPrefix(path, adminPathPrefix) && method != http.MethodOptions:
			admin(c)
		default:
			return false
		}
		return true
	}
}
