package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/assistant"
	"github.com/mrrobotisreal/media_manipulator_api/internal/burst"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
)

// Compile-time: the real types satisfy the collector's consumer interfaces.
var (
	_ jobLister      = (*services.JobManager)(nil)
	_ gpuSnapshotter = (*services.GPUScheduler)(nil)
	_ spender        = (*assistant.SpendCap)(nil)
	_ burstSpender   = (*burst.Ledger)(nil)
	_ sqlCounter     = pgMonitorQueries{}
)

type fakeJobs struct {
	processing []services.ProcessingJob
	active     map[string]struct{}
}

func (f *fakeJobs) ProcessingJobs() []services.ProcessingJob { return f.processing }
func (f *fakeJobs) ActiveJobIDs() map[string]struct{}        { return f.active }

type fakeGPU struct{ snap services.GPUQueueSnapshot }

func (f fakeGPU) Snapshot() services.GPUQueueSnapshot { return f.snap }

type fakeSpender float64

func (f fakeSpender) Spent(context.Context) float64 { return float64(f) }

type fakeBurstSpender burst.Spend

func (f fakeBurstSpender) Spent(context.Context) burst.Spend { return burst.Spend(f) }

type fakeSQL struct {
	unprocessed int64
	instances   []openBurstInstance
	err         error
	block       bool // wait for ctx to end, like a dead database
}

func (f *fakeSQL) wait(ctx context.Context) error {
	if f.block {
		<-ctx.Done()
		return ctx.Err()
	}
	return f.err
}

func (f *fakeSQL) BillingWebhookUnprocessed(ctx context.Context) (int64, error) {
	if err := f.wait(ctx); err != nil {
		return 0, err
	}
	return f.unprocessed, nil
}

func (f *fakeSQL) OpenBurstInstances(ctx context.Context) ([]openBurstInstance, error) {
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	return f.instances, nil
}

