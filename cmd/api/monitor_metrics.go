package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrrobotisreal/media_manipulator_api/internal/burst"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
)

// AA09 monitor-metrics collector (docs/admin-app/design/API_OUTBOX_AND_METRICS.md
// §1, RUNBOOK §4.21). One goroutine refreshes the gauges the admin monitor
// reads every monitorRefreshEvery, never per scrape, each pass under
// monitorPassTimeout. /metrics only ever reads values already set, so a slow
// or dead database can freeze the SQL-backed gauges but never blocks a scrape.
//
//   - in-memory gauges (processing-job age, overdue, GPU queue depth, spend
//     from the caps' own 30 s caches) are set on every pass;
//   - SQL-backed gauges (mm_billing_webhook_unprocessed, mm_burst_instance_*,
//     mm_burst_orphan_instances) keep their last value when the query fails or
//     times out, and the collector logs one WARN per monitorWarnEvery at most.

const (
	monitorRefreshEvery = 30 * time.Second
	monitorPassTimeout  = 3 * time.Second
	monitorWarnEvery    = 10 * time.Minute
)

// Consumer-side interfaces, satisfied by the real types and faked in tests.

// jobLister is the slice of *services.JobManager the collector reads.
type jobLister interface {
	ProcessingJobs() []services.ProcessingJob
	ActiveJobIDs() map[string]struct{}
}

// gpuSnapshotter is the slice of *services.GPUScheduler the collector reads.
type gpuSnapshotter interface {
	Snapshot() services.GPUQueueSnapshot
}

// spender is the slice of *assistant.SpendCap the collector reads.
type spender interface {
	Spent(ctx context.Context) float64
}

// burstSpender is the slice of *burst.Ledger the collector reads.
type burstSpender interface {
	Spent(ctx context.Context) burst.Spend
}

// openBurstInstance is one launched, not terminated burst_runs row.
type openBurstInstance struct {
	JobID      string
	AgeSeconds float64
	// LabSessionLive is purpose = 'lab' with session_until in the future: a
	// parked Lab instance, live by design (MM138) even with no active job.
	LabSessionLive bool
}

// sqlCounter is the collector's two database reads.
type sqlCounter interface {
	BillingWebhookUnprocessed(ctx context.Context) (int64, error)
	OpenBurstInstances(ctx context.Context) ([]openBurstInstance, error)
}

// outboxBacklogger is the collector's notify outbox read (AA16):
// undelivered rows and the age of the oldest one.
type outboxBacklogger interface {
	NotifyOutboxBacklog(ctx context.Context) (pending int64, oldestSeconds float64, err error)
}

// pgMonitorQueries is the Postgres sqlCounter.
type pgMonitorQueries struct{ pool *pgxpool.Pool }

const (
	billingWebhookUnprocessedSQL = `SELECT count(*) FROM mm_billing_events WHERE processed_at IS NULL AND error IS NOT NULL`
	// Ages and the Lab-session test use the database clock, like the rows.
	openBurstInstancesSQL = `SELECT job_id, GREATEST(EXTRACT(EPOCH FROM (now() - launched_at)), 0)::float8,
 (COALESCE(purpose, 'burst') = 'lab' AND session_until IS NOT NULL AND session_until > now())
 FROM burst_runs WHERE terminated_at IS NULL AND launched_at IS NOT NULL`
)

var errNoMonitorDB = errors.New("monitor metrics: no database")

func (q pgMonitorQueries) BillingWebhookUnprocessed(ctx context.Context) (int64, error) {
	if q.pool == nil {
		return 0, errNoMonitorDB
	}
	var n int64
	err := q.pool.QueryRow(ctx, billingWebhookUnprocessedSQL).Scan(&n)
	return n, err
}

// NotifyOutboxBacklog reads mm_notify_outbox (notifyoutbox.BacklogSQL).
func (q pgMonitorQueries) NotifyOutboxBacklog(ctx context.Context) (int64, float64, error) {
	if q.pool == nil {
		return 0, 0, errNoMonitorDB
	}
	return notifyoutbox.Backlog(ctx, q.pool)
}

