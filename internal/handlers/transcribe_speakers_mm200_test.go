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
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
)

// MM200 acceptance 2: speaker labels are refused cleanly (400, nothing saved,
// no allowance spent) while TRANSCRIBE_SPEAKERS_ENABLED is off; with it on,
// automatic and 2 to 8 pass and anything else is refused.
func TestUploadFile_SpeakersRefusedWhileTheSwitchIsOff(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newRouter := func(on bool) (*gin.Engine, *config.Config) {
		cfg := config.Load()
		cfg.UploadDir, cfg.OutputDir, cfg.TempDir = t.TempDir(), t.TempDir(), t.TempDir()
		cfg.MaxFileSize = 1 << 20
		cfg.TranscribeSpeakersEnabled = on
		h := &ConversionHandler{cfg: cfg, inspector: services.NewMediaInspector(5 * time.Second), jobManager: services.NewJobManager()}
		r := gin.New()
		r.POST("/api/upload", h.UploadFile)
		return r, cfg
	}
	post := func(r *gin.Engine, opts map[string]interface{}) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", "interview.unknownext")
		_, _ = fw.Write([]byte("not a media file"))
		raw, _ := json.Marshal(opts)
		_ = mw.WriteField("options", string(raw))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/upload", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	opts := func(extra map[string]interface{}) map[string]interface{} {
		o := map[string]interface{}{"mode": "transcribe", "format": "vtt"}
		for k, v := range extra {
			o[k] = v
		}
		return o
	}

	off, offCfg := newRouter(false)
	w := post(off, opts(map[string]interface{}{"speakers": true}))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "speaker labels are not available") {
		t.Fatalf("switch off: want 400, got %d %s", w.Code, w.Body.String())
	}
	if entries, _ := os.ReadDir(offCfg.UploadDir); len(entries) != 0 {
		t.Fatalf("a refused job must save nothing, found %d entries", len(entries))
	}
	// Off, false or absent still pass the check (here to the unsupported-file refusal).
	for _, extra := range []map[string]interface{}{nil, {"speakers": false}, {"wordTimings": true}} {
		if w := post(off, opts(extra)); strings.Contains(w.Body.String(), "speaker") || strings.Contains(w.Body.String(), "wordTimings") {
			t.Fatalf("%v must pass the check, got %d %s", extra, w.Code, w.Body.String())
		}
	}

	on, _ := newRouter(true)
	for _, good := range []interface{}{nil, "auto", 0, 2, 8, "5"} {
		w := post(on, opts(map[string]interface{}{"speakers": true, "speakerCount": good}))
		if strings.Contains(w.Body.String(), "speaker") {
			t.Fatalf("count %v must pass, got %d %s", good, w.Code, w.Body.String())
		}
	}
	for _, bad := range []interface{}{1, 9, 2.5, "lots", true} {
		w := post(on, opts(map[string]interface{}{"speakers": true, "speakerCount": bad}))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "speakerCount") {
			t.Fatalf("count %v: want 400, got %d %s", bad, w.Code, w.Body.String())
		}
	}
	for _, bad := range []map[string]interface{}{{"speakers": "yes"}, {"wordTimings": "yes"}} {
		if w := post(on, opts(bad)); w.Code != http.StatusBadRequest {
			t.Fatalf("%v: want 400, got %d %s", bad, w.Code, w.Body.String())
		}
	}
	// Another tool's "speakers" key is not this check's business.
	if w := post(off, map[string]interface{}{"format": "mp3", "speakers": true}); strings.Contains(w.Body.String(), "speaker") {
		t.Fatalf("a non-transcription job must not be refused for speakers: %s", w.Body.String())
	}
}

// The job's options reach the transcription service: speakers, the count
// (a number, a typed string or auto) and word timings.
func TestTranscribeOptionsFromJob(t *testing.T) {
	got := transcribeOptionsFromJob(map[string]interface{}{"mode": "transcribe", "format": "json", "language": "de", "speakers": true, "speakerCount": float64(3), "wordTimings": true})
	want := services.TranscribeOptions{Format: "json", Language: "de", Speakers: true, SpeakerCount: 3, WordTimestamps: true}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got := transcribeOptionsFromJob(map[string]interface{}{"format": "srt"}); got != (services.TranscribeOptions{Format: "srt"}) {
		t.Fatalf("defaults: %+v", got)
	}
	if got := transcribeOptionsFromJob(map[string]interface{}{"speakers": true, "speakerCount": "auto"}); got.SpeakerCount != 0 || !got.Speakers {
		t.Fatalf("auto: %+v", got)
	}
}
