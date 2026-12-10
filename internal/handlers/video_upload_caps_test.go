package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// MM185 decision 3: the presigned video route (the one the site uses for every
// video) applies the same plan checks as the multipart /api/upload route: the
// plan's file-size cap on presign and on complete, and, after a probe, the
// plan's length cap. Before MM185 it applied only the deployment ceiling.

const capsTestKey = "videos/20261210/sess-1/clip.mp4"

// fakeS3 serves one object for HEAD and GET under path-style addressing.
func fakeS3(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/"+capsTestKey) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func capsTestConfig(t *testing.T) *config.Config {
	cfg := config.Load()
	dir := t.TempDir()
	cfg.UploadDir = filepath.Join(dir, "uploads")
	cfg.OutputDir = filepath.Join(dir, "outputs")
	cfg.S3Bucket = "test-bucket"
	cfg.S3PresignTTL = 15 * time.Minute
	cfg.MaxVideoUpload = 1 << 30
	cfg.CommandTimeout = 60 * time.Second
	return cfg
}

func capsTestHandler(t *testing.T, cfg *config.Config, s3URL string) *ConversionHandler {
	opts := s3.Options{
		Region:       "us-east-1",
		Credentials:  aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("t", "t", "")),
		UsePathStyle: true,
	}
	if s3URL != "" {
		opts.BaseEndpoint = aws.String(s3URL)
	}
	client := s3.New(opts)
	return &ConversionHandler{
		jobManager:      services.NewJobManager(),
		converter:       services.NewConverter(cfg),
		cfg:             cfg,
		inspector:       services.NewMediaInspector(cfg.CommandTimeout),
		s3Client:        client,
		s3Presign:       s3.NewPresignClient(client),
		enqueueAnalysis: func(services.AnalysisJob) {},
	}
}

// capsRouter mounts the two routes behind TierContext for an anonymous caller.
func capsRouter(cfg *config.Config, h *ConversionHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.TierContext(middleware.TierConfig{Store: userStore{nil}, Registry: tiers.New(cfg)}, true))
	r.POST("/video-upload/presign", h.PresignVideoUpload)
	r.POST("/video-upload/complete", h.CompleteVideoUpload)
	return r
}

func postJSON(r http.Handler, path string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func TestPresignVideoUploadAppliesPlanFileCap(t *testing.T) {
	cfg := capsTestConfig(t)
	cfg.TierAnonMaxFileBytes = 5 << 20 // the plan cap, under the deployment ceiling
	r := capsRouter(cfg, capsTestHandler(t, cfg, ""))

	over := postJSON(r, "/video-upload/presign", gin.H{"fileName": "a.mp4", "contentType": "video/mp4", "fileSizeBytes": (5 << 20) + 1})
	if over.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over the plan cap: got %d %s, want 413", over.Code, over.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(over.Body.Bytes(), &body)
	if body["reason"] != "plan_file_size" || body["limitBytes"] != float64(5<<20) {
		t.Errorf("over the plan cap: body %v, want reason plan_file_size with limitBytes", body)
	}

	under := postJSON(r, "/video-upload/presign", gin.H{"fileName": "a.mp4", "contentType": "video/mp4", "fileSizeBytes": 5 << 20})
	if under.Code != http.StatusCreated {
		t.Fatalf("at the plan cap: got %d %s, want 201", under.Code, under.Body.String())
	}

	// The deployment ceiling still wins when it is the tighter of the two.
	cfg.MaxVideoUpload = 1 << 20
	ceiling := postJSON(r, "/video-upload/presign", gin.H{"fileName": "a.mp4", "contentType": "video/mp4", "fileSizeBytes": (1 << 20) + 1})
	_ = json.Unmarshal(ceiling.Body.Bytes(), &body)
	if ceiling.Code != http.StatusRequestEntityTooLarge || body["reason"] != "file_size" {
		t.Errorf("over the deployment ceiling: got %d %v, want 413 reason file_size", ceiling.Code, body)
	}
}

func TestCompleteVideoUploadAppliesPlanFileCap(t *testing.T) {
	cfg := capsTestConfig(t)
	cfg.TierAnonMaxFileBytes = 1000
	srv := fakeS3(t, bytes.Repeat([]byte{0}, 1001))
	r := capsRouter(cfg, capsTestHandler(t, cfg, srv.URL))

	w := postJSON(r, "/video-upload/complete", gin.H{"s3Key": capsTestKey, "fileName": "clip.mp4", "options": gin.H{"format": "mp4"}})
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "plan_file_size") {
		t.Fatalf("stored object over the plan cap: got %d %s, want 413 plan_file_size", w.Code, w.Body.String())
	}
}

