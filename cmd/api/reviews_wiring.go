package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/handlers"
	"github.com/mrrobotisreal/media_manipulator_api/internal/limits"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// reviewHandler and adminEmailsVal are the MM149 reviews handler and the
// API_ADMIN_EMAILS allowlist; main builds them, setupRouter mounts them. nil
// (tests) mounts nothing. Package variables like contactHandler, so
// setupRouter's signature stays as every test spells it.
//
// adminVerifierVal is the MM149-follow-up verifier for the DEDICATED admin
// Firebase project (API_ADMIN_FIREBASE_PROJECT_ID). It is only consulted in
// admin-project mode (adminProjectMode); nil there means init failed and the
// group fails closed (404 for everyone).
var (
	reviewHandler    *handlers.ReviewHandler
	adminEmailsVal   *middleware.AdminEmails
	adminVerifierVal middleware.TokenVerifier
)

// adminProjectMode reports whether /api/admin verifies Bearer tokens against
// the dedicated admin Firebase project. That needs API_ADMIN_FIREBASE_PROJECT_ID
// set AND different from FIREBASE_PROJECT_ID: the admin-project rule waives
// email_verified, which is only safe on a project with no self sign-up, so a
// value equal to the public site's project keeps the verified-email fallback.
func adminProjectMode(cfg *config.Config) bool {
	pid := strings.TrimSpace(cfg.Admin.FirebaseProjectID)
	return pid != "" && pid != strings.TrimSpace(cfg.FirebaseProjectID)
}

// newAdminVerifier builds the admin-project token verifier (build is
// middleware.NewFirebaseVerifier in main, a fake in tests). ID-token
// verification needs only the project id: the SDK checks aud/iss against it and
// the signature against Google's public securetoken certs (fetched without
// auth), so no admin-project service account and no new secret. The SDK still
// wants application-default credentials to construct the client; the API's
// existing GOOGLE_APPLICATION_CREDENTIALS satisfies that.
//
// Returns nil when the mode is off or the group is not mounted (empty
// allowlist), and nil after ONE ERROR log line when init fails, which makes the
// group fail closed.
func newAdminVerifier(ctx context.Context, cfg *config.Config, logging *slog.Logger, build func(context.Context, string) (middleware.TokenVerifier, error)) middleware.TokenVerifier {
	pid := strings.TrimSpace(cfg.Admin.FirebaseProjectID)
	if len(cfg.Admin.Emails) == 0 {
		return nil
	}
	if !adminProjectMode(cfg) {
		if pid != "" {
			logging.Warn("api admin: API_ADMIN_FIREBASE_PROJECT_ID equals FIREBASE_PROJECT_ID; using the site project and requiring a verified email")
		} else {
			logging.Info("api admin: auth via the site Firebase project (verified email required)")
		}
		return nil
	}
	v, err := build(ctx, pid)
	if err != nil || v == nil {
		msg := "verifier is nil"
		if err != nil {
			msg = err.Error()
		}
		logging.Error("api admin: admin Firebase project verifier init failed; /api/admin answers 404 to everyone (fail closed)", "error", msg)
		return nil
	}
	logging.Info("api admin: auth via the admin Firebase project (API_ADMIN_FIREBASE_PROJECT_ID; email_verified not required)")
	return v
}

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
// is not admitted gets the router's own 404). The group carries the reviews
// moderation routes and, when FEEDBACK_ENABLED, the MM164 feedback inbox.
//
// Admin-project mode (adminProjectMode): the group verifies the Bearer token
// itself with adminVerifierVal (listed email, verification not required), then
// applies the api_admin bucket keyed on the admitted admin's uid. The global
// OptionalFirebaseAuth runs first and simply finds no site principal for an
// admin-project token (it never rejects), so nothing has to be exempted.
// Site mode: the global site principal plus a verified listed email, and the
// bucket stays in the engine-level dispatcher (reviewRouteGuards).
//
// Both middlewares are installed on the group BEFORE its routes register
// (gin snapshots the chain at registration: the B3 lesson).
func mountReviews(cfg *config.Config, api *gin.RouterGroup, limiter *limits.Limiter) {
	if reviewHandler == nil && feedbackHandler == nil && waitlistHandler == nil {
		return
	}
	handlers.RegisterReviewRoutes(api, reviewHandler)
	if adminEmailsVal.Count() > 0 {
		admin := api.Group("/admin")
		if adminProjectMode(cfg) {
			admin.Use(middleware.RequireAdminProjectEmail(adminEmailsVal, adminVerifierVal))
			admin.Use(adminUIDBucket(limiter, cfg.Admin.RequestsPerUserPerHour))
		} else {
			admin.Use(middleware.RequireAdminEmail(adminEmailsVal))
		}
		handlers.RegisterAdminReviewRoutes(admin, reviewHandler)
		// MM164: /api/admin/feedback* on the same group, only when FEEDBACK_ENABLED.
		handlers.RegisterAdminFeedbackRoutes(admin, feedbackHandler)
		// MM180: /api/admin/waitlist/summary (counts only, never an address).
		handlers.RegisterAdminWaitlistRoutes(admin, waitlistHandler)
	}
}

// adminUIDBucket is the api_admin bucket in admin-project mode: per admitted
// admin uid, API_ADMIN_PER_USER_PER_HOUR an hour. It runs after the gate, so a
// stranger still sees only the 404. With the limiter off (no Redis) it allows,
// like every bucket.
func adminUIDBucket(l *limits.Limiter, limit int) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid := middleware.AdminUIDFrom(c)
		if uid == "" || limit <= 0 {
			c.Next()
			return
		}
		key := "adminuid:" + l.HashSubject(uid) + ":api_admin:hour"
		if ok, retry := l.AllowWindow(c.Request.Context(), key, limit, time.Hour); !ok {
			if retry <= 0 {
				retry = 1
			}
			c.Header("Retry-After", fmt.Sprintf("%d", retry))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"error":             "Too many requests. Please slow down and try again shortly.",
				"retryAfterSeconds": retry,
				"scope":             "user",
			})
			return
		}
		c.Next()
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
	// stay a plain 404 (never a 429 that would reveal a bucket). In
	// admin-project mode the bucket lives inside the group (adminUIDBucket):
	// here the caller has no site principal, so a per-user bucket never counts.
	adminOn := len(cfg.Admin.Emails) > 0 && !adminProjectMode(cfg)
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
