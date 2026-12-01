package main

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/handlers"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// feedbackHandler is the MM164 tool feedback handler; main builds it,
// setupRouter mounts it (user routes under /api/feedback, admin routes on the
// MM149 /api/admin group). nil (tests) mounts nothing. A package variable like
// reviewHandler, so setupRouter's signature stays as every test spells it.
var feedbackHandler *handlers.FeedbackHandler

// newFeedbackWiring builds the handler. A disabled store leaves its store nil:
// every route answers 503.
func newFeedbackWiring(cfg *config.Config, store *telemetry.Store, jobs *services.JobManager, logging *slog.Logger) *handlers.FeedbackHandler {
	var fs handlers.FeedbackStore
	if store.Enabled() {
		fs = store
	}
	if cfg.Feedback.Enabled {
		logging.Info("feedback: enabled")
	} else {
		logging.Info("feedback: disabled (FEEDBACK_ENABLED unset)")
	}
	return handlers.NewFeedbackHandler(cfg, fs, jobs, logging)
}

// mountFeedback registers /api/feedback/* (only when FEEDBACK_ENABLED). The
// admin routes go on the /api/admin group in mountReviews.
func mountFeedback(api *gin.RouterGroup) {
	handlers.RegisterFeedbackRoutes(api, feedbackHandler)
}

// feedbackRouteGuards applies the feedback buckets (design TOOL_FEEDBACK.md
// §5). It returns false when the request is not one of them (the dispatcher
// carries on). With FEEDBACK_ENABLED off the routes do not exist and no
// bucket runs (a dark feature answers a plain 404, never a 429).
//
//	PUT  /api/feedback/jobs/:jobId  feedback_put      60/h per user or guest session, 120/h per IP
//	POST /api/feedback/general      feedback_general   5/h per user or guest session,  10/h per IP
//
// limits.Limiter.Route counts a signed-in account per user (MA08) and a guest
// per IP plus per session. GET /api/feedback/jobs/:jobId is not limited (the
// global per-IP RPS guard still applies).
func feedbackRouteGuards(cfg *config.Config, guard func(routeKey, tool string, sessionLimit, ipLimit int) gin.HandlerFunc) func(c *gin.Context) bool {
	if !cfg.Feedback.Enabled {
		return func(*gin.Context) bool { return false }
	}
	put := guard("feedback_put", "feedback", cfg.Feedback.PutPerUserPerHour, cfg.Feedback.PutPerIPPerHour)
	general := guard("feedback_general", "feedback", cfg.Feedback.GeneralPerUserPerHour, cfg.Feedback.GeneralPerIPPerHour)
	return func(c *gin.Context) bool {
		path, method := c.Request.URL.Path, c.Request.Method
		switch {
		case method == http.MethodPut && handlers.IsFeedbackJobPath(path):
			put(c)
		case method == http.MethodPost && path == handlers.FeedbackGeneralPath:
			general(c)
		default:
			return false
		}
		return true
	}
}
