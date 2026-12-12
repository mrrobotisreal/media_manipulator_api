package services

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// MM237 unit tests over an in-memory model of mm_quota_holds + mm_usage_counters
// with the SQL's semantics (a refund deletes the hold and subtracts its units in
// one step; a second refund finds nothing). The real SQL runs in
// job_restart_pg_test.go on a throwaway database.

type memHolds struct {
	mu       sync.Mutex
	holds    map[string][]telemetry.QuotaHold
	counters map[string]int // subject|metric -> count
	rows     map[string]string
	failHold bool
}

func newMemHolds() *memHolds {
	return &memHolds{holds: map[string][]telemetry.QuotaHold{}, counters: map[string]int{}, rows: map[string]string{}}
}

func ckey(h telemetry.QuotaHold) string {
	return string(h.SubjectKind) + "|" + h.SubjectKey + "|" + h.Metric
}

func (m *memHolds) HoldQuota(_ context.Context, jobID string, holds []telemetry.QuotaHold) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failHold {
		return errors.New("db down")
	}
	m.holds[jobID] = append([]telemetry.QuotaHold(nil), holds...)
	return nil
}

func (m *memHolds) RefundQuotaHolds(_ context.Context, jobID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, h := range m.holds[jobID] {
		m.counters[ckey(h)] -= h.Units
		if m.counters[ckey(h)] < 0 {
			m.counters[ckey(h)] = 0
		}
		n += h.Units
	}
	delete(m.holds, jobID)
	return n, nil
}

func (m *memHolds) ReleaseQuotaHolds(_ context.Context, jobID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.holds, jobID)
	return nil
}

func (m *memHolds) ReleaseCompletedQuotaHolds(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for id := range m.holds {
		if m.rows[id] == "completed" {
			delete(m.holds, id)
			n++
		}
	}
	return n, nil
}

func (m *memHolds) FailInterruptedJobs(context.Context, string, string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for id, st := range m.rows {
		if st == "pending" || st == "processing" {
			m.rows[id] = "failed"
			out = append(out, id)
		}
	}
	return out, nil
}

func (m *memHolds) QuotaHoldJobs(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for id := range m.holds {
		out = append(out, id)
	}
	return out, nil
}

func (m *memHolds) count(subject string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counters["session|"+subject+"|ai_ops"]
}

func (m *memHolds) heldJobs() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.holds)
}

// unitCharge is one counted unit, shaped like *middleware.QuotaCharge: a
// direct refund (counted in direct) until HoldDurably routes it elsewhere.
type unitCharge struct {
	mu       sync.Mutex
	store    *memHolds
	subject  string
	refunded bool
	direct   int
	durable  func(string) bool
}

func (c *unitCharge) Refund(reason string) bool {
	c.mu.Lock()
	if c.refunded {
		c.mu.Unlock()
		return false
	}
	c.refunded = true
	d := c.durable
	c.mu.Unlock()
	if d != nil {
		return d(reason)
	}
	c.direct++
	c.store.mu.Lock()
	c.store.counters["session|"+c.subject+"|ai_ops"]--
	c.store.mu.Unlock()
	return true
}

func (c *unitCharge) QuotaHolds() []telemetry.QuotaHold {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refunded {
		return nil
	}
	return []telemetry.QuotaHold{{SubjectKind: models.UsageSubjectSession, SubjectKey: c.subject, Metric: models.MetricAIOps, Day: time.Now(), Units: 1}}
}

func (c *unitCharge) HoldDurably(refund func(string) bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if refund != nil && c.refunded {
		return false
	}
	c.durable = refund
	return true
}

// units is n unitCharges as one refunder (middleware.QuotaCharges' shape).
type units []*unitCharge

func (u units) Refund(reason string) bool {
	any := false
	for _, c := range u {
		if c.Refund(reason) {
			any = true
		}
	}
	return any
}

func (u units) QuotaHolds() []telemetry.QuotaHold {
	var out []telemetry.QuotaHold
	for _, c := range u {
		for _, h := range c.QuotaHolds() {
			if len(out) == 0 {
				out = append(out, h)
			} else {
				out[0].Units += h.Units
			}
		}
	}
	return out
}

func (u units) HoldDurably(refund func(string) bool) bool {
	for _, c := range u {
		if !c.HoldDurably(refund) {
			return false
		}
	}
	return true
}

