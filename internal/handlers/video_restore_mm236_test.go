package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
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

// MM236: the restoration start route charges one AI job per started
// RESTORE_AI_JOB_SECONDS, all or nothing; the clip limit and the long-video
// mode come from the caller's plan.

// restoreLedger is a real per-key counter (so charges and refunds read back)
// that resolves every signed-in caller to one user row.
type restoreLedger struct {
	mu     sync.Mutex
	user   *models.User
	counts map[string]int64
}

func (*restoreLedger) Enabled() bool { return true }
func (s *restoreLedger) UserByFirebaseUID(context.Context, string) (*models.User, error) {
	return s.user, nil
}
func (s *restoreLedger) IncrementUsage(_ context.Context, _ models.UsageSubjectKind, key, metric string, _ time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.counts == nil {
		s.counts = map[string]int64{}
	}
	s.counts[key+"|"+metric]++
	return s.counts[key+"|"+metric], nil
}
func (s *restoreLedger) DecrementUsage(_ context.Context, _ models.UsageSubjectKind, key, metric string, _ time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.counts[key+"|"+metric] > 0 {
		s.counts[key+"|"+metric]--
	}
	return s.counts[key+"|"+metric], nil
}
func (s *restoreLedger) aiOps() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, v := range s.counts {
		if len(k) > 7 && k[len(k)-7:] == "|ai_ops" {
			n += v
		}
	}
	return n
}

func restoreMM236Config(t *testing.T) *config.Config {
	cfg := capsTestConfig(t)
	cfg.RestoreEnabled = true
	cfg.RestoreMaxClipSeconds = 15
	cfg.RestoreMaxFrames = 450
	cfg.RestoreAIJobSeconds = 15
	cfg.RestoreChunkFrames = 450
	cfg.RestoreLongModels = []string{"realesrgan", "basicvsrpp"}
	cfg.RestoreTiers = config.RestoreTierConfig{
		Anon:    config.RestoreTierRow{ClipSeconds: 15},
		Free:    config.RestoreTierRow{ClipSeconds: 30},
		Premium: config.RestoreTierRow{ClipSeconds: 30, LongSeconds: 300},
		Pro:     config.RestoreTierRow{ClipSeconds: 30, LongSeconds: 600},
	}
	cfg.TierAnonAIOpsPerDay = 3
	cfg.TierFreeAIOpsPerDay = 10
	cfg.TierPremiumAIOpsPerDay = 100
	// The realesrgan binary only has to exist for ModelAvailability.
	cfg.RealESRGANBin = "/bin/sh"
	return cfg
}

// restoreMM236Router mounts capabilities and start behind TierContext and
// DeferQuota, the same chain production uses. The pipeline goroutine is
// started for real; it fails fast on the fake S3 download, which is the
// failed-job refund path.
func restoreMM236Router(t *testing.T, cfg *config.Config, ledger *restoreLedger, signedIn bool) *gin.Engine {
	r, _ := restoreMM236RouterJobs(t, cfg, ledger, signedIn)
	return r
}

// waitRestoreJob waits until the started job has finished (it fails on the
// fake object), so its goroutine is done before TempDir cleanup runs.
func waitRestoreJob(t *testing.T, jm *services.JobManager, w *httptest.ResponseRecorder) {
	t.Helper()
	var resp models.RestoreStartResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if job, err := jm.GetJob(resp.JobID); err == nil && (job.Status == models.StatusFailed || job.Status == models.StatusCompleted) {
			time.Sleep(50 * time.Millisecond) // the deferred workspace cleanup
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish", resp.JobID)
}

func restoreMM236RouterJobs(t *testing.T, cfg *config.Config, ledger *restoreLedger, signedIn bool) (*gin.Engine, *services.JobManager) {
	gin.SetMode(gin.TestMode)
	srv := fakeS3(t, bytes.Repeat([]byte{0}, 2048))
	client := s3.New(s3.Options{
		Region:       "us-east-1",
		Credentials:  aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("t", "t", "")),
		UsePathStyle: true,
		BaseEndpoint: aws.String(srv.URL),
	})
	jm := services.NewJobManager()
	h := NewVideoRestoreHandler(jm, cfg, client, nil, nil, nil)
	reg := tiers.New(cfg)
	r := gin.New()
	r.Use(func(g *gin.Context) {
		if signedIn {
			g.Set(middleware.CtxPrincipal, &middleware.Principal{UID: "uid-1", Email: "user@example.com", EmailVerified: true})
		}
		g.Next()
	})
	r.Use(middleware.TierContext(middleware.TierConfig{Store: ledger, Registry: reg}, true))
	quota := middleware.DeferQuota(middleware.QuotaConfig{Store: ledger, Registry: reg, Enabled: true, IPHashSecret: []byte("s")})
	r.GET("/video-restore/capabilities", h.GetRestoreCapabilities)
	r.POST("/video-restore/start", quota, h.StartVideoRestore)
	return r, jm
}