// gauge reads one series; labels are name=value pairs. ok=false when absent.
func gauge(t *testing.T, m *metrics.Registry, name string, labels ...string) (float64, bool) {
	t.Helper()
	fams, err := m.Reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fams {
		if f.GetName() != name {
			continue
		}
		for _, s := range f.GetMetric() {
			have := map[string]string{}
			for _, l := range s.GetLabel() {
				have[l.GetName()] = l.GetValue()
			}
			ok := true
			for i := 0; i+1 < len(labels); i += 2 {
				if have[labels[i]] != labels[i+1] {
					ok = false
				}
			}
			if ok {
				return s.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

func testCollector(m *metrics.Registry, now time.Time) (*monitorCollector, *bytes.Buffer) {
	var buf bytes.Buffer
	normal, _ := services.NormalJobDurations(nil)
	c := newMonitorCollector(m, normal, slog.New(slog.NewTextHandler(&buf, nil)))
	c.now = func() time.Time { return now }
	return c, &buf
}

var collectorNow = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

func TestCollectorOverdueAndOldest(t *testing.T) {
	m := metrics.New()
	c, _ := testCollector(m, collectorNow)
	c.jobs = &fakeJobs{processing: []services.ProcessingJob{
		{Family: services.FamilyImage, CreatedAt: collectorNow.Add(-7 * time.Minute)},    // > 3 x 120 s
		{Family: services.FamilyImage, CreatedAt: collectorNow.Add(-5 * time.Minute)},    // < 6 min
		{Family: services.FamilyVideo, CreatedAt: collectorNow.Add(-2 * time.Hour)},      // > 3 x 1800 s
		{Family: services.FamilyMetadata, CreatedAt: collectorNow.Add(-2 * time.Minute)}, // < 3 min
	}}
	c.refresh(context.Background())
	for family, want := range map[string]float64{
		services.FamilyImage: 1, services.FamilyVideo: 1, services.FamilyMetadata: 0, services.FamilyOther: 0,
	} {
		if v, ok := gauge(t, m, "mm_jobs_overdue", "family", family); !ok || v != want {
			t.Errorf("overdue{%s} = %v (present %v), want %v", family, v, ok, want)
		}
	}
	if v, _ := gauge(t, m, "mm_job_oldest_processing_seconds"); v != 7200 {
		t.Errorf("oldest = %v, want 7200", v)
	}

	// The jobs finish: the gauges drop to 0 (they are not frozen like the SQL ones).
	c.jobs = &fakeJobs{}
	c.refresh(context.Background())
	if v, _ := gauge(t, m, "mm_jobs_overdue", "family", services.FamilyImage); v != 0 {
		t.Errorf("overdue after finish = %v, want 0", v)
	}
	if v, ok := gauge(t, m, "mm_job_oldest_processing_seconds"); !ok || v != 0 {
		t.Errorf("oldest with no jobs = %v (present %v), want 0", v, ok)
	}

	// JOBS_NORMAL_SECONDS override shortens the metadata threshold.
	c.normal, _ = services.NormalJobDurations(map[string]int{"metadata": 10})
	c.jobs = &fakeJobs{processing: []services.ProcessingJob{{Family: services.FamilyMetadata, CreatedAt: collectorNow.Add(-31 * time.Second)}}}
	c.refresh(context.Background())
	if v, _ := gauge(t, m, "mm_jobs_overdue", "family", services.FamilyMetadata); v != 1 {
		t.Errorf("overdue{metadata} with override = %v, want 1", v)
	}
}

func TestCollectorGPUQueueDepth(t *testing.T) {
	m := metrics.New()
	c, _ := testCollector(m, collectorNow)
	c.refresh(context.Background())
	if _, ok := gauge(t, m, "mm_gpu_queue_depth", "gpu", "all"); ok {
		t.Fatal("no scheduler source: no series")
	}
	c.gpu = fakeGPU{snap: services.GPUQueueSnapshot{Enabled: true, Running: 2, Waiting: 4}}
	c.refresh(context.Background())
	if v, ok := gauge(t, m, "mm_gpu_queue_depth", "gpu", "all"); !ok || v != 4 {
		t.Fatalf("gpu depth = %v (present %v), want 4", v, ok)
	}
	c.gpu = fakeGPU{} // CPU-only host: disabled scheduler reports 0 waiting
	c.refresh(context.Background())
	if v, _ := gauge(t, m, "mm_gpu_queue_depth", "gpu", "all"); v != 0 {
		t.Fatalf("gpu depth = %v, want 0", v)
	}
}

func TestCollectorSpendGauges(t *testing.T) {
	m := metrics.New()
	c, _ := testCollector(m, collectorNow)
	c.medi, c.mediCap = fakeSpender(3.25), 10
	c.burst = fakeBurstSpender{DayMicros: 1_500_000, MonthMicros: 42_000_000, DayCapMicros: 25_000_000, MonthCapMicros: 250_000_000}
	c.refresh(context.Background())
	checks := []struct {
		name   string
		labels []string
		want   float64
	}{
		{"mm_assistant_spend_usd", []string{"window", "today"}, 3.25},
		{"mm_assistant_spend_cap_usd", nil, 10},
		{"mm_burst_spend_usd", []string{"window", "today"}, 1.5},
		{"mm_burst_spend_usd", []string{"window", "month"}, 42},
		{"mm_burst_spend_cap_usd", []string{"window", "today"}, 25},
		{"mm_burst_spend_cap_usd", []string{"window", "month"}, 250},
	}
	for _, ch := range checks {
		if v, ok := gauge(t, m, ch.name, ch.labels...); !ok || v != ch.want {
			t.Errorf("%s%v = %v (present %v), want %v", ch.name, ch.labels, v, ok, ch.want)
		}
	}
}

func TestCollectorBurstOrphans(t *testing.T) {
	m := metrics.New()
	c, _ := testCollector(m, collectorNow)
	c.jobs = &fakeJobs{active: map[string]struct{}{"job-live": {}}}
	c.sql = &fakeSQL{unprocessed: 2, instances: []openBurstInstance{
		{JobID: "job-live", AgeSeconds: 120},
		{JobID: "job-gone", AgeSeconds: 900},                     // orphan
		{JobID: "", AgeSeconds: 30},                              // orphan: no job at all
		{JobID: "lab-job", AgeSeconds: 60, LabSessionLive: true}, // parked Lab session: live
	}}
	c.refresh(context.Background())
	if v, _ := gauge(t, m, "mm_burst_orphan_instances"); v != 2 {
		t.Errorf("orphans = %v, want 2", v)
	}
	if v, _ := gauge(t, m, "mm_burst_instance_oldest_seconds"); v != 900 {
		t.Errorf("oldest instance = %v, want 900", v)
	}
	if v, _ := gauge(t, m, "mm_billing_webhook_unprocessed"); v != 2 {
		t.Errorf("unprocessed = %v, want 2", v)
	}
	c.sql = &fakeSQL{}
	c.refresh(context.Background())
	if v, ok := gauge(t, m, "mm_burst_instance_oldest_seconds"); !ok || v != 0 {
		t.Errorf("no instances: oldest = %v (present %v), want 0", v, ok)
	}
}

func TestCollectorSQLGaugeFrozenOnError(t *testing.T) {
	m := metrics.New()
	c, logs := testCollector(m, collectorNow)
	sql := &fakeSQL{unprocessed: 3, instances: []openBurstInstance{{JobID: "x", AgeSeconds: 500}}}
	c.sql = sql
	c.jobs = &fakeJobs{}
	c.refresh(context.Background())
	firstOK := c.lastBillingOK

	sql.err = errors.New("connection refused")
	c.jobs = &fakeJobs{processing: []services.ProcessingJob{{Family: services.FamilyAudio, CreatedAt: collectorNow.Add(-time.Minute)}}}
	c.refresh(context.Background())
	if v, _ := gauge(t, m, "mm_billing_webhook_unprocessed"); v != 3 {
		t.Errorf("unprocessed = %v, want frozen at 3", v)
	}
	if v, _ := gauge(t, m, "mm_burst_instance_oldest_seconds"); v != 500 {
		t.Errorf("burst oldest = %v, want frozen at 500", v)
	}
	if v, _ := gauge(t, m, "mm_burst_orphan_instances"); v != 1 {
		t.Errorf("orphans = %v, want frozen at 1", v)
	}
	if !c.lastBillingOK.Equal(firstOK) {
		t.Error("the last-refreshed guard must not move on a failed query")
	}
	// In-memory gauges still refresh during a DB outage.
	if v, _ := gauge(t, m, "mm_job_oldest_processing_seconds"); v != 60 {
		t.Errorf("oldest job = %v, want 60 (in-memory gauges keep refreshing)", v)
	}
	// Throttled WARN: one line for this pass (two failing queries), none on the next.
	c.refresh(context.Background())
	if n := strings.Count(logs.String(), "monitor metrics:"); n != 1 {
		t.Errorf("warn lines = %d, want 1 within 10 minutes:\n%s", n, logs.String())
	}
	c.now = func() time.Time { return collectorNow.Add(11 * time.Minute) }
	c.refresh(context.Background())
	if n := strings.Count(logs.String(), "monitor metrics:"); n != 2 {
		t.Errorf("warn lines = %d, want 2 after 10 minutes", n)
	}
	// Recovery: values move again.
	sql.err, sql.unprocessed = nil, 0
	c.refresh(context.Background())
	if v, _ := gauge(t, m, "mm_billing_webhook_unprocessed"); v != 0 {
		t.Errorf("unprocessed after recovery = %v, want 0", v)
	}
}

func TestCollectorTimeout3s(t *testing.T) {
	if monitorPassTimeout != 3*time.Second || monitorRefreshEvery != 30*time.Second || monitorWarnEvery != 10*time.Minute {
		t.Fatalf("cadence = %v / %v / %v, want 3s / 30s / 10m", monitorPassTimeout, monitorRefreshEvery, monitorWarnEvery)
	}
	m := metrics.New()
	c, _ := testCollector(m, collectorNow)
	c.timeout = 50 * time.Millisecond // the production 3 s, scaled down
	c.sql = &fakeSQL{block: true}
	c.gpu = fakeGPU{snap: services.GPUQueueSnapshot{Enabled: true, Waiting: 1}}
	start := time.Now()
	c.refresh(context.Background())
	if el := time.Since(start); el > time.Second {
		t.Fatalf("a hung database held the pass for %v; the timeout must bound it", el)
	}
	if v, _ := gauge(t, m, "mm_gpu_queue_depth", "gpu", "all"); v != 1 {
		t.Error("in-memory gauges are set before the SQL reads")
	}
	if !c.lastBillingOK.IsZero() || !c.lastBurstOK.IsZero() {
		t.Error("a timed-out query must not count as refreshed")
	}
}

func TestCollectorRunStopsWithContext(t *testing.T) {
	m := metrics.New()
	c, _ := testCollector(m, collectorNow)
	c.gpu = fakeGPU{snap: services.GPUQueueSnapshot{Enabled: true, Waiting: 2}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.run(ctx, time.Hour); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if v, _ := gauge(t, m, "mm_gpu_queue_depth", "gpu", "all"); v == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("run must refresh once immediately")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not stop on cancel")
	}
}
