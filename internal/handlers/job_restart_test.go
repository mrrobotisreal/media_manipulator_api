package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// MM237: a job a restart cut off. GET /api/job/:id (and its SSE stream) used to
// answer 404 once the in-memory map was gone; now the durable record answers
// with a terminal failed snapshot and errorCode interrupted_by_restart, to the
// owner only.

func TestJobStatusAfterRestartAnswersFromTheRecord(t *testing.T) {
	rec := telemetry.JobRecord{Found: true, Status: "failed", Mode: "restore", ErrorMessage: models.InterruptedByRestartMessage,
		Sessions: []string{"sess-1"}, CreatedAt: time.Now().Add(-time.Minute)}
	r, _ := restartFixture(t, rec, nil)

	w := call(r, "GET", "/job/"+restartJob, "", map[string]string{"X-MM-Session-ID": "sess-1"})
	if w.Code != http.StatusOK {
		t.Fatalf("owner: %d %s", w.Code, w.Body.String())
	}
	var job models.ConversionJob
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if job.Status != models.StatusFailed || job.ErrorCode != models.ErrorCodeInterruptedByRestart || job.ID != restartJob {
		t.Fatalf("snapshot = %+v", job)
	}

	// A stranger gets the missing-job answer, byte for byte.
	w = call(r, "GET", "/job/"+restartJob, "", map[string]string{"X-MM-Session-ID": "someone-else"})
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "Job not found") {
		t.Fatalf("stranger: %d %s", w.Code, w.Body.String())
	}

	// The SSE stream ends with the same terminal snapshot (EventSource sends ?sid=).
	w = call(r, "GET", "/job/"+restartJob+"/events?sid=sess-1", "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "event: update") ||
		!strings.Contains(w.Body.String(), `"errorCode":"interrupted_by_restart"`) {
		t.Fatalf("sse: %d %s", w.Code, w.Body.String())
	}
}

func TestJobStatusAfterRestartOnlyRebuildsFailures(t *testing.T) {
	for _, st := range []string{"completed", "processing", "pending"} {
		r, _ := restartFixture(t, telemetry.JobRecord{Found: true, Status: st, Sessions: []string{"sess-1"}}, nil)
		if w := call(r, "GET", "/job/"+restartJob, "", map[string]string{"X-MM-Session-ID": "sess-1"}); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want the pre-MM237 404", st, w.Code)
		}
	}
	// Another failure keeps its own message and carries no code.
	r, _ := restartFixture(t, telemetry.JobRecord{Found: true, Status: "failed", ErrorMessage: "Heal failed: x", Sessions: []string{"sess-1"}}, nil)
	w := call(r, "GET", "/job/"+restartJob, "", map[string]string{"X-MM-Session-ID": "sess-1"})
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "errorCode") || !strings.Contains(w.Body.String(), "Heal failed: x") {
		t.Fatalf("plain failure: %d %s", w.Code, w.Body.String())
	}
	// The sweep's no-refund message promises nothing and has no code either.
	r, _ = restartFixture(t, telemetry.JobRecord{Found: true, Status: "failed", ErrorMessage: models.InterruptedNoRefundMessage, Sessions: []string{"sess-1"}}, nil)
	w = call(r, "GET", "/job/"+restartJob, "", map[string]string{"X-MM-Session-ID": "sess-1"})
	if strings.Contains(w.Body.String(), "errorCode") {
		t.Fatalf("no-refund failure must not claim the refunded code: %s", w.Body.String())
	}
}

// --- integration: charge, restart, sweep, status, on a throwaway Postgres ----