func restoreStartBody(mode string, start, end float64, models ...string) map[string]any {
	body := map[string]any{"s3Key": capsTestKey, "clipStartSeconds": start, "clipEndSeconds": end, "models": models}
	if mode != "" {
		body["mode"] = mode
	}
	return body
}

func TestRestoreCapabilitiesArePerPlan(t *testing.T) {
	cfg := restoreMM236Config(t)

	anon := restoreMM236Router(t, cfg, &restoreLedger{}, false)
	w := httptest.NewRecorder()
	anon.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/video-restore/capabilities", nil))
	var caps models.RestoreCapabilitiesResponse
	_ = json.Unmarshal(w.Body.Bytes(), &caps)
	if w.Code != 200 || caps.MaxClipSeconds != 15 || caps.Long.Allowed || !caps.Long.Offered || caps.AIJobSeconds != 15 {
		t.Fatalf("anonymous caps: %d %+v", w.Code, caps)
	}
	if cc := w.Header().Get("Cache-Control"); cc == "" || cc[:7] != "private" {
		t.Fatalf("per-caller answer must be private, got %q", cc)
	}

	pro := restoreMM236Router(t, cfg, &restoreLedger{user: &models.User{ID: "u", Tier: "pro"}}, true)
	w = httptest.NewRecorder()
	pro.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/video-restore/capabilities", nil))
	_ = json.Unmarshal(w.Body.Bytes(), &caps)
	if caps.MaxClipSeconds != 30 || caps.MaxFrames != 900 || !caps.Long.Allowed || caps.Long.MaxSeconds != 600 {
		t.Fatalf("pro caps: %+v", caps)
	}
}

func TestRestoreStartPlanClipLimit(t *testing.T) {
	cfg := restoreMM236Config(t)
	anon := restoreMM236Router(t, cfg, &restoreLedger{}, false)
	if w := postJSON(anon, "/video-restore/start", restoreStartBody("", 0, 20, "realesrgan")); w.Code != 400 {
		t.Fatalf("anonymous 20 s clip over the 15 s limit: %d %s", w.Code, w.Body.String())
	}
	free, jm := restoreMM236RouterJobs(t, cfg, &restoreLedger{user: &models.User{ID: "u", Tier: "free"}}, true)
	w := postJSON(free, "/video-restore/start", restoreStartBody("", 0, 20, "realesrgan"))
	if w.Code != 202 {
		t.Fatalf("free 20 s clip under the 30 s limit: %d %s", w.Code, w.Body.String())
	}
	waitRestoreJob(t, jm, w)
}

