package handlers

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
)

func removeBackgroundJob(opts map[string]interface{}) *models.ConversionJob {
	return &models.ConversionJob{ID: "j", Options: opts, OriginalFile: models.OriginalFileInfo{Name: "shoe photo.jpg", Type: "image/jpeg"}}
}

// MM218: the background remover's result file carries the chosen format's
// extension (so the download name, the served type and job_completed's
// output_format all follow it); no format, or any other, is .png as before.
// ai_upscale keeps its PNG rule.
func TestAIImageExtension_RemoveBackgroundFollowsTheFormat(t *testing.T) {
	h := &ConversionHandler{}
	rb := func(format string) map[string]interface{} {
		opts := map[string]interface{}{"ai": map[string]interface{}{"enabled": true, "operation": "remove_background"}}
		if format != "" {
			opts["format"] = format
		}
		return opts
	}
	cases := map[string]string{"": ".png", "png": ".png", "webp": ".webp", "jpg": ".jpg", "jpeg": ".jpg", "gif": ".png", "svg": ".png"}
	for format, want := range cases {
		job := removeBackgroundJob(rb(format))
		if got := h.getOutputExtension(job); got != want {
			t.Errorf("format %q: extension %q, want %q", format, got, want)
		}
	}
	if got := h.getOutputFilename(removeBackgroundJob(rb("webp"))); !strings.HasSuffix(got, ".webp") {
		t.Errorf("download name %q must end in .webp", got)
	}
	upscale := map[string]interface{}{"format": "webp", "ai": map[string]interface{}{"enabled": true, "operation": "ai_upscale"}}
	if got := h.getOutputExtension(removeBackgroundJob(upscale)); got != ".png" {
		t.Errorf("ai_upscale must stay .png, got %q", got)
	}
}

// MM218: an upload asking for a fill other than white or black is a 400
// before the allowance is spent or a byte is saved; white, black and no fill
// get past the check (here to the unsupported-file refusal).
func TestUploadFile_RefusesAnUnknownBackgroundFill(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := config.Load()
	cfg.UploadDir, cfg.OutputDir, cfg.TempDir = t.TempDir(), t.TempDir(), t.TempDir()
	cfg.MaxFileSize = 1 << 20
	h := &ConversionHandler{cfg: cfg, inspector: services.NewMediaInspector(5 * time.Second), jobManager: services.NewJobManager()}
	r := gin.New()
	r.POST("/api/upload", h.UploadFile)

	post := func(fill interface{}) *httptest.ResponseRecorder {
		ai := map[string]interface{}{"enabled": true, "operation": "remove_background"}
		if fill != nil {
			ai["backgroundFill"] = fill
		}
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", "notes.unknownext")
		_, _ = fw.Write([]byte("not a media file"))
		raw, _ := json.Marshal(map[string]interface{}{"format": "jpg", "ai": ai})
		_ = mw.WriteField("options", string(raw))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/upload", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	for _, bad := range []interface{}{"red", "#000000", "", 7} {
		if bad == "" {
			continue // an empty string is the default (white), not an error
		}
		w := post(bad)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "background fill") {
			t.Fatalf("fill %v: want 400 naming the background fill, got %d %s", bad, w.Code, w.Body.String())
		}
	}
	entries, _ := os.ReadDir(cfg.UploadDir)
	if len(entries) != 0 {
		t.Fatalf("a refused fill must save nothing, found %d entries", len(entries))
	}
	for _, ok := range []interface{}{nil, "white", "black", ""} {
		w := post(ok)
		if strings.Contains(w.Body.String(), "background fill") {
			t.Fatalf("fill %v must pass the check, got %d %s", ok, w.Code, w.Body.String())
		}
	}
}
