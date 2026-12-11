package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/connector"
	"github.com/mrrobotisreal/media_manipulator_api/internal/handlers"
	"github.com/mrrobotisreal/media_manipulator_api/internal/limits"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// featuresRouter builds the real router the way main does: the reviews and
// feedback handlers first (from cfg), then setupRouter.
func featuresRouter(t *testing.T, cfg *config.Config, verifier middleware.TokenVerifier) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prevH, prevA, prevF := reviewHandler, adminEmailsVal, feedbackHandler
	t.Cleanup(func() { reviewHandler, adminEmailsVal, feedbackHandler = prevH, prevA, prevF })
	log := slog.New(slog.DiscardHandler)
	reviewHandler, adminEmailsVal = newReviewsWiring(cfg, &telemetry.Store{}, log)
	feedbackHandler = newFeedbackWiring(cfg, &telemetry.Store{}, services.NewJobManager(), log)
	return setupRouter(
		cfg, nil, nil, nil, nil, nil, nil, nil, tiers.New(cfg), nil, verifier, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, limits.New(nil, cfg, nil, nil), metrics.New(), nil,
	)
}

func getFeatures(r *gin.Engine, header map[string]string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/features", nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	r.ServeHTTP(w, req)
	return w
}

// MM190 acceptance: GET /api/features is always mounted and always 200, and
// reports each switch exactly as the routes it describes are mounted.
func TestFeaturesRouteReportsBothSwitchStates(t *testing.T) {
	cases := []struct {
		reviews, feedback bool
		want              string
	}{
		{false, false, `{"reviews":false,"feedback":false,"stems6":false,"speakers":false,"connector":false,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":67108864,"upscale2xMethod":{"realesr-animevideov3":"native","realesrgan-x4plus":"x4half","realesrgan-x4plus-anime":"x4half"}}`},
		{false, true, `{"reviews":false,"feedback":true,"stems6":false,"speakers":false,"connector":false,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":67108864,"upscale2xMethod":{"realesr-animevideov3":"native","realesrgan-x4plus":"x4half","realesrgan-x4plus-anime":"x4half"}}`},
		{true, false, `{"reviews":true,"feedback":false,"stems6":false,"speakers":false,"connector":false,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":67108864,"upscale2xMethod":{"realesr-animevideov3":"native","realesrgan-x4plus":"x4half","realesrgan-x4plus-anime":"x4half"}}`},
		{true, true, `{"reviews":true,"feedback":true,"stems6":false,"speakers":false,"connector":false,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":67108864,"upscale2xMethod":{"realesr-animevideov3":"native","realesrgan-x4plus":"x4half","realesrgan-x4plus-anime":"x4half"}}`},
	}
	for _, tc := range cases {
		cfg := config.Load()
		cfg.Reviews.Enabled, cfg.Feedback.Enabled, cfg.Admin.Emails = tc.reviews, tc.feedback, nil
		cfg.TierQuotaEnabled = true
		r := featuresRouter(t, cfg, nil)
		w := getFeatures(r, nil)
		if w.Code != http.StatusOK || w.Body.String() != tc.want {
			t.Errorf("reviews=%v feedback=%v: %d %s, want 200 %s", tc.reviews, tc.feedback, w.Code, w.Body.String(), tc.want)
		}
		if got := w.Header().Get("Cache-Control"); got != "public, max-age=300" {
			t.Errorf("reviews=%v feedback=%v: Cache-Control = %q", tc.reviews, tc.feedback, got)
		}
		if w.Header().Get(middleware.HeaderQuotaLimit) != "" {
			t.Errorf("features must not carry quota headers")
		}
		// The answer matches the routes: a switch reported off is the
		// router's plain 404; one reported on is mounted (503 with no DB).
		fb := serve(r, http.MethodGet, "/api/feedback/jobs/x")
		if tc.feedback != (fb.Code != http.StatusNotFound) {
			t.Errorf("feedback=%v but GET /api/feedback/jobs/x = %d", tc.feedback, fb.Code)
		}
		rv := serve(r, http.MethodGet, "/api/reviews/featured")
		if tc.reviews != (rv.Code != http.StatusNotFound) {
			t.Errorf("reviews=%v but GET /api/reviews/featured = %d", tc.reviews, rv.Code)
		}
	}
}