func TestRestoreStartLongModeNeedsPlan(t *testing.T) {
	cfg := restoreMM236Config(t)
	for _, c := range []struct {
		name    string
		user    *models.User
		signed  bool
		upgrade string
	}{
		{"anonymous", nil, false, "premium"},
		{"free", &models.User{ID: "u", Tier: "free"}, true, "premium"},
	} {
		r := restoreMM236Router(t, cfg, &restoreLedger{user: c.user}, c.signed)
		w := postJSON(r, "/video-restore/start", restoreStartBody("long", 0, 60, "realesrgan"))
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != 403 || body["error"] != "restore_long_not_in_plan" || body["upgradePath"] != c.upgrade {
			t.Errorf("%s: %d %v", c.name, w.Code, body)
		}
	}
	// With the free plan given long mode, anonymous callers are told to sign up.
	cfg.RestoreTiers.Free.LongSeconds = 60
	r := restoreMM236Router(t, cfg, &restoreLedger{}, false)
	w := postJSON(r, "/video-restore/start", restoreStartBody("long", 0, 60, "realesrgan"))
	if w.Code != 403 || !bytes.Contains(w.Body.Bytes(), []byte(`"upgradePath":"signup"`)) {
		t.Errorf("anonymous with a free long plan: %d %s", w.Code, w.Body.String())
	}

	bad := postJSON(r, "/video-restore/start", restoreStartBody("sideways", 0, 10, "realesrgan"))
	if bad.Code != 400 {
		t.Errorf("unknown mode: %d", bad.Code)
	}
}

func TestRestoreStartLongModeRules(t *testing.T) {
	cfg := restoreMM236Config(t)
	ledger := &restoreLedger{user: &models.User{ID: "u", Tier: "premium"}}
	r := restoreMM236Router(t, cfg, ledger, true)
	if w := postJSON(r, "/video-restore/start", restoreStartBody("long", 0, 60, "realesrgan", "basicvsrpp")); w.Code != 400 {
		t.Errorf("two models in long mode: %d %s", w.Code, w.Body.String())
	}
	if w := postJSON(r, "/video-restore/start", restoreStartBody("long", 0, 60, "vrt")); w.Code != 400 {
		t.Errorf("a model not offered for long videos: %d %s", w.Code, w.Body.String())
	}
	if w := postJSON(r, "/video-restore/start", restoreStartBody("long", 0, 301, "realesrgan")); w.Code != 400 {
		t.Errorf("premium 301 s over the 300 s limit: %d %s", w.Code, w.Body.String())
	}
	if ledger.aiOps() != 0 {
		t.Fatalf("refused requests must not spend: %d", ledger.aiOps())
	}
}

func TestRestoreStartChargesPerStartedUnit(t *testing.T) {
	cfg := restoreMM236Config(t)
	ledger := &restoreLedger{user: &models.User{ID: "u", Tier: "free"}}
	r, jm := restoreMM236RouterJobs(t, cfg, ledger, true)

	w := postJSON(r, "/video-restore/start", restoreStartBody("", 0, 20, "realesrgan"))
	if w.Code != 202 {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	// 20 s at 15 s a unit = 2 AI jobs, counted at the start.
	if got := w.Header().Get(middleware.HeaderQuotaRemaining); got != "8" {
		t.Fatalf("two of ten units spent, remaining header %q", got)
	}
	// The pipeline then fails (the fake S3 object is not a video) and every
	// unit comes back.
	waitRestoreJob(t, jm, w)
	if got := ledger.aiOps(); got != 0 {
		t.Fatalf("a failed job refunds every unit, %d still counted", got)
	}
}

func TestRestoreStartAllOrNothing(t *testing.T) {
	cfg := restoreMM236Config(t)
	cfg.TierFreeAIOpsPerDay = 3
	ledger := &restoreLedger{user: &models.User{ID: "u", Tier: "free"}}
	ledger.counts = map[string]int64{}
	r := restoreMM236Router(t, cfg, ledger, true)
	// Two units already used today; a 30 s clip needs two more.
	ledger.mu.Lock()
	ledger.counts["u|ai_ops"] = 2
	ledger.mu.Unlock()
	w := postJSON(r, "/video-restore/start", restoreStartBody("", 0, 30, "realesrgan"))
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != 429 || body["error"] != "quota_exceeded" || body["needed"] != 2.0 {
		t.Fatalf("over the allowance: %d %v", w.Code, body)
	}
	if got := ledger.aiOps(); got != 2 {
		t.Fatalf("all or nothing: usage should stay 2, got %d", got)
	}
}