// generateClip writes a tiny real MP4 of the given length, or skips.
func generateClip(t *testing.T, seconds int) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	path := filepath.Join(t.TempDir(), "clip.mp4")
	out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc=size=160x90:rate=10:duration="+strconv.Itoa(seconds),
		"-c:v", "libx264", "-pix_fmt", "yuv420p", path).CombinedOutput()
	if err != nil {
		t.Skipf("cannot generate a clip: %v: %s", err, out)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCompleteVideoUploadProbesAndAppliesPlanLengthCap(t *testing.T) {
	clip := generateClip(t, 3)
	cfg := capsTestConfig(t)
	cfg.TierAnonMaxVideoSeconds = 2 // the plan's length cap, under the 3 s clip
	srv := fakeS3(t, clip)
	h := capsTestHandler(t, cfg, srv.URL)
	r := capsRouter(cfg, h)

	w := postJSON(r, "/video-upload/complete", gin.H{"s3Key": capsTestKey, "fileName": "clip.mp4", "fileSizeBytes": len(clip), "options": gin.H{"format": "mp4"}})
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "video_duration") {
		t.Fatalf("3 s clip on a 2 s plan: got %d %s, want 413 video_duration", w.Code, w.Body.String())
	}
	// Refused before a job exists, and nothing is left staged.
	entries, _ := os.ReadDir(cfg.UploadDir)
	for _, e := range entries {
		left, _ := os.ReadDir(filepath.Join(cfg.UploadDir, e.Name()))
		if len(left) > 0 {
			t.Errorf("staged upload left behind in %s: %v", e.Name(), left)
		}
	}

	// Within the cap the job is accepted.
	cfg.TierAnonMaxVideoSeconds = 10
	r = capsRouter(cfg, h)
	ok := postJSON(r, "/video-upload/complete", gin.H{"s3Key": capsTestKey, "fileName": "clip.mp4", "fileSizeBytes": len(clip), "options": gin.H{"format": "bogus"}})
	if ok.Code != http.StatusOK || !strings.Contains(ok.Body.String(), "jobId") {
		t.Fatalf("3 s clip on a 10 s plan: got %d %s, want 200 with a jobId", ok.Code, ok.Body.String())
	}
	// The bogus format fails the job at once; wait for it so the temp dir is quiet.
	var resp models.UploadResponse
	_ = json.Unmarshal(ok.Body.Bytes(), &resp)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if job, err := h.jobManager.GetJob(resp.JobID); err == nil && (job.Status == models.StatusFailed || job.Status == models.StatusCompleted) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the accepted job never reached a terminal state")
}

// MM185 decision 2: a target too small for the video's length is refused at
// /complete, before any encoding, with the smallest size that would work.
func TestCompleteVideoUploadRefusesTargetTooSmall(t *testing.T) {
	clip := generateClip(t, 3)
	cfg := capsTestConfig(t)
	srv := fakeS3(t, clip)
	h := capsTestHandler(t, cfg, srv.URL)
	r := capsRouter(cfg, h)

	w := postJSON(r, "/video-upload/complete", gin.H{"s3Key": capsTestKey, "fileName": "clip.mp4", "fileSizeBytes": len(clip),
		"options": gin.H{"format": "mp4", "quality": "medium", "speed": 1, "targetSizeBytes": services.MinVideoTargetBytes}})
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("3 s into the minimum target: got %d %s, want 422", w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	min, _ := body["minimumBytes"].(float64)
	if body["reason"] != "target_too_small" || min <= float64(services.MinVideoTargetBytes) || !strings.Contains(body["error"].(string), "MB") {
		t.Errorf("refusal body %v: want reason target_too_small, minimumBytes over the target, a message in MB", body)
	}

	// A crf beside the target is refused as invalid (400), not encoded.
	bad := postJSON(r, "/video-upload/complete", gin.H{"s3Key": capsTestKey, "fileName": "clip.mp4", "fileSizeBytes": len(clip),
		"options": gin.H{"format": "mp4", "crf": 23, "targetSizeBytes": 5_000_000}})
	if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), "target_invalid") {
		t.Errorf("crf with a target: got %d %s, want 400 target_invalid", bad.Code, bad.Body.String())
	}

	// The suggested minimum itself is accepted, and the job's result lands
	// under it (a real two-pass encode through the handler).
	ok := postJSON(r, "/video-upload/complete", gin.H{"s3Key": capsTestKey, "fileName": "clip.mp4", "fileSizeBytes": len(clip),
		"options": gin.H{"format": "mp4", "quality": "medium", "speed": 1, "preserveAspectRatio": true, "targetSizeBytes": min}})
	if ok.Code != http.StatusOK {
		t.Fatalf("the suggested minimum must be accepted: %d %s", ok.Code, ok.Body.String())
	}
	var resp models.UploadResponse
	_ = json.Unmarshal(ok.Body.Bytes(), &resp)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		job, err := h.jobManager.GetJob(resp.JobID)
		if err == nil && job.Status == models.StatusFailed {
			t.Fatalf("the job failed: %s", job.Error)
		}
		if err == nil && job.Status == models.StatusCompleted {
			if job.ResultSizeBytes <= 0 || job.ResultSizeBytes > int64(min) {
				t.Errorf("result %d bytes for a %d target", job.ResultSizeBytes, int64(min))
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the job never finished")
}
