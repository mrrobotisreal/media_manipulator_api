package main

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/limits"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

func feedbackRouter(t *testing.T, cfg *config.Config) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prevH, prevA, prevF := reviewHandler, adminEmailsVal, feedbackHandler
	t.Cleanup(func() { reviewHandler, adminEmailsVal, feedbackHandler = prevH, prevA, prevF })
	reviewHandler, adminEmailsVal = newReviewsWiring(cfg, &telemetry.Store{}, slog.New(slog.DiscardHandler))
	feedbackHandler = newFeedbackWiring(cfg, &telemetry.Store{}, services.NewJobManager(), slog.New(slog.DiscardHandler))
	return setupRouter(
		cfg, nil, nil, nil, nil, nil, nil, nil, tiers.New(cfg), nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, limits.New(nil, cfg, nil, nil), metrics.New(), nil,
	)
}

var feedbackRoutes = []struct{ m, p string }{
	{"PUT", "/api/feedback/jobs/x"}, {"GET", "/api/feedback/jobs/x"}, {"POST", "/api/feedback/general"},
	{"GET", "/api/admin/feedback"}, {"GET", "/api/admin/feedback/summary"}, {"PATCH", "/api/admin/feedback/x"},
}

// MM164 acceptance: with FEEDBACK_ENABLED unset nothing mounts on the real
// router, even with the admin group on.
func TestFeedbackRoutesDarkByDefault(t *testing.T) {
	cfg := config.Load()
	cfg.Feedback.Enabled, cfg.Admin.Emails = false, []string{"boss@example.com"}
	r := feedbackRouter(t, cfg)
	for _, c := range feedbackRoutes {
		if w := serve(r, c.m, c.p); w.Code != http.StatusNotFound {
			t.Errorf("%s %s with feedback dark = %d, want 404", c.m, c.p, w.Code)
		}
	}
}

// Enabled: the user routes mount (503 with no database: the PUT and GET still
// say 404 first for a caller with no identity, general answers 503); the admin
// routes answer the router's 404 to an anonymous caller.
func TestFeedbackRoutesMountWhenEnabled(t *testing.T) {
	cfg := config.Load()
	cfg.Feedback.Enabled, cfg.Admin.Emails = true, []string{"boss@example.com"}
	r := feedbackRouter(t, cfg)
	if w := serve(r, "POST", "/api/feedback/general"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("general with no DB = %d", w.Code)
	}
	if w := serve(r, "GET", "/api/feedback/jobs/x"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("job GET with no DB = %d", w.Code)
	}
	if w := serve(r, "GET", "/api/admin/feedback"); w.Code != http.StatusNotFound || w.Body.String() != "404 page not found" {
		t.Errorf("anonymous admin = %d %q", w.Code, w.Body.String())
	}
}

// The feedback buckets: PUT 60/h per user or session + 120/h per IP, general
// 5/h + 10/h; GET is not limited; nothing runs while the feature is dark.
func TestFeedbackRouteBuckets(t *testing.T) {
	var mu sync.Mutex
	got := map[string][2]int{}
	var hits []string
	spy := func(routeKey, _ string, sessionLimit, ipLimit int) gin.HandlerFunc {
		mu.Lock()
		got[routeKey] = [2]int{sessionLimit, ipLimit}
		mu.Unlock()
		return func(c *gin.Context) {
			mu.Lock()
			hits = append(hits, routeKey)
			mu.Unlock()
			c.Next()
		}
	}
	gin.SetMode(gin.TestMode)
	build := func(cfg *config.Config) *gin.Engine {
		r := gin.New()
		r.Use(routeLimitDispatcher(cfg, limits.New(nil, cfg, nil, nil), spy))
		r.NoRoute(func(c *gin.Context) { c.Status(http.StatusOK) })
		return r
	}
	cfg := config.Load()
	cfg.Feedback.Enabled = true
	r := build(cfg)
	if got["feedback_put"] != [2]int{60, 120} || got["feedback_general"] != [2]int{5, 10} {
		t.Fatalf("bucket limits = %v", got)
	}
	cases := []struct{ m, p, want string }{
		{"PUT", "/api/feedback/jobs/abc", "feedback_put"},
		{"GET", "/api/feedback/jobs/abc", ""},
		{"PUT", "/api/feedback/jobs/abc/x", ""},
		{"POST", "/api/feedback/general", "feedback_general"},
		{"GET", "/api/feedback/general", ""},
	}
	for _, tc := range cases {
		hits = nil
		serve(r, tc.m, tc.p)
		if strings.Join(hits, ",") != tc.want {
			t.Errorf("%s %s hit %v, want %q", tc.m, tc.p, hits, tc.want)
		}
	}
	dark := config.Load()
	dark.Feedback.Enabled = false
	r2 := build(dark)
	hits = nil
	serve(r2, "PUT", "/api/feedback/jobs/abc")
	serve(r2, "POST", "/api/feedback/general")
	if len(hits) != 0 {
		t.Errorf("no feedback bucket while dark: %v", hits)
	}
}
