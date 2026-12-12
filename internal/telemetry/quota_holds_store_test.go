package telemetry

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// MM237: the hold is deleted by the same statement that gives its units back,
// so two refunds can never both succeed.
func TestQuotaHoldStatementsArePinned(t *testing.T) {
	for _, want := range []string{"DELETE FROM mm_quota_holds WHERE job_id = $1", "RETURNING subject_kind, subject_key, metric, day, units",
		"UPDATE mm_usage_counters", "GREATEST(c.count - h.units, 0)", "FROM h"} {
		if !strings.Contains(refundQuotaHoldsSQL, want) {
			t.Errorf("refund statement lost %q", want)
		}
	}
	if !strings.Contains(failInterruptedJobsSQL, "status IN ('pending', 'queued', 'processing')") ||
		!strings.Contains(failInterruptedJobsSQL, "created_at < now()") {
		t.Errorf("the boot sweep must end only rows left unfinished by an earlier process: %s", failInterruptedJobsSQL)
	}
	if !strings.Contains(releaseCompletedQuotaHoldsSQL, "j.status = 'completed'") {
		t.Error("only completed jobs' holds are released without a refund")
	}
}

// quotaHoldsDB opens MM_QUOTA_HOLDS_TEST_DSN (a migrated _tmp/_it database) or skips.
func quotaHoldsDB(t *testing.T) *Store {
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
	return &Store{Pool: pool, WriteTimeout: 5 * time.Second}
}

func TestQuotaHoldsRealSQL(t *testing.T) {
	s := quotaHoldsDB(t)
	ctx := context.Background()
	if !s.QuotaHoldsReady(ctx) {
		t.Fatal("migration 20261211001 not applied")
	}
	session := uuid.NewString()
	jobs := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	t.Cleanup(func() {
		_, _ = s.Pool.Exec(ctx, `DELETE FROM mm_quota_holds WHERE job_id = ANY($1)`, jobs)
		_, _ = s.Pool.Exec(ctx, `DELETE FROM mm_conversion_jobs WHERE job_id = ANY($1::uuid[])`, jobs)
		_, _ = s.Pool.Exec(ctx, `DELETE FROM mm_usage_counters WHERE subject_key = $1`, session)
	})
	day := time.Now().UTC()
	for i := 0; i < 10; i++ {
		if _, err := s.IncrementUsage(ctx, models.UsageSubjectSession, session, models.MetricAIOps, day); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int64 {
		u, err := s.UsageForDay(ctx, models.UsageSubjectSession, session, day)
		if err != nil {
			t.Fatal(err)
		}
		return u[models.MetricAIOps]
	}
	hold := []QuotaHold{{SubjectKind: models.UsageSubjectSession, SubjectKey: session, Metric: models.MetricAIOps, Day: day, Units: 4}}

	// A job holding 4: eight concurrent refunds give back 4 units in total.
	if err := s.HoldQuota(ctx, jobs[0], hold); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := s.RefundQuotaHolds(ctx, jobs[0])
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	if total != 4 || count() != 6 {
		t.Fatalf("refunded %d, count %d; want 4 and 6", total, count())
	}

	// A completed job: released, never refunded, also by the boot sweep's
	// release of completed rows.
	if err := s.HoldQuota(ctx, jobs[1], []QuotaHold{{SubjectKind: models.UsageSubjectSession, SubjectKey: session, Metric: models.MetricAIOps, Day: day, Units: 2}}); err != nil {
		t.Fatal(err)
	}
	s.UpsertJob(ctx, JobUpsert{JobID: jobs[1], Status: "completed"})
	if n, err := s.ReleaseCompletedQuotaHolds(ctx); err != nil || n < 1 {
		t.Fatalf("released %d, %v", n, err)
	}
	if n, _ := s.RefundQuotaHolds(ctx, jobs[1]); n != 0 || count() != 6 {
		t.Fatalf("a completed job was refunded %d (count %d)", n, count())
	}

	// A row left processing: failed with the held message when it holds units.
	s.UpsertJob(ctx, JobUpsert{JobID: jobs[2], Status: "processing"})
	if err := s.HoldQuota(ctx, jobs[2], []QuotaHold{{SubjectKind: models.UsageSubjectSession, SubjectKey: session, Metric: models.MetricAIOps, Day: day, Units: 1}}); err != nil {
		t.Fatal(err)
	}
	// Created a moment ago in this same test: move it into the past, as a
	// previous process's row is.
	_, _ = s.Pool.Exec(ctx, `UPDATE mm_conversion_jobs SET created_at = now() - interval '1 minute' WHERE job_id = $1::uuid`, jobs[2])
	ids, err := s.FailInterruptedJobs(ctx, "held", "plain")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range ids {
		found = found || id == jobs[2]
	}
	var status, msg string
	_ = s.Pool.QueryRow(ctx, `SELECT status, error_message FROM mm_conversion_jobs WHERE job_id = $1::uuid`, jobs[2]).Scan(&status, &msg)
	if !found || status != "failed" || msg != "held" {
		t.Fatalf("row = %s %q (found %v)", status, msg, found)
	}
	held, err := s.QuotaHoldJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(held, jobs[2]) || contains(held, jobs[0]) {
		t.Fatalf("holds left = %v", held)
	}
	if n, _ := s.RefundQuotaHolds(ctx, jobs[2]); n != 1 || count() != 5 {
		t.Fatalf("refund %d count %d", n, count())
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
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
