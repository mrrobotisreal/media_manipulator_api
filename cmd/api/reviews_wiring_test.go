package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/limits"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

func reviewsRouter(t *testing.T, cfg *config.Config) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prevH, prevA := reviewHandler, adminEmailsVal
	t.Cleanup(func() { reviewHandler, adminEmailsVal = prevH, prevA })
	reviewHandler, adminEmailsVal = newReviewsWiring(cfg, &telemetry.Store{}, slog.New(slog.DiscardHandler))
	return setupRouter(
		cfg, nil, nil, nil, nil, nil, nil, nil, tiers.New(cfg), nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, limits.New(nil, cfg, nil, nil), metrics.New(), nil,
	)
}

func serve(r *gin.Engine, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader("{}")))
	return w
}

// MM149 acceptance: with REVIEWS_ENABLED unset (and API_ADMIN_EMAILS empty) no
// review or admin route mounts on the real router.
func TestReviewRoutesDarkByDefault(t *testing.T) {
	cfg := config.Load()
	cfg.Reviews.Enabled, cfg.Admin.Emails = false, nil
	r := reviewsRouter(t, cfg)
	for _, c := range []struct{ m, p string }{
		{"GET", "/api/reviews/me"}, {"PUT", "/api/reviews/me"}, {"DELETE", "/api/reviews/me"},
		{"POST", "/api/reviews/prompt-events"}, {"GET", "/api/reviews/featured"},
		{"GET", "/api/admin/reviews"}, {"GET", "/api/admin/reviews/summary"}, {"PATCH", "/api/admin/reviews/x"},
	} {
		if w := serve(r, c.m, c.p); w.Code != http.StatusNotFound {
			t.Errorf("%s %s with reviews dark = %d, want 404", c.m, c.p, w.Code)
		}
	}
}

// Enabled: the routes mount; with no database they answer 503 (featured is
// public), and the admin group answers 404 to an anonymous caller.
func TestReviewRoutesMountWhenEnabled(t *testing.T) {
	cfg := config.Load()
	cfg.Reviews.Enabled, cfg.Admin.Emails = true, []string{"boss@example.com"}
	r := reviewsRouter(t, cfg)
	if w := serve(r, "GET", "/api/reviews/featured"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("featured with no DB = %d", w.Code)
	}
	if w := serve(r, "GET", "/api/reviews/me"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("me with no DB = %d", w.Code)
	}
	if w := serve(r, "GET", "/api/admin/reviews"); w.Code != http.StatusNotFound || w.Body.String() != "404 page not found" {
		t.Errorf("anonymous admin = %d %q", w.Code, w.Body.String())
	}
}

// The admin origin is on the CORS list.
func TestCORSAllowsAdminOrigin(t *testing.T) {
	r := reviewsRouter(t, config.Load())
	for _, origin := range []string{"https://admin.media-manipulator.com", "http://localhost:3000"} {
		req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
		req.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("origin %s: allow = %q", origin, got)
		}
	}
}

// The review buckets: PUT/DELETE /me 10/h, prompt events 30/h, admin its own
// bucket (only while the group exists); GET /me and /featured are not limited.
func TestReviewRouteBuckets(t *testing.T) {
	cfg := config.Load()
	cfg.Admin.Emails = []string{"boss@example.com"}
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
	r := build(cfg)
	if got["reviews_me"] != [2]int{10, 0} || got["reviews_prompt"] != [2]int{30, 0} || got["api_admin"][0] <= 0 {
		t.Fatalf("bucket limits = %v", got)
	}
	cases := []struct{ m, p, want string }{
		{"PUT", "/api/reviews/me", "reviews_me"},
		{"DELETE", "/api/reviews/me", "reviews_me"},
		{"GET", "/api/reviews/me", ""},
		{"POST", "/api/reviews/prompt-events", "reviews_prompt"},
		{"GET", "/api/reviews/featured", ""},
		{"GET", "/api/admin/reviews", "api_admin"},
		{"PATCH", "/api/admin/reviews/abc", "api_admin"},
		{"OPTIONS", "/api/admin/reviews", ""},
	}
	for _, tc := range cases {
		hits = nil
		serve(r, tc.m, tc.p)
		if strings.Join(hits, ",") != tc.want {
			t.Errorf("%s %s hit %v, want %q", tc.m, tc.p, hits, tc.want)
		}
	}
	cfg2 := config.Load()
	cfg2.Admin.Emails = nil
	r2 := build(cfg2)
	hits = nil
	serve(r2, "GET", "/api/admin/reviews")
	if len(hits) != 0 {
		t.Errorf("admin bucket must not exist without API_ADMIN_EMAILS: %v", hits)
	}
}