// No auth needed: no header, a guest session header, a Bearer token the
// verifier rejects and a signed-in caller all get the same 200; no
// Set-Cookie, nothing per caller.
func TestFeaturesRouteNeedsNoAuth(t *testing.T) {
	cfg := config.Load()
	cfg.Feedback.Enabled = true
	verifier := &fakeProjectVerifier{tokens: map[string]*middleware.Principal{
		"good": {UID: "u1", Email: "a@example.com", EmailVerified: true},
	}}
	r := featuresRouter(t, cfg, verifier)
	for name, h := range map[string]map[string]string{
		"anonymous":     nil,
		"guest session": {"X-MM-Session-ID": "sess_1"},
		"bad token":     {"Authorization": "Bearer nope"},
		"signed in":     {"Authorization": "Bearer good"},
	} {
		w := getFeatures(r, h)
		if w.Code != http.StatusOK || w.Body.String() != `{"reviews":false,"feedback":true,"stems6":false,"speakers":false,"connector":false,"voices":false,"upscale8x":false,"upscaleMaxOutputPixels":67108864,"upscale2xMethod":{"realesr-animevideov3":"native","realesrgan-x4plus":"x4half","realesrgan-x4plus-anime":"x4half"}}` {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
		if w.Header().Get("Set-Cookie") != "" {
			t.Errorf("%s: Set-Cookie %q", name, w.Header().Get("Set-Cookie"))
		}
	}
	// The tokens really reached the verifier: a rejected one did not turn the
	// answer into a 401.
	if !verifier.saw("nope") || !verifier.saw("good") {
		t.Fatal("the Bearer tokens were never verified; the no-auth cases prove nothing")
	}
}

// The site reads it cross-origin with a plain GET (no preflight): the CORS
// allowlist answers for the site's origin.
func TestFeaturesRouteCORS(t *testing.T) {
	r := featuresRouter(t, config.Load(), nil)
	w := getFeatures(r, map[string]string{"Origin": "https://www.media-manipulator.com"})
	if w.Code != http.StatusOK {
		t.Fatalf("code %d", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://www.media-manipulator.com" {
		t.Fatalf("Access-Control-Allow-Origin = %q", got)
	}
}

// Before main builds the handlers (and in tests that never do), both switches
// read off: nil handlers mount nothing, so the answer still matches.
func TestPublicFeaturesNilHandlersAreOff(t *testing.T) {
	prevH, prevF := reviewHandler, feedbackHandler
	t.Cleanup(func() { reviewHandler, feedbackHandler = prevH, prevF })
	reviewHandler, feedbackHandler = nil, nil
	if f := publicFeatures(nil); f.Reviews || f.Feedback || f.Stems6 || f.Speakers || f.Voices {
		t.Fatalf("nil handlers = %+v", f)
	}
}

// MM209 decision 7: features.connector is true only when MCP_PUBLIC is on AND
// the connector mounted; the switch alone (no database) stays false.
func TestFeaturesConnectorFollowsTheSwitch(t *testing.T) {
	prev := connectorServer
	t.Cleanup(func() { connectorServer = prev })
	cfg := config.Load()
	cfg.Connector.Public = true
	connectorServer = nil
	if publicFeatures(cfg).Connector {
		t.Fatal("connector reported open with no connector mounted")
	}
	connectorServer = &connector.Server{}
	if !publicFeatures(cfg).Connector {
		t.Fatal("MCP_PUBLIC with a mounted connector must report connector: true")
	}
	cfg.Connector.Public = false
	if publicFeatures(cfg).Connector {
		t.Fatal("operators-only must report connector: false")
	}
}

// MM207: features.voices is VOICES_ENABLED with a VOICES_URL, read from the
// voices handler main builds (the same switch it checks before calling
// mm-voices); no handler, the switch off or no URL all report false.
func TestFeaturesVoicesFollowsTheSwitch(t *testing.T) {
	prev := voicesHandler
	t.Cleanup(func() { voicesHandler = prev })
	log := slog.New(slog.DiscardHandler)
	build := func(enabled bool, url string) *handlers.VoicesHandler {
		cfg := config.Load()
		cfg.Voices.Enabled, cfg.Voices.URL = enabled, url
		return newVoicesHandler(cfg, tiers.New(cfg), services.NewJobManager(), nil, &telemetry.Store{}, nil, nil, nil, log)
	}
	voicesHandler = nil
	if publicFeatures(config.Load()).Voices {
		t.Fatal("voices reported on with no handler")
	}
	voicesHandler = build(false, "http://127.0.0.1:8791")
	if publicFeatures(config.Load()).Voices {
		t.Fatal("VOICES_ENABLED=false must report voices: false")
	}
	voicesHandler = build(true, "")
	if publicFeatures(config.Load()).Voices {
		t.Fatal("no VOICES_URL must report voices: false")
	}
	voicesHandler = build(true, "http://127.0.0.1:8791")
	if !publicFeatures(config.Load()).Voices {
		t.Fatal("VOICES_ENABLED with a URL must report voices: true")
	}
}

// MM209: the Darkroom tab sends its project's name in X-MM-Project-Name (for
// list_projects), so the site's CORS preflight must allow it.
func TestCORSAllowsTheProjectNameHeader(t *testing.T) {
	r := featuresRouter(t, config.Load(), nil)
	req := httptest.NewRequest(http.MethodOptions, "/api/connector/link?projectId=p1", nil)
	req.Header.Set("Origin", "https://media-manipulator.com")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "authorization,x-mm-project-name")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if allowed := strings.ToLower(w.Header().Get("Access-Control-Allow-Headers")); !strings.Contains(allowed, "x-mm-project-name") {
		t.Fatalf("CORS preflight must allow X-MM-Project-Name, got %q (status %d)", allowed, w.Code)
	}
}

// MM200: "speakers" reports TRANSCRIBE_SPEAKERS_ENABLED, the same value
// /upload checks before it accepts speaker labels.
func TestFeaturesRouteReportsSpeakers(t *testing.T) {
	for _, on := range []bool{false, true} {
		cfg := config.Load()
		cfg.TranscribeSpeakersEnabled = on
		w := getFeatures(featuresRouter(t, cfg, nil), nil)
		var got map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("speakers=%v: %d %s (%v)", on, w.Code, w.Body.String(), err)
		}
		if got["speakers"] != on {
			t.Errorf("speakers=%v: body %s", on, w.Body.String())
		}
	}
	if f := publicFeatures(&config.Config{TranscribeSpeakersEnabled: true}); !f.Speakers {
		t.Error("publicFeatures must report the switch")
	}
}