func restartDB(t *testing.T) (*pgxpool.Pool, *telemetry.Store) {
	t.Helper()
	dsn := os.Getenv("MM_QUOTA_HOLDS_TEST_DSN")
	if dsn == "" {
		t.Skip("MM_QUOTA_HOLDS_TEST_DSN not set; the real SQL is not exercised")
	}
	if !strings.Contains(dsn, "_tmp") && !strings.Contains(dsn, "_it") {
		t.Fatal("refusing a DSN that is not a throwaway (_tmp / _it) database")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	lockQuotaHoldsTestDB(t, pool)
	return pool, telemetry.NewStore(pool, &config.Config{TelemetryWriteTimeout: 5 * time.Second}, quiet)
}

// restartAPI is one API process over the shared database: the real quota
// middleware (DeferQuota, all or nothing like MM236's restore start), a start
// route that creates a job and hands it the charge, and the status routes.
type restartAPI struct {
	r  *gin.Engine
	jm *services.JobManager
}

func newRestartAPI(t *testing.T, store *telemetry.Store, units int) *restartAPI {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{TierAnonAIOpsPerDay: 100, OutputDir: t.TempDir()}
	reg := tiers.New(cfg)
	jm := services.NewJobManager()
	jm.SetRecorder(store)
	if res, err := services.SweepInterruptedJobs(context.Background(), store); err != nil {
		t.Fatalf("boot sweep: %v (%+v)", err, res)
	}
	jm.SetQuotaHoldStore(store)
	h := &ConversionHandler{cfg: cfg, jobManager: jm}
	h.SetJobRecords(store)
	r := gin.New()
	r.Use(middleware.TierContext(middleware.TierConfig{Store: store, Registry: reg}, true))
	qc := middleware.QuotaConfig{Store: store, Registry: reg, Enabled: true, IPHashSecret: []byte("s")}
	r.POST("/start", middleware.DeferQuota(qc), func(c *gin.Context) {
		if !middleware.SpendDeferredQuotaAll(c, models.MetricAIOps, units) {
			return
		}
		job := jm.CreateJob(models.OriginalFileInfo{Name: "clip.mp4"}, map[string]interface{}{"mode": "restore"})
		recordJobCreated(c, jm, job, services.JobFacts{Tool: "video_restore", Mode: "restore", MediaKind: "video"})
		if charges := middleware.QuotaChargesOf(c); len(charges) > 0 {
			jm.SetJobQuotaCharge(job.ID, charges)
		}
		_ = jm.UpdateJobStatus(job.ID, models.StatusProcessing)
		c.JSON(http.StatusAccepted, gin.H{"jobId": job.ID})
	})
	RegisterConversionRoutes(r, h)
	return &restartAPI{r: r, jm: jm}
}

func (a *restartAPI) start(t *testing.T, session string) string {
	t.Helper()
	w := call(a.r, "POST", "/start", "", map[string]string{"X-MM-Session-ID": session})
	if w.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	var out struct{ JobID string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if !a.jm.FlushForTest(2 * time.Second) {
		t.Fatal("job row not written")
	}
	return out.JobID
}

func TestRestartRefundsAHeldJobOnceRealSQL(t *testing.T) {
	pool, store := restartDB(t)
	ctx := context.Background()
	session := uuid.NewString()
	var jobs []string
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM mm_quota_holds WHERE job_id = ANY($1)`, jobs)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_conversion_jobs WHERE job_id = ANY($1::uuid[])`, jobs)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_usage_counters WHERE subject_key = $1`, session)
	})
	used := func() int64 {
		u, err := store.UsageForDay(ctx, models.UsageSubjectSession, session, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return u[models.MetricAIOps]
	}

	// Process 1: an MM236 long restoration charged 4 AI jobs, plus a normal
	// job charged 4 that completes.
	p1 := newRestartAPI(t, store, 4)
	cut := p1.start(t, session)
	done := p1.start(t, session)
	jobs = append(jobs, cut, done)
	_ = p1.jm.UpdateJobStatus(done, models.StatusCompleted)
	if !p1.jm.FlushForTest(2 * time.Second) {
		t.Fatal("flush")
	}
	if used() != 8 {
		t.Fatalf("used = %d, want 8", used())
	}
	// The process dies (SIGKILL, no drain). Process 2 starts over the same DB.
	time.Sleep(5 * time.Millisecond) // the sweep's created_at < now() is strict
	p2 := newRestartAPI(t, store, 4)
	if used() != 4 {
		t.Fatalf("after the restart used = %d, want 4 (the cut job's 4 back, the completed job's 4 kept)", used())
	}
	w := call(p2.r, "GET", "/job/"+cut, "", map[string]string{"X-MM-Session-ID": session})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"errorCode":"interrupted_by_restart"`) ||
		!strings.Contains(w.Body.String(), `"status":"failed"`) {
		t.Fatalf("status after restart: %d %s", w.Code, w.Body.String())
	}
	if w := call(p2.r, "GET", "/job/"+done, "", map[string]string{"X-MM-Session-ID": session}); w.Code != http.StatusNotFound {
		t.Fatalf("a completed job's status is not rebuilt: %d", w.Code)
	}
	// Process 3: a second restart refunds nothing more.
	newRestartAPI(t, store, 4)
	if used() != 4 {
		t.Fatalf("after a second restart used = %d, want 4", used())
	}
}

func TestDrainThenRestartRefundsOnceRealSQL(t *testing.T) {
	pool, store := restartDB(t)
	ctx := context.Background()
	session := uuid.NewString()
	var jobs []string
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM mm_quota_holds WHERE job_id = ANY($1)`, jobs)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_conversion_jobs WHERE job_id = ANY($1::uuid[])`, jobs)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_usage_counters WHERE subject_key = $1`, session)
	})
	used := func() int64 {
		u, _ := store.UsageForDay(ctx, models.UsageSubjectSession, session, time.Now())
		return u[models.MetricAIOps]
	}
	p1 := newRestartAPI(t, store, 2)
	jobs = append(jobs, p1.start(t, session), p1.start(t, session))
	if used() != 4 {
		t.Fatalf("used = %d", used())
	}
	// SIGTERM: the drain fails both, refunds both, and writes the rows.
	if n := p1.jm.InterruptRunning(2 * time.Second); n != 2 {
		t.Fatalf("interrupted %d", n)
	}
	if used() != 0 {
		t.Fatalf("after the drain used = %d, want 0", used())
	}
	var status, msg string
	_ = pool.QueryRow(ctx, `SELECT status, error_message FROM mm_conversion_jobs WHERE job_id = $1::uuid`, jobs[0]).Scan(&status, &msg)
	if status != "failed" || msg != models.InterruptedByRestartMessage {
		t.Fatalf("row after drain = %s %q", status, msg)
	}
	// The next start finds nothing left to give back; and the floor at zero
	// means even a stray refund could never create credit.
	time.Sleep(5 * time.Millisecond)
	p2 := newRestartAPI(t, store, 2)
	if used() != 0 {
		t.Fatalf("after the restart used = %d", used())
	}
	w := call(p2.r, "GET", "/job/"+jobs[1], "", map[string]string{"X-MM-Session-ID": session})
	if !strings.Contains(w.Body.String(), `"errorCode":"interrupted_by_restart"`) {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
}

// lockQuotaHoldsTestDB holds an advisory lock for the whole test. The boot
// sweep is global by design (one API process), and `go test ./...` runs the
// telemetry and handlers packages at once, so MM237's real-SQL tests in the two
// packages take turns on the shared throwaway database.
func lockQuotaHoldsTestDB(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(2370001)`); err != nil {
		conn.Release()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock(2370001)`)
		conn.Release()
	})
}
