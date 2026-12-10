package handlers

import (
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// MM182: a finished standard job reports the size of the file the visitor
// downloads, so the result page can show "before, after, saved". The job runs
// through processConversion for real (image -> PDF is the converter's pure-Go
// path, no ImageMagick or ffmpeg needed), then the size on the job, the JSON
// GET /job/:id returns and the bytes GET /download/:jobId serves must agree.
func TestProcessConversionRecordsResultSize(t *testing.T) {
	SetResultOwnershipEnforce(true)
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	cfg := &config.Config{OutputDir: filepath.Join(dir, "outputs"), CommandTimeout: time.Minute}
	jm := services.NewJobManager()
	conv := services.NewConverter(cfg)
	conv.SetJobManager(jm)
	h := &ConversionHandler{jobManager: jm, cfg: cfg, converter: conv}

	input := filepath.Join(dir, "photo.png")
	writeTestPNG(t, input, 64, 48)

	job := jm.CreateJob(models.OriginalFileInfo{Name: "photo.png", Type: "image/png"}, map[string]interface{}{"format": "pdf", "quality": 80})
	outDir := filepath.Join(cfg.OutputDir, job.ID)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.processConversion(job, input, outDir, nil)

	got, err := jm.GetJob(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != models.StatusCompleted {
		t.Fatalf("job status = %s (error %q), want completed", got.Status, got.Error)
	}
	st, err := os.Stat(h.outputPath(got, outDir))
	if err != nil {
		t.Fatalf("output file: %v", err)
	}
	if st.Size() == 0 || got.ResultSizeBytes != st.Size() {
		t.Fatalf("ResultSizeBytes = %d, output file is %d bytes", got.ResultSizeBytes, st.Size())
	}

	r := gin.New()
	r.Use(middleware.TierContext(middleware.TierConfig{Store: &jobRecordStore{}, Registry: tiers.New(&config.Config{})}, true))
	RegisterConversionRoutes(r, h)

	w := doGet(r, "/job/"+job.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /job: code %d", w.Code)
	}
	var body struct {
		ResultSizeBytes int64 `json:"resultSizeBytes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.ResultSizeBytes != st.Size() {
		t.Fatalf("GET /job resultSizeBytes = %d, want %d", body.ResultSizeBytes, st.Size())
	}

	dl := doGet(r, "/download/"+job.ID, nil)
	if dl.Code != http.StatusOK {
		t.Fatalf("GET /download: code %d", dl.Code)
	}
	if int64(dl.Body.Len()) != body.ResultSizeBytes {
		t.Fatalf("downloaded %d bytes, job reports %d", dl.Body.Len(), body.ResultSizeBytes)
	}
}

// A failed conversion carries no size, and a result that vanished before the
// stat leaves the size unset without failing anything.
func TestResultSizeAbsentWhenNoOutput(t *testing.T) {
	jm := services.NewJobManager()
	cfg := &config.Config{OutputDir: t.TempDir(), CommandTimeout: time.Minute}
	h := &ConversionHandler{jobManager: jm, cfg: cfg, converter: services.NewConverter(cfg)}

	failed := jm.CreateJob(models.OriginalFileInfo{Name: "a.png", Type: "image/png"}, map[string]interface{}{"format": "pdf", "quality": 80})
	h.processConversion(failed, filepath.Join(t.TempDir(), "missing.png"), t.TempDir(), nil)
	if j, _ := jm.GetJob(failed.ID); j.Status != models.StatusFailed || j.ResultSizeBytes != 0 {
		t.Fatalf("failed job: status %s, size %d", j.Status, j.ResultSizeBytes)
	}

	gone := jm.CreateJob(models.OriginalFileInfo{Name: "b.png", Type: "image/png"}, map[string]interface{}{"format": "png"})
	h.recordResultSize(gone, filepath.Join(t.TempDir(), "nothing.png"))
	if j, _ := jm.GetJob(gone.ID); j.ResultSizeBytes != 0 {
		t.Fatalf("missing output: size %d, want 0", j.ResultSizeBytes)
	}
}

func writeTestPNG(t *testing.T, path string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 5), uint8(x ^ y), 255})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}
