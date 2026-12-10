package handlers

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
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

func splitOptions(stems interface{}) map[string]interface{} {
	ai := map[string]interface{}{"enabled": true, "operation": services.AIAudioOpSplitStems}
	if stems != nil {
		ai["stems"] = stems
	}
	return map[string]interface{}{"format": "auto", "ai": ai}
}

// MM201 decision 4: one AI job per split, whatever the count.
func TestSplitStemsSpendsOneAIJob(t *testing.T) {
	for _, n := range []int{2, 4, 6} {
		if got := QuotaMetricForJob(splitOptions(float64(n))); got != models.MetricAIOps {
			t.Errorf("stems=%d spends %q, want ai_ops", n, got)
		}
	}
}

// MM201 decision 3: the result is <name>_stems.zip, written as converted.zip
// (a resultFilePrefixes name), whatever the stem format inside.
func TestSplitStemsResultIsANamedZip(t *testing.T) {
	h := &ConversionHandler{}
	for _, tc := range []struct{ file, mime string }{
		{"My Song.mp3", "audio/mpeg"}, {"My Song.wav", "audio/wav"}, {"My Song.mp4", "video/mp4"},
	} {
		job := &models.ConversionJob{OriginalFile: models.OriginalFileInfo{Name: tc.file, Type: tc.mime},
			Options: splitOptions(float64(4))}
		if got := h.getOutputExtension(job); got != ".zip" {
			t.Errorf("%s: extension %q, want .zip", tc.file, got)
		}
		if got := h.getOutputFilename(job); got != "My Song_stems.zip" {
			t.Errorf("%s: result name %q, want My Song_stems.zip", tc.file, got)
		}
		if got := h.outputPath(job, "/out"); got != "/out/converted.zip" {
			t.Errorf("%s: output path %q", tc.file, got)
		}
	}
	// The two vocal jobs are untouched (one stem, its own format).
	vocal := stemJob("Song.mp3", "audio/mpeg", "auto", services.AIAudioOpRemoveVocals)
	if got := h.getOutputFilename(vocal); got != "Song_converted.mp3" {
		t.Errorf("remove_vocals result %q", got)
	}
}

// The stem format inside the ZIP is resolved like a vocal stem (MM81): the
// upload rewrites "auto" to the concrete format before the job exists.
func TestSplitStemsResolvesTheStemFormat(t *testing.T) {
	opts := splitOptions(float64(2))
	resolveStemFormatOption(t.Context(), nil, opts, "Song.wav", "audio/wav", "")
	if opts["format"] != "flac" {
		t.Fatalf("format = %v, want flac", opts["format"])
	}
	opts = splitOptions(float64(2))
	resolveStemFormatOption(t.Context(), nil, opts, "Song.mp3", "audio/mpeg", "")
	if opts["format"] != "mp3" {
		t.Fatalf("format = %v, want mp3", opts["format"])
	}
}

func TestInvalidStemCount(t *testing.T) {
	off := &config.Config{}
	on := &config.Config{Demucs6SEnabled: true}
	for _, tc := range []struct {
		name string
		opts map[string]interface{}
		cfg  *config.Config
		want string
	}{
		{"two", splitOptions(float64(2)), off, ""},
		{"four", splitOptions(float64(4)), off, ""},
		{"four as text", splitOptions("4"), off, ""},
		{"six off", splitOptions(float64(6)), off, "six stems are not available yet"},
		{"six on", splitOptions(float64(6)), on, ""},
		{"six nil cfg", splitOptions(float64(6)), nil, "six stems are not available yet"},
		{"three", splitOptions(float64(3)), on, "unsupported stem count 3"},
		{"missing", splitOptions(nil), on, "split_stems needs ai.stems"},
		{"other op ignores stems", map[string]interface{}{"ai": map[string]interface{}{
			"enabled": true, "operation": services.AIAudioOpRemoveVocals, "stems": float64(9)}}, off, ""},
		{"disabled ai ignored", map[string]interface{}{"ai": map[string]interface{}{
			"enabled": false, "operation": services.AIAudioOpSplitStems}}, off, ""},
	} {
		got := invalidStemCount(tc.opts, tc.cfg)
		if (tc.want == "" && got != "") || (tc.want != "" && !strings.Contains(got, tc.want)) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	// A count typed as text is normalised to the number the converter reads.
	opts := splitOptions("4")
	_ = invalidStemCount(opts, off)
	if n := opts["ai"].(map[string]interface{})["stems"]; n != 4 {
		t.Fatalf("normalised stems = %#v, want 4", n)
	}
}

// MM201 acceptance 2: an unknown count, and six while the switch is off, are
// refused by the real upload handler with a 400 before any allowance is spent
// or byte saved (so before any GPU).
func TestUploadRefusesABadStemCountBeforeSpending(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := config.Load()
	cfg.UploadDir, cfg.OutputDir, cfg.TempDir = t.TempDir(), t.TempDir(), t.TempDir()
	cfg.MaxFileSize = 1 << 20
	cfg.Demucs6SEnabled = false
	store := &ledgerStore{}
	h := &ConversionHandler{cfg: cfg, inspector: services.NewMediaInspector(5 * time.Second), jobManager: services.NewJobManager()}
	r := gin.New()
	api := r.Group("/api")
	api.Use(middleware.DeferQuota(middleware.QuotaConfig{Store: store, Registry: tiers.New(cfg), Enabled: true, IPHashSecret: []byte("salt")}))
	api.POST("/upload", h.UploadFile)
	post := func(opts map[string]interface{}) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", "song.unknownext")
		_, _ = fw.Write([]byte("not a media file"))
		raw, _ := json.Marshal(opts)
		_ = mw.WriteField("options", string(raw))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/upload", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-MM-Session-ID", "s-stems")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	for _, stems := range []interface{}{float64(3), float64(6), nil, "lots"} {
		w := post(splitOptions(stems))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("stems=%v: %d %s, want 400", stems, w.Code, w.Body.String())
		}
		if w.Header().Get(middleware.HeaderQuotaMetric) != "" {
			t.Errorf("stems=%v: an allowance was chosen (%q) before the refusal", stems, w.Header().Get(middleware.HeaderQuotaMetric))
		}
		if !strings.Contains(w.Body.String(), "stem") {
			t.Errorf("stems=%v: body %s", stems, w.Body.String())
		}
	}
	if store.get("s-stems|ai_ops") != 0 || store.get("s-stems|ops") != 0 {
		t.Fatal("a refused stem count spent an allowance")
	}
	// A valid count gets past the check and is charged to ai_ops (then refunded,
	// as the fake file is not media).
	w := post(splitOptions(float64(4)))
	if w.Header().Get(middleware.HeaderQuotaMetric) != models.MetricAIOps {
		t.Fatalf("stems=4: metric %q, want ai_ops (%d %s)", w.Header().Get(middleware.HeaderQuotaMetric), w.Code, w.Body.String())
	}
}