func (q pgMonitorQueries) OpenBurstInstances(ctx context.Context) ([]openBurstInstance, error) {
	if q.pool == nil {
		return nil, errNoMonitorDB
	}
	rows, err := q.pool.Query(ctx, openBurstInstancesSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []openBurstInstance
	for rows.Next() {
		var r openBurstInstance
		if err := rows.Scan(&r.JobID, &r.AgeSeconds, &r.LabSessionLive); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// monitorCollector holds the sources; any of them may be nil, and a nil source
// exports no series for its gauges (absent, not zero).
type monitorCollector struct {
	m       *metrics.Registry
	jobs    jobLister
	gpu     gpuSnapshotter
	medi    spender
	mediCap float64
	burst   burstSpender
	sql     sqlCounter
	outbox  outboxBacklogger
	normal  map[string]time.Duration
	log     *slog.Logger

	now      func() time.Time
	timeout  time.Duration
	warnGap  time.Duration
	mu       sync.Mutex
	lastWarn time.Time
	// lastSQLOK is when each SQL-backed gauge was last refreshed (the
	// "last refreshed" guard; zero = never). For tests and logs.
	lastBillingOK time.Time
	lastBurstOK   time.Time
	lastOutboxOK  time.Time
}

func newMonitorCollector(m *metrics.Registry, normal map[string]time.Duration, log *slog.Logger) *monitorCollector {
	if log == nil {
		log = slog.Default()
	}
	return &monitorCollector{m: m, normal: normal, log: log, now: time.Now,
		timeout: monitorPassTimeout, warnGap: monitorWarnEvery}
}

// run refreshes once at once, then every `every` until ctx ends.
func (c *monitorCollector) run(ctx context.Context, every time.Duration) {
	c.refresh(ctx)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.refresh(ctx)
		}
	}
}

// refresh is one pass, bounded by c.timeout.
func (c *monitorCollector) refresh(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	now := c.now()

	if c.jobs != nil {
		overdue := map[string]int{}
		var oldest float64
		for _, j := range c.jobs.ProcessingJobs() {
			age := now.Sub(j.CreatedAt)
			if s := age.Seconds(); s > oldest {
				oldest = s
			}
			if n, ok := c.normal[j.Family]; ok && n > 0 && age > services.OverdueFactor*n {
				overdue[j.Family]++
			}
		}
		c.m.SetJobsOverdue(services.JobFamilies, overdue)
		c.m.SetJobOldestProcessing(oldest)
	}
	if c.gpu != nil {
		c.m.SetGPUQueueDepth(c.gpu.Snapshot().Waiting)
	}
	if c.medi != nil {
		c.m.SetAssistantSpend(c.medi.Spent(ctx), c.mediCap)
	}
	if c.burst != nil {
		s := c.burst.Spent(ctx)
		c.m.SetBurstSpend(float64(s.DayMicros)/1e6, float64(s.MonthMicros)/1e6,
			float64(s.DayCapMicros)/1e6, float64(s.MonthCapMicros)/1e6)
	}
	if c.outbox != nil {
		// AA16: frozen on error like the other SQL gauges (the table is
		// missing until the migration runs: one WARN per 10 min at most).
		if n, oldest, err := c.outbox.NotifyOutboxBacklog(ctx); err != nil {
			c.warn("notify outbox backlog query failed; gauges keep their last value", err)
		} else {
			c.m.SetNotifyOutboxBacklog(n, oldest)
			c.lastOutboxOK = now
		}
	}
	if c.sql == nil {
		return
	}
	if n, err := c.sql.BillingWebhookUnprocessed(ctx); err != nil {
		c.warn("billing webhook count failed; gauge keeps its last value", err)
	} else {
		c.m.SetBillingWebhookUnprocessed(n)
		c.lastBillingOK = now
	}
	rows, err := c.sql.OpenBurstInstances(ctx)
	if err != nil {
		c.warn("burst instance query failed; gauges keep their last value", err)
		return
	}
	var active map[string]struct{}
	if c.jobs != nil {
		active = c.jobs.ActiveJobIDs()
	}
	var oldest float64
	orphans := 0
	for _, r := range rows {
		if r.AgeSeconds > oldest {
			oldest = r.AgeSeconds
		}
		if r.LabSessionLive {
			continue
		}
		if _, live := active[r.JobID]; r.JobID == "" || !live {
			orphans++
		}
	}
	c.m.SetBurstInstances(oldest, orphans)
	c.lastBurstOK = now
}

// warn logs at most once per c.warnGap.
func (c *monitorCollector) warn(msg string, err error) {
	c.mu.Lock()
	now := c.now()
	if !c.lastWarn.IsZero() && now.Sub(c.lastWarn) < c.warnGap {
		c.mu.Unlock()
		return
	}
	c.lastWarn = now
	c.mu.Unlock()
	c.log.Warn("monitor metrics: "+msg, "error", err.Error())
}

// Sources main hands to the collector, set by the wiring that builds them.
var (
	// monitorAssistantSpend is Medi's spend cap (newAssistantHandler).
	monitorAssistantSpend spender
	// monitorBurstLedger is the burst cap ledger (startBurst); nil without a database.
	monitorBurstLedger burstSpender
)

// startMonitorMetrics builds and starts the collector (main, MetricsEnabled only).
func startMonitorMetrics(ctx context.Context, m *metrics.Registry, jobs *services.JobManager, pool *pgxpool.Pool,
	mediCapUSD float64, normalOverrides map[string]int, log *slog.Logger) *monitorCollector {
	normal, ignored := services.NormalJobDurations(normalOverrides)
	if len(ignored) > 0 {
		log.Warn("JOBS_NORMAL_SECONDS: ignoring unknown families or non-positive values", "families", ignored)
	}
	c := newMonitorCollector(m, normal, log)
	if jobs != nil {
		c.jobs = jobs
	}
	c.gpu = services.SharedGPUScheduler()
	c.medi, c.mediCap = monitorAssistantSpend, mediCapUSD
	c.burst = monitorBurstLedger
	if pool != nil {
		c.sql = pgMonitorQueries{pool: pool}
		c.outbox = pgMonitorQueries{pool: pool}
	}
	go c.run(ctx, monitorRefreshEvery)
	return c
}