// charge spends n units for subject and returns them as one job's charge.
func (m *memHolds) charge(subject string, n int) units {
	m.mu.Lock()
	m.counters["session|"+subject+"|ai_ops"] += n
	m.mu.Unlock()
	out := make(units, n)
	for i := range out {
		out[i] = &unitCharge{store: m, subject: subject}
	}
	return out
}

func startHeldJob(jm *JobManager, m *memHolds, subject string, n int) (*models.ConversionJob, units) {
	job := jm.CreateJob(models.OriginalFileInfo{Name: "clip.mp4"}, nil)
	m.mu.Lock()
	m.rows[job.ID] = "pending"
	m.mu.Unlock()
	ch := m.charge(subject, n)
	jm.SetJobQuotaCharge(job.ID, ch)
	_ = jm.UpdateJobStatus(job.ID, models.StatusProcessing)
	m.mu.Lock()
	m.rows[job.ID] = "processing"
	m.mu.Unlock()
	return job, ch
}

func TestRestartSweepRefundsAHeldJobOnce(t *testing.T) {
	m := newMemHolds()
	old := NewJobManager()
	old.SetQuotaHoldStore(m)
	// An MM236 long restoration: 4 AI jobs, on top of 10 already spent today.
	m.counters["session|s1|ai_ops"] = 10
	startHeldJob(old, m, "s1", 4)
	if got := m.count("s1"); got != 14 {
		t.Fatalf("charged count = %d, want 14", got)
	}
	// The process dies without a drain (SIGKILL): the next start sweeps.
	res, err := SweepInterruptedJobs(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	if res.Jobs != 1 || res.RefundedJobs != 1 || res.RefundedUnits != 4 {
		t.Fatalf("sweep = %+v, want 1 job failed, 1 refunded, 4 units", res)
	}
	if got := m.count("s1"); got != 10 {
		t.Fatalf("count after sweep = %d, want 10", got)
	}
	res, _ = SweepInterruptedJobs(context.Background(), m)
	if res.RefundedUnits != 0 || m.count("s1") != 10 {
		t.Fatalf("a second sweep refunded %d (count %d)", res.RefundedUnits, m.count("s1"))
	}
}

func TestCompletedJobIsNeverRefunded(t *testing.T) {
	m := newMemHolds()
	jm := NewJobManager()
	jm.SetQuotaHoldStore(m)
	job, ch := startHeldJob(jm, m, "s1", 1)
	_ = jm.UpdateJobStatus(job.ID, models.StatusCompleted)
	m.rows[job.ID] = "completed"
	if m.heldJobs() != 0 {
		t.Fatal("a completed job's hold must be released")
	}
	res, _ := SweepInterruptedJobs(context.Background(), m)
	if res.RefundedUnits != 0 || m.count("s1") != 1 {
		t.Fatalf("completed job refunded: %+v, count %d", res, m.count("s1"))
	}
	// A late refund attempt after completion (a second code path) goes the
	// direct way and is still a single unit at most.
	if ch.Refund("late") && m.count("s1") != 0 {
		t.Fatalf("count = %d", m.count("s1"))
	}
}

func TestCompletedReleaseLostThenSweepReleasesNotRefunds(t *testing.T) {
	m := newMemHolds()
	jm := NewJobManager()
	jm.SetQuotaHoldStore(m)
	job, _ := startHeldJob(jm, m, "s1", 2)
	// The completion's release never reached the database, but its row did.
	m.mu.Lock()
	m.rows[job.ID] = "completed"
	m.mu.Unlock()
	res, _ := SweepInterruptedJobs(context.Background(), m)
	if res.Released != 1 || res.RefundedUnits != 0 || m.count("s1") != 2 {
		t.Fatalf("sweep = %+v count %d: a delivered job must not be refunded", res, m.count("s1"))
	}
}

func TestFailedAndRefundedJobIsNotRefundedAgain(t *testing.T) {
	m := newMemHolds()
	m.counters["session|s1|ai_ops"] = 5
	jm := NewJobManager()
	jm.SetQuotaHoldStore(m)
	job, ch := startHeldJob(jm, m, "s1", 4)
	_ = jm.UpdateJobError(job.ID, "model failed")
	m.rows[job.ID] = "failed"
	if got := m.count("s1"); got != 5 {
		t.Fatalf("after failure count = %d, want 5", got)
	}
	_ = jm.UpdateJobError(job.ID, "again")
	ch.Refund("handler 4xx sweep")
	res, _ := SweepInterruptedJobs(context.Background(), m)
	if res.RefundedUnits != 0 || m.count("s1") != 5 {
		t.Fatalf("double refund: %+v count %d", res, m.count("s1"))
	}
	for _, c := range ch {
		if c.direct != 0 {
			t.Fatal("a held unit must never also be refunded directly")
		}
	}
}

func TestDrainInterruptsRunningJobsAndRefundsOnce(t *testing.T) {
	m := newMemHolds()
	jm := NewJobManager()
	jm.SetQuotaHoldStore(m)
	running, _ := startHeldJob(jm, m, "s1", 3)
	done, _ := startHeldJob(jm, m, "s2", 1)
	_ = jm.UpdateJobStatus(done.ID, models.StatusCompleted)
	if n := jm.InterruptRunning(time.Second); n != 1 {
		t.Fatalf("interrupted %d jobs, want 1", n)
	}
	got, _ := jm.GetJob(running.ID)
	if got.Status != models.StatusFailed || got.ErrorCode != models.ErrorCodeInterruptedByRestart || got.Error != models.InterruptedByRestartMessage {
		t.Fatalf("interrupted job = %+v", got)
	}
	if m.count("s1") != 0 || m.count("s2") != 1 {
		t.Fatalf("counts s1=%d s2=%d, want 0 and 1", m.count("s1"), m.count("s2"))
	}
	// The pipeline still running in the last seconds cannot revive the job.
	_ = jm.UpdateJobStatus(running.ID, models.StatusCompleted)
	_ = jm.UpdateJobError(running.ID, "ffmpeg killed")
	got, _ = jm.GetJob(running.ID)
	if got.Status != models.StatusFailed || got.ErrorCode != models.ErrorCodeInterruptedByRestart {
		t.Fatalf("job revived: %+v", got)
	}
	// And the next start's sweep finds nothing left to give back.
	m.rows[running.ID] = "failed"
	res, _ := SweepInterruptedJobs(context.Background(), m)
	if res.RefundedUnits != 0 || m.count("s1") != 0 {
		t.Fatalf("sweep after drain = %+v", res)
	}
}

func TestHoldWriteFailureKeepsTheInMemoryRefund(t *testing.T) {
	m := newMemHolds()
	m.failHold = true
	jm := NewJobManager()
	jm.SetQuotaHoldStore(m)
	job, ch := startHeldJob(jm, m, "s1", 2)
	_ = jm.UpdateJobError(job.ID, "boom")
	if m.count("s1") != 0 {
		t.Fatalf("count = %d, want 0 (pre-MM237 refund path)", m.count("s1"))
	}
	if ch[0].direct != 1 || ch[1].direct != 1 {
		t.Fatal("each unit refunds itself when no hold was written")
	}
}

func TestRefundedBeforeHoldReleasesTheHold(t *testing.T) {
	m := newMemHolds()
	jm := NewJobManager()
	jm.SetQuotaHoldStore(m)
	job := jm.CreateJob(models.OriginalFileInfo{Name: "a.png"}, nil)
	ch := m.charge("s1", 1)
	ch.Refund("cache_hit") // refunded before the job took it
	jm.SetJobQuotaCharge(job.ID, ch)
	if m.heldJobs() != 0 {
		t.Fatal("a refunded charge must leave no hold")
	}
	res, _ := SweepInterruptedJobs(context.Background(), m)
	if res.RefundedUnits != 0 || m.count("s1") != 0 {
		t.Fatalf("double refund: %+v count %d", res, m.count("s1"))
	}
}

func TestNoHoldStoreIsThePreMM237Behaviour(t *testing.T) {
	m := newMemHolds()
	jm := NewJobManager()
	job, ch := startHeldJob(jm, m, "s1", 1)
	if m.heldJobs() != 0 {
		t.Fatal("no store, no hold")
	}
	_ = jm.UpdateJobError(job.ID, "boom")
	if ch[0].direct != 1 || m.count("s1") != 0 {
		t.Fatal("the in-memory refund still works")
	}
}
