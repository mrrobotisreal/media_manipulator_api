package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/limits"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// fakeProjectVerifier stands in for one Firebase project: it admits only the
// tokens it was given and records every token it was asked about.
type fakeProjectVerifier struct {
	mu     sync.Mutex
	tokens map[string]*middleware.Principal
	seen   []string
}

func (f *fakeProjectVerifier) Verify(_ context.Context, tok string) (*middleware.Principal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, tok)
	if p, ok := f.tokens[tok]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, errors.New("token rejected (wrong project or invalid)")
}

func (f *fakeProjectVerifier) saw(tok string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.seen {
		if s == tok {
			return true
		}
	}
	return false
}

// The site project knows "site-*" tokens, the admin project "admin-*" tokens.
func siteProject() *fakeProjectVerifier {
	return &fakeProjectVerifier{tokens: map[string]*middleware.Principal{
		"site-boss-verified":   {UID: "s-boss", Email: "Boss@Example.com", EmailVerified: true},
		"site-boss-unverified": {UID: "s-boss2", Email: "boss@example.com", EmailVerified: false},
	}}
}

func adminProject() *fakeProjectVerifier {
	return &fakeProjectVerifier{tokens: map[string]*middleware.Principal{
		"admin-boss-unverified": {UID: "a-boss", Email: "boss@example.com", EmailVerified: false},
		"admin-stranger":        {UID: "a-x", Email: "stranger@example.com", EmailVerified: true},
	}}
}

const (
	siteProjectID  = "mm-site-project"
	adminProjectID = "mm-admin-project"
)

func adminAuthCfg(adminPID string, emails ...string) *config.Config {
	cfg := config.Load()
	cfg.Reviews.Enabled = false // the admin group is independent of REVIEWS_ENABLED
	cfg.FirebaseProjectID = siteProjectID
	cfg.Admin.FirebaseProjectID = adminPID
	cfg.Admin.Emails = emails
	return cfg
}

// adminAuthRouter builds the REAL router (engine-level OptionalFirebaseAuth with
// the site verifier, then the group) with the given admin verifier installed.
func adminAuthRouter(t *testing.T, cfg *config.Config, site, admin middleware.TokenVerifier, limiter *limits.Limiter) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prevH, prevA, prevV := reviewHandler, adminEmailsVal, adminVerifierVal
	t.Cleanup(func() { reviewHandler, adminEmailsVal, adminVerifierVal = prevH, prevA, prevV })
	reviewHandler, adminEmailsVal = newReviewsWiring(cfg, &telemetry.Store{}, slog.New(slog.DiscardHandler))
	adminVerifierVal = admin
	if limiter == nil {
		limiter = limits.New(nil, cfg, nil, nil)
	}
	return setupRouter(
		cfg, nil, nil, nil, nil, nil, nil, nil, tiers.New(cfg), nil, site, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, limiter, metrics.New(), nil,
	)
}

func adminGET(r *gin.Engine, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/admin/reviews/summary", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// admitted: the gate passed and the handler ran. With no review store the
// handler answers 503 reviews_unavailable, which a refused caller never sees.
func admitted(w *httptest.ResponseRecorder) bool {
	return w.Code == http.StatusServiceUnavailable && strings.Contains(w.Body.String(), "reviews_unavailable")
}

func refused404(w *httptest.ResponseRecorder) bool {
	return w.Code == http.StatusNotFound && w.Body.String() == "404 page not found"
}

// MM149 follow-up: who passes /api/admin in each auth mode.
func TestAdminGroupAuthModes(t *testing.T) {
	cases := []struct {
		name     string
		adminPID string
		token    string
		admit    bool
	}{
		// Admin-project mode (API_ADMIN_FIREBASE_PROJECT_ID set).
		{"admin token, listed, unverified -> pass", adminProjectID, "admin-boss-unverified", true},
		{"admin token, unlisted -> 404", adminProjectID, "admin-stranger", false},
		{"site token (verified, listed) when admin project set -> 404", adminProjectID, "site-boss-verified", false},
		{"no token -> 404", adminProjectID, "", false},
		{"garbage token -> 404", adminProjectID, "nope", false},
		// Fallback mode (unset): the site principal, email_verified required.
		{"fallback: site verified listed -> pass", "", "site-boss-verified", true},
		{"fallback: site unverified listed -> 404", "", "site-boss-unverified", false},
		{"fallback: admin-project token -> 404", "", "admin-boss-unverified", false},
		// Equal to FIREBASE_PROJECT_ID is the fallback, never the waiver.
		{"same project id: site unverified listed -> 404", siteProjectID, "site-boss-unverified", false},
		{"same project id: site verified listed -> pass", siteProjectID, "site-boss-verified", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := adminAuthCfg(tc.adminPID, "boss@example.com")
			var admin middleware.TokenVerifier
			if adminProjectMode(cfg) {
				admin = adminProject()
			}
			r := adminAuthRouter(t, cfg, siteProject(), admin, nil)
			w := adminGET(r, tc.token)
			if tc.admit && !admitted(w) {
				t.Fatalf("want admitted, got %d %q", w.Code, w.Body.String())
			}
			if !tc.admit && !refused404(w) {
				t.Fatalf("want the router's 404, got %d %q", w.Code, w.Body.String())
			}
		})
	}
}