// MM195: upscale8x reports AI_UPSCALE_8X_ENABLED (off by default), with each
// model's method only while it is on: x4x2 only for the model with real 2x
// weights. upscaleMaxOutputPixels is AI_UPSCALE_MAX_OUTPUT_PIXELS.
func TestFeaturesRouteReportsUpscale8x(t *testing.T) {
	cfg := config.Load()
	if cfg.AIUpscale8xEnabled {
		t.Fatal("8x must ship switched off (AI_UPSCALE_8X_ENABLED default false)")
	}
	if cfg.AIUpscale8xMethod != config.Upscale8xMethodX4X2 || cfg.AIUpscaleMaxOutputPixels != 67108864 {
		t.Fatalf("defaults: method %q, limit %d", cfg.AIUpscale8xMethod, cfg.AIUpscaleMaxOutputPixels)
	}
	off := getFeatures(featuresRouter(t, cfg, nil), nil)
	var got map[string]any
	if err := json.Unmarshal(off.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["upscale8x"] != false || got["upscaleMaxOutputPixels"] != float64(67108864) {
		t.Fatalf("off: %s", off.Body.String())
	}
	if _, has := got["upscale8xMethod"]; has {
		t.Fatalf("off must omit the methods: %s", off.Body.String())
	}

	cfg.AIUpscale8xEnabled = true
	cfg.AIUpscaleMaxOutputPixels = 1_000_000
	on := getFeatures(featuresRouter(t, cfg, nil), nil)
	got = nil
	if err := json.Unmarshal(on.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	methods, _ := got["upscale8xMethod"].(map[string]any)
	if got["upscale8x"] != true || got["upscaleMaxOutputPixels"] != float64(1_000_000) ||
		methods["realesr-animevideov3"] != "x4x2" || methods["realesrgan-x4plus"] != "x4x4half" || methods["realesrgan-x4plus-anime"] != "x4x4half" {
		t.Fatalf("on (x4x2): %s", on.Body.String())
	}
	cfg.AIUpscale8xMethod = config.Upscale8xMethodX4X4Half
	if m := publicFeatures(cfg).Upscale8xMethod; m["realesr-animevideov3"] != "x4x4half" {
		t.Fatalf("x4x4half for every model, got %v", m)
	}
}

// MM235: upscale2xMethod is reported whatever the 8x switch says: 2x is always
// on, made natively only by the model with 2x weights.
func TestFeaturesRouteReportsUpscale2xMethod(t *testing.T) {
	for _, eight := range []bool{false, true} {
		cfg := config.Load()
		cfg.AIUpscale8xEnabled = eight
		var got struct {
			Upscale2xMethod map[string]string `json:"upscale2xMethod"`
		}
		w := getFeatures(featuresRouter(t, cfg, nil), nil)
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		m := got.Upscale2xMethod
		if len(m) != 3 || m["realesr-animevideov3"] != "native" || m["realesrgan-x4plus"] != "x4half" || m["realesrgan-x4plus-anime"] != "x4half" {
			t.Fatalf("8x=%v: upscale2xMethod %v (%s)", eight, m, w.Body.String())
		}
	}
}
