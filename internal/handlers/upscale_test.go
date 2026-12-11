package handlers

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

func upscaleOptions(scale interface{}) map[string]interface{} {
	ai := map[string]interface{}{"enabled": true, "operation": services.AIImageOpUpscale}
	if scale != nil {
		ai["upscaleScale"] = scale
	}
	return map[string]interface{}{"format": "png", "ai": ai}
}

func upscalePNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// upscaleUploadRouter is the real UploadFile behind DeferQuota, with a fake
// converter-free handler: an accepted job fails at once (no converter), which
// is fine, the tests only read the answer to the POST.
func upscaleUploadRouter(t *testing.T, cfg *config.Config, store *ledgerStore) (*gin.Engine, *ConversionHandler) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg.UploadDir, cfg.OutputDir, cfg.TempDir = t.TempDir(), t.TempDir(), t.TempDir()
	cfg.MaxFileSize = 8 << 20
	h := &ConversionHandler{cfg: cfg, inspector: services.NewMediaInspector(5 * time.Second), jobManager: services.NewJobManager()}
	r := gin.New()
	api := r.Group("/api")
	api.Use(middleware.DeferQuota(middleware.QuotaConfig{Store: store, Registry: tiers.New(cfg), Enabled: true, IPHashSecret: []byte("salt")}))
	api.POST("/upload", h.UploadFile)
	return r, h
}

func postUpscale(r *gin.Engine, img []byte, opts map[string]interface{}, session string) *httptest.ResponseRecorder {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "photo.png")
	_, _ = fw.Write(img)
	raw, _ := json.Marshal(opts)
	_ = mw.WriteField("options", string(raw))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-MM-Session-ID", session)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// MM195 decision 1 and acceptance 2: an upscale whose result would be over
// AI_UPSCALE_MAX_OUTPUT_PIXELS is refused by the real upload handler with 422
// upscale_too_large before a job exists, nothing is left on disk, and no
// allowance is spent. The body names the largest size that fits.
func TestUploadRefusesAnOversizedUpscaleAndSpendsNothing(t *testing.T) {
	cfg := config.Load()
	cfg.AIUpscaleMaxOutputPixels = 200 * 200 * 4 // a 200 x 200 source fits 2x, not 4x
	store := &ledgerStore{}
	r, h := upscaleUploadRouter(t, cfg, store)
	img := upscalePNGBytes(t, 200, 200)

	w := postUpscale(r, img, upscaleOptions(float64(4)), "s-up")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("4x over the limit: %d %s, want 422", w.Code, w.Body.String())
	}
	var body map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["reason"] != "upscale_too_large" || body["largestScale"] != float64(2) || body["width"] != float64(200) || body["maxPixels"] != float64(cfg.AIUpscaleMaxOutputPixels) {
		t.Fatalf("refusal body %v", body)
	}
	if store.get("s-up|ai_ops") != 0 || store.get("s-up|ops") != 0 {
		t.Fatalf("a refused upscale spent an allowance: ai_ops %d ops %d", store.get("s-up|ai_ops"), store.get("s-up|ops"))
	}
	if _, hasJob := body["jobId"]; hasJob {
		t.Fatal("a refused upscale answered with a job id")
	}
	entries, _ := os.ReadDir(cfg.UploadDir)
	if len(entries) != 0 {
		t.Fatalf("the refused upload was left on disk: %v", entries)
	}

	// No scale means 4x (the converter's default), refused the same way.
	if w := postUpscale(r, img, upscaleOptions(nil), "s-up"); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("default scale: %d, want 422", w.Code)
	}

	// 2x fits: the check lets it through (the rest of the upload is the
	// ordinary path, covered by TestUploadFileSpendsTheJobsAllowance).
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/upload", nil)
	src := filepath.Join(t.TempDir(), "in.png")
	if err := os.WriteFile(src, img, 0o644); err != nil {
		t.Fatal(err)
	}
	if refuseUpscaleOutput(c, cfg, upscaleOptions(float64(2)), src) {
		t.Fatal("2x within the limit was refused")
	}
	// Any other operation is never checked.
	if refuseUpscaleOutput(c, cfg, map[string]interface{}{"format": "png"}, src) {
		t.Fatal("a plain conversion was checked against the upscale limit")
	}
	_ = h
}

// MM195 decision 3 and acceptance 2: 8x while AI_UPSCALE_8X_ENABLED is off,
// and any size but 2, 4 or 8, are refused by the real upload handler with a
// 400 before an allowance is chosen or a byte saved. With the switch on, 8x
// gets past the check and spends one AI job like every other size.
func TestUploadRefuses8xWhileOffBeforeSpending(t *testing.T) {
	cfg := config.Load()
	if cfg.AIUpscale8xEnabled {
		t.Fatal("8x must ship switched off")
	}
	store := &ledgerStore{}
	r, _ := upscaleUploadRouter(t, cfg, store)
	img := upscalePNGBytes(t, 16, 16)
	for _, scale := range []interface{}{float64(8), float64(3), float64(16), "big", 4.5} {
		w := postUpscale(r, img, upscaleOptions(scale), "s-8x")
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "upscale_scale") {
			t.Fatalf("scale %v: %d %s, want 400 upscale_scale", scale, w.Code, w.Body.String())
		}
		if w.Header().Get(middleware.HeaderQuotaMetric) != "" {
			t.Errorf("scale %v: an allowance was chosen before the refusal", scale)
		}
	}
	if w := postUpscale(r, img, upscaleOptions(float64(8)), "s-8x"); !strings.Contains(w.Body.String(), services.Upscale8xOffMessage) {
		t.Errorf("8x off message: %s", w.Body.String())
	}
	if store.get("s-8x|ai_ops") != 0 || store.get("s-8x|ops") != 0 {
		t.Fatal("a refused size spent an allowance")
	}

	cfg.AIUpscale8xEnabled = true
	r, _ = upscaleUploadRouter(t, cfg, store)
	w := postUpscale(r, img, upscaleOptions(float64(8)), "s-8x-on")
	if w.Code != http.StatusOK || w.Header().Get(middleware.HeaderQuotaMetric) != models.MetricAIOps {
		t.Fatalf("8x on: %d %q %s, want 200 charged to ai_ops", w.Code, w.Header().Get(middleware.HeaderQuotaMetric), w.Body.String())
	}
	if store.get("s-8x-on|ai_ops") != 1 {
		t.Fatalf("8x spent %d AI jobs, want exactly 1", store.get("s-8x-on|ai_ops"))
	}
}

// MM195 decision 5: one AI job per run, whatever the size.
func TestUpscaleSpendsOneAIJobAtEverySize(t *testing.T) {
	for _, s := range []float64{2, 4, 8} {
		if got := QuotaMetricForJob(upscaleOptions(s)); got != models.MetricAIOps {
			t.Errorf("%vx spends %q, want ai_ops", s, got)
		}
	}
}