// The global OptionalFirebaseAuth verifies every /api Bearer token against the
// SITE project first. An admin-project token fails there; it must not abort
// (no 401) and the group must still see the raw header and admit the caller.
func TestAdminTokenSurvivesGlobalOptionalFirebaseAuth(t *testing.T) {
	cfg := adminAuthCfg(adminProjectID, "boss@example.com")
	site, admin := siteProject(), adminProject()
	r := adminAuthRouter(t, cfg, site, admin, nil)
	w := adminGET(r, "admin-boss-unverified")
	if !site.saw("admin-boss-unverified") {
		t.Fatal("the engine-level OptionalFirebaseAuth did not run on /api/admin (test would prove nothing)")
	}
	if !admin.saw("admin-boss-unverified") {
		t.Fatal("the group never verified the token itself")
	}
	if !admitted(w) {
		t.Fatalf("admin token after a failed site verification = %d %q, want admitted", w.Code, w.Body.String())
	}
	// Middleware-level: a rejected token passes through anonymously, never 401.
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(middleware.OptionalFirebaseAuth(true, site))
	e.GET("/x", func(c *gin.Context) {
		_, signedIn := middleware.PrincipalFrom(c)
		c.JSON(http.StatusOK, gin.H{"signed_in": signedIn})
	})
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Authorization", "Bearer admin-boss-unverified")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"signed_in":false`) {
		t.Fatalf("OptionalFirebaseAuth on a foreign-project token = %d %s", rec.Code, rec.Body.String())
	}
}

// Empty allowlist: the group does not mount in either mode, and the admin
// verifier is never even built.
func TestAdminGroupNotMountedWithEmptyAllowlist(t *testing.T) {
	for _, pid := range []string{adminProjectID, ""} {
		cfg := adminAuthCfg(pid)
		built := false
		v := newAdminVerifier(context.Background(), cfg, slog.New(slog.DiscardHandler), func(context.Context, string) (middleware.TokenVerifier, error) {
			built = true
			return adminProject(), nil
		})
		if built || v != nil {
			t.Fatalf("pid %q: admin verifier built with an empty allowlist", pid)
		}
		r := adminAuthRouter(t, cfg, siteProject(), adminProject(), nil)
		for _, tok := range []string{"admin-boss-unverified", "site-boss-verified"} {
			if w := adminGET(r, tok); !refused404(w) {
				t.Errorf("pid %q token %s with no allowlist = %d %q", pid, tok, w.Code, w.Body.String())
			}
		}
	}
}

// Verifier init failure fails CLOSED: one ERROR line at boot, then every
// caller (even a listed admin token) gets the 404. Never the site fallback.
func TestAdminVerifierInitFailureFailsClosed(t *testing.T) {
	cfg := adminAuthCfg(adminProjectID, "boss@example.com")
	var buf bytes.Buffer
	logging := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	for _, build := range []func(context.Context, string) (middleware.TokenVerifier, error){
		func(context.Context, string) (middleware.TokenVerifier, error) { return nil, errors.New("no ADC") },
		func(context.Context, string) (middleware.TokenVerifier, error) { return nil, nil },
	} {
		buf.Reset()
		if v := newAdminVerifier(context.Background(), cfg, logging, build); v != nil {
			t.Fatal("failed init returned a verifier")
		}
		if n := strings.Count(buf.String(), "level=ERROR"); n != 1 {
			t.Fatalf("want exactly one ERROR line, got %d: %s", n, buf.String())
		}
	}
	// The project id it was built with is the admin one.
	var gotPID string
	newAdminVerifier(context.Background(), cfg, slog.New(slog.DiscardHandler), func(_ context.Context, pid string) (middleware.TokenVerifier, error) {
		gotPID = pid
		return adminProject(), nil
	})
	if gotPID != adminProjectID {
		t.Fatalf("admin verifier built for %q", gotPID)
	}
	r := adminAuthRouter(t, cfg, siteProject(), nil, nil)
	for _, tok := range []string{"admin-boss-unverified", "site-boss-verified", ""} {
		if w := adminGET(r, tok); !refused404(w) {
			t.Errorf("nil admin verifier, token %q = %d %q, want 404", tok, w.Code, w.Body.String())
		}
	}
}

// Admin-project mode: the api_admin bucket runs inside the group, after the
// gate, keyed on the admin uid; a stranger never sees a 429. The engine-level
// api_admin bucket is off in this mode (it would key on a site principal that
// does not exist).
func TestAdminProjectBucket(t *testing.T) {
	cfg := adminAuthCfg(adminProjectID, "boss@example.com")
	cfg.RateLimitEnabled = true
	cfg.Admin.RequestsPerUserPerHour = 2
	var mu sync.Mutex
	counts := map[string]int{}
	limiter := limits.New(nil, cfg, nil, nil)
	limiter.SetWindowCounterForTest(func(_ context.Context, key string, limit int, _ time.Duration) limits.Decision {
		mu.Lock()
		defer mu.Unlock()
		counts[key]++
		return limits.Decision{Allowed: counts[key] <= limit, LimitCount: limit, RetryAfterSeconds: 60}
	})
	r := adminAuthRouter(t, cfg, siteProject(), adminProject(), limiter)
	for i := 0; i < 2; i++ {
		if w := adminGET(r, "admin-boss-unverified"); !admitted(w) {
			t.Fatalf("request %d = %d %q", i, w.Code, w.Body.String())
		}
	}
	if w := adminGET(r, "admin-boss-unverified"); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("third request = %d (Retry-After %q), want 429", w.Code, w.Header().Get("Retry-After"))
	}
	for i := 0; i < 5; i++ {
		if w := adminGET(r, "admin-stranger"); !refused404(w) {
			t.Fatalf("stranger = %d, want 404 (never a 429)", w.Code)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for k := range counts {
		if strings.Contains(k, ":api_admin:") && !strings.Contains(k, "adminuid:") {
			t.Errorf("engine-level api_admin bucket counted in admin-project mode: %s", k)
		}
	}
}
