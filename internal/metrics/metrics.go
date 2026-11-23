// Package metrics owns the Prometheus registry exposed at /metrics.
//
// All metrics are registered against a private Registry so tests can build
// fresh instances without panicking on duplicate registrations.
package metrics

import (
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// Registry bundles every metric the API exposes.
type Registry struct {
	Reg *prometheus.Registry

	httpDuration            *prometheus.HistogramVec
	httpStatus              *prometheus.CounterVec
	conversionJobs          *prometheus.CounterVec
	toolUsage               *prometheus.CounterVec
	commandDuration         *prometheus.HistogramVec
	commandFailures         *prometheus.CounterVec
	ffmpegValidationRejects *prometheus.CounterVec
	rateLimitEvents         *prometheus.CounterVec
	gpuWait                 *prometheus.HistogramVec
	gpuRun                  *prometheus.HistogramVec
	cleanupDeletedFiles     prometheus.Counter
	cleanupDeletedBytes     prometheus.Counter
	cleanupErrors           prometheus.Counter
	activeJobs              prometheus.Gauge
	sseSubscribers          prometheus.Gauge
	analyticsEmitEvents     *prometheus.CounterVec
	analyticsEmitBatches    *prometheus.CounterVec
	retentionRegisterFailed prometheus.Counter
	retentionSwept          *prometheus.CounterVec
	retentionWouldDelete    *prometheus.CounterVec
	retentionSweepErrors    *prometheus.CounterVec
	retentionGaveUp         *prometheus.CounterVec
	retentionBacklog        *prometheus.GaugeVec
	accountDeleted          *prometheus.CounterVec
	pushSends               *prometheus.CounterVec
	pushTokensDisabled      *prometheus.CounterVec
	dataDeleted             *prometheus.CounterVec
	billingUnknownPrice     prometheus.Counter
	jobStatusWouldDeny      prometheus.Counter

	// AA09 monitor metrics (docs/admin-app/design/API_OUTBOX_AND_METRICS.md §1).
	jobsOverdue            *prometheus.GaugeVec
	jobOldestProcessing    prometheus.Gauge
	gpuQueueDepth          *prometheus.GaugeVec
	billingWebhookUnproc   prometheus.Gauge
	billingWebhookFailures *prometheus.CounterVec
	assistantSpend         *prometheus.GaugeVec
	assistantSpendCap      prometheus.Gauge
	burstSpend             *prometheus.GaugeVec
	burstSpendCap          *prometheus.GaugeVec
	burstInstanceOldest    prometheus.Gauge
	burstOrphanInstances   prometheus.Gauge
	workerLastSuccess      *prometheus.GaugeVec
	workerInterval         *prometheus.GaugeVec

	// AA16 notify outbox.
	notifyOutboxPending       prometheus.Gauge
	notifyOutboxOldest        prometheus.Gauge
	notifyOutboxDeliveries    *prometheus.CounterVec
	notifyOutboxWriteFailures *prometheus.CounterVec
}

// Worker label values of mm_worker_last_success_timestamp_seconds and
// mm_worker_interval_seconds (AA09). Closed set; notify_outbox is set by
// AA16's dispatcher. A worker that is not running exports no series.
const (
	WorkerRetention    = "retention"
	WorkerCleanup      = "cleanup"
	WorkerBurstReaper  = "burst_reaper"
	WorkerNotifyOutbox = "notify_outbox"
)

// New creates a fresh Registry with all metrics registered.
func New() *Registry {
	reg := prometheus.NewRegistry()
	r := &Registry{Reg: reg}

	r.httpDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mm_http_request_duration_seconds",
		Help:    "HTTP request duration by route, method, and status class.",
		Buckets: prometheus.DefBuckets,
	}, []string{"route", "method", "status_class"})

	r.httpStatus = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_http_requests_total",
		Help: "HTTP requests served by route, method, and status code.",
	}, []string{"route", "method", "status"})

	// AA09: counted once per job at the JobManager's terminal transition. The
	// in-memory job model only ends completed or failed; "cancelled" is reserved
	// and never emitted today. tool is deliberately not a label.
	r.conversionJobs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_conversion_jobs_total",
		Help: "Finished jobs by tool family and status (completed|failed; cancelled is reserved and never emitted), once per job (AA09).",
	}, []string{"family", "status"})

	r.toolUsage = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_tool_usage_total",
		Help: "Tool usage events by tool, media_kind, action, and status.",
	}, []string{"tool", "media_kind", "action", "status"})

	r.commandDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mm_command_duration_seconds",
		Help:    "Subprocess duration by executable, tool, stage, and status.",
		Buckets: []float64{0.1, 0.5, 1, 2, 5, 10, 30, 60, 300, 1800, 7200},
	}, []string{"executable", "tool", "stage", "status"})

	r.commandFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_command_failures_total",
		Help: "Subprocess failures by executable, tool, and stage.",
	}, []string{"executable", "tool", "stage"})

	r.ffmpegValidationRejects = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_ffmpeg_validation_rejects_total",
		Help: "FFmpeg pre-flight validation rejections by reason.",
	}, []string{"reason"})

	r.rateLimitEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_rate_limit_events_total",
		Help: "Rate limit decisions by scope, route, and outcome.",
	}, []string{"scope", "route", "outcome"})

	r.gpuWait = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mm_gpu_wait_seconds",
		Help:    "GPU scheduler wait time by task type and device.",
		Buckets: []float64{0.1, 0.5, 1, 5, 10, 30, 60, 300},
	}, []string{"task", "device"})

	r.gpuRun = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mm_gpu_run_seconds",
		Help:    "GPU job run time by task type and device.",
		Buckets: []float64{1, 5, 10, 30, 60, 300, 600, 1800, 7200},
	}, []string{"task", "device"})

	r.cleanupDeletedFiles = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mm_cleanup_deleted_files_total",
		Help: "Files deleted by the cleanup worker.",
	})
	r.cleanupDeletedBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mm_cleanup_deleted_bytes_total",
		Help: "Bytes deleted by the cleanup worker.",
	})
	r.cleanupErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mm_cleanup_errors_total",
		Help: "Cleanup worker errors.",
	})

	r.activeJobs = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mm_active_jobs",
		Help: "Active conversion jobs in flight.",
	})
	r.sseSubscribers = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mm_sse_subscribers",
		Help: "Connected SSE subscribers across all jobs.",
	})

	// Product-analytics emission (internal/analyticsemit). These are the only
	// visibility into a feed that is deliberately silent on failure: nothing in
	// that package ever returns an error to a caller, so `failed` and `dropped`
	// climbing is the sole signal that server-truth events are not arriving.
	r.analyticsEmitEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_analytics_emit_events_total",
		Help: "Server-truth analytics events by outcome (sent, failed, dropped, skipped_no_identity).",
	}, []string{"result"})
	r.analyticsEmitBatches = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_analytics_emit_batches_total",
		Help: "Server-truth analytics batches POSTed to the analytics service, by status.",
	}, []string{"status"})

	r.retentionRegisterFailed = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mm_retention_register_failed_total",
		Help: "Retained-object ledger writes that failed (MM22); the request still succeeded.",
	})

	r.retentionSwept = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_retention_swept_total",
		Help: "Ledger rows the retention sweeper deleted, by kind (MM23).",
	}, []string{"kind"})
	r.retentionWouldDelete = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_retention_would_delete_total",
		Help: "Ledger rows the sweeper WOULD have deleted in dry-run mode, by kind (MM23).",
	}, []string{"kind"})
	r.retentionSweepErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_retention_sweep_errors_total",
		Help: "Failed attempts to delete a ledger row, by kind (MM23).",
	}, []string{"kind"})
	r.retentionGaveUp = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_retention_gave_up_total",
		Help: "Ledger rows the sweeper stopped retrying after the max attempts, by kind; they need a human (MM23).",
	}, []string{"kind"})
	r.retentionBacklog = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mm_retention_backlog",
		Help: "Overdue, undeleted ledger rows: state=due (retryable) or state=gave_up (stuck) (MM23).",
	}, []string{"state"})

	r.accountDeleted = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_account_deleted_total",
		Help: "DELETE /api/account outcomes: completed, incomplete (a step failed, retryable), files_pending (S3 not clean, nothing else touched) (MM24).",
	}, []string{"result"})
	r.pushSends = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_push_sends_total",
		Help: "FCM send attempts per token by platform and outcome: sent, failed, token_disabled (MA23).",
	}, []string{"platform", "outcome"})
	r.pushTokensDisabled = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_push_tokens_disabled_total",
		Help: "Push tokens disabled by reason: unregistered, invalid (FCM said so) (MA23).",
	}, []string{"reason"})
	r.dataDeleted = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_data_deleted_total",
		Help: "User-initiated deletions by scope: item (a job), project, all (MM24).",
	}, []string{"scope"})

	r.billingUnknownPrice = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mm_billing_unknown_price_total",
		Help: "Webhook entitlement decisions whose Stripe price id is not configured; granted premium, never pro (MM39).",
	})

	r.jobStatusWouldDeny = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mm_job_status_ownership_would_deny_total",
		Help: "Job status / SSE requests that would be 404 with JOB_STATUS_OWNERSHIP_ENFORCE=true but were allowed (MA08 rollout).",
	})

	r.jobsOverdue = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mm_jobs_overdue",
		Help: "In-memory jobs processing longer than 3x their family's normal duration (JOBS_NORMAL_SECONDS), by family (AA09).",
	}, []string{"family"})
	r.jobOldestProcessing = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mm_job_oldest_processing_seconds",
		Help: "Age in seconds of the oldest in-memory processing job; 0 when none (AA09).",
	})
	r.gpuQueueDepth = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mm_gpu_queue_depth",
		Help: "Callers parked in the shared GPU scheduler; gpu=\"all\" (waiters are not per card until they acquire) (AA09).",
	}, []string{"gpu"})
	r.billingWebhookUnproc = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mm_billing_webhook_unprocessed",
		Help: "mm_billing_events rows with processed_at IS NULL AND error IS NOT NULL; keeps its last value while the database is unreachable (AA09).",
	})
	r.billingWebhookFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_billing_webhook_failures_total",
		Help: "Stripe webhook events whose processing returned an error (Stripe retries), by event type or other (AA09).",
	}, []string{"type"})
	r.assistantSpend = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mm_assistant_spend_usd",
		Help: "Medi spend in USD (settled plus in-flight reservations), window=today (UTC) (AA09).",
	}, []string{"window"})
	r.assistantSpendCap = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mm_assistant_spend_cap_usd",
		Help: "ASSISTANT_DAILY_SPEND_CAP_USD; <= 0 means the cap is off (AA09).",
	})
	r.burstSpend = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mm_burst_spend_usd",
		Help: "GPU burst spend in USD (settled plus reservations) by window: today, month (UTC) (AA09).",
	}, []string{"window"})
	r.burstSpendCap = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mm_burst_spend_cap_usd",
		Help: "BURST_DAILY_SPEND_CAP_USD (window=today) and BURST_MONTHLY_SPEND_CAP_USD (window=month) (AA09).",
	}, []string{"window"})
	r.burstInstanceOldest = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mm_burst_instance_oldest_seconds",
		Help: "Age in seconds of the oldest launched, not terminated burst_runs row; 0 when none; keeps its last value while the database is unreachable (AA09).",
	})
	r.burstOrphanInstances = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mm_burst_orphan_instances",
		Help: "Launched, not terminated burst_runs rows with no active in-memory job and no live Lab session (AA09).",
	})
	r.workerLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mm_worker_last_success_timestamp_seconds",
		Help: "Unix time of a background worker's last successful pass, by worker (retention, cleanup, burst_reaper, notify_outbox); absent = not running (AA09).",
	}, []string{"worker"})
	r.workerInterval = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "mm_worker_interval_seconds",
		Help: "A background worker's configured interval in seconds, by worker (AA09).",
	}, []string{"worker"})

	r.notifyOutboxPending = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mm_notify_outbox_pending",
		Help: "Undelivered mm_notify_outbox rows; keeps its last value while the database is unreachable (AA16).",
	})
	r.notifyOutboxOldest = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mm_notify_outbox_oldest_seconds",
		Help: "Age in seconds of the oldest undelivered mm_notify_outbox row; 0 when none (AA16).",
	})
	r.notifyOutboxDeliveries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_notify_outbox_deliveries_total",
		Help: "Outbox rows the dispatcher handled, by outcome: delivered (2xx) or retry (AA16).",
	}, []string{"outcome"})
	r.notifyOutboxWriteFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mm_notify_outbox_write_failures_total",
		Help: "Failed mm_notify_outbox inserts, by event type (AA16). A billing failure also fails its webhook (Stripe retries).",
	}, []string{"type"})

	reg.MustRegister(
		r.notifyOutboxPending, r.notifyOutboxOldest, r.notifyOutboxDeliveries, r.notifyOutboxWriteFailures,
		r.jobsOverdue, r.jobOldestProcessing, r.gpuQueueDepth,
		r.billingWebhookUnproc, r.billingWebhookFailures,
		r.assistantSpend, r.assistantSpendCap, r.burstSpend, r.burstSpendCap,
		r.burstInstanceOldest, r.burstOrphanInstances,
		r.workerLastSuccess, r.workerInterval,
		r.billingUnknownPrice, r.jobStatusWouldDeny,
		r.accountDeleted, r.dataDeleted, r.pushSends, r.pushTokensDisabled,
		r.retentionSwept, r.retentionWouldDelete, r.retentionSweepErrors, r.retentionGaveUp, r.retentionBacklog,
		r.httpDuration, r.httpStatus, r.conversionJobs, r.toolUsage,
		r.commandDuration, r.commandFailures, r.ffmpegValidationRejects,
		r.rateLimitEvents, r.gpuWait, r.gpuRun,
		r.cleanupDeletedFiles, r.cleanupDeletedBytes, r.cleanupErrors,
		r.activeJobs, r.sseSubscribers,
		r.analyticsEmitEvents, r.analyticsEmitBatches,
		r.retentionRegisterFailed,
	)
	return r
}

// AnalyticsEmitEvents records n server-truth analytics events with one outcome.
func (r *Registry) AnalyticsEmitEvents(result string, n int) {
	if r == nil || n <= 0 {
		return
	}
	r.analyticsEmitEvents.WithLabelValues(result).Add(float64(n))
}

// AnalyticsEmitBatch records one POSTed batch.
func (r *Registry) AnalyticsEmitBatch(status string) {
	if r == nil {
		return
	}
	r.analyticsEmitBatches.WithLabelValues(status).Inc()
}

// Middleware records http duration + status per request.
func (r *Registry) Middleware() gin.HandlerFunc {
	if r == nil {
		return func(c *gin.Context) { c.Next() }
	}
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		route := c.FullPath()
		if route == "" {
			route = "unknown"
		}
		status := c.Writer.Status()
		statusClass := classifyStatus(status)
		r.httpDuration.WithLabelValues(route, c.Request.Method, statusClass).Observe(time.Since(start).Seconds())
		r.httpStatus.WithLabelValues(route, c.Request.Method, strconv.Itoa(status)).Inc()
	}
}

// Helpers --------------------------------------------------------------------

// ConversionJob records one finished job by family and status (AA09).
func (r *Registry) ConversionJob(family, status string) {
	if r == nil {
		return
	}
	r.conversionJobs.WithLabelValues(family, status).Inc()
}

// ToolUsage records a tool usage attempt.
func (r *Registry) ToolUsage(tool, mediaKind, action, status string) {
	if r == nil {
		return
	}
	r.toolUsage.WithLabelValues(tool, mediaKind, action, status).Inc()
}

// CommandDuration records a subprocess run.
func (r *Registry) CommandDuration(executable, tool, stage string, success bool, d time.Duration) {
	if r == nil {
		return
	}
	status := "ok"
	if !success {
		status = "fail"
		r.commandFailures.WithLabelValues(executable, tool, stage).Inc()
	}
	r.commandDuration.WithLabelValues(executable, tool, stage, status).Observe(d.Seconds())
}

// FFmpegValidationReject records a validation rejection.
func (r *Registry) FFmpegValidationReject(reason string) {
	if r == nil {
		return
	}
	r.ffmpegValidationRejects.WithLabelValues(reason).Inc()
}

// RateLimitAllowed records an allowed rate-limit decision.
func (r *Registry) RateLimitAllowed(scope, route string) {
	if r == nil {
		return
	}
	r.rateLimitEvents.WithLabelValues(scope, route, "allowed").Inc()
}

// RateLimitBlocked records a blocked rate-limit decision.
func (r *Registry) RateLimitBlocked(scope, route string) {
	if r == nil {
		return
	}
	r.rateLimitEvents.WithLabelValues(scope, route, "blocked").Inc()
}

// GPUWait records GPU scheduler wait time.
func (r *Registry) GPUWait(task, device string, d time.Duration) {
	if r == nil {
		return
	}
	r.gpuWait.WithLabelValues(task, device).Observe(d.Seconds())
}

// GPURun records GPU job run time.
func (r *Registry) GPURun(task, device string, d time.Duration) {
	if r == nil {
		return
	}
	r.gpuRun.WithLabelValues(task, device).Observe(d.Seconds())
}

// CleanupDeleted records cleanup output.
func (r *Registry) CleanupDeleted(files int64, bytes int64) {
	if r == nil {
		return
	}
	if files > 0 {
		r.cleanupDeletedFiles.Add(float64(files))
	}
	if bytes > 0 {
		r.cleanupDeletedBytes.Add(float64(bytes))
	}
}

// CleanupError increments the cleanup error counter.
func (r *Registry) CleanupError() {
	if r == nil {
		return
	}
	r.cleanupErrors.Inc()
}

// SetActiveJobs sets the active-jobs gauge.
func (r *Registry) SetActiveJobs(n int) {
	if r == nil {
		return
	}
	r.activeJobs.Set(float64(n))
}

// IncSSE / DecSSE adjust the subscriber count.
func (r *Registry) IncSSE() {
	if r == nil {
		return
	}
	r.sseSubscribers.Inc()
}

// DecSSE decrements the SSE subscriber gauge.
func (r *Registry) DecSSE() {
	if r == nil {
		return
	}
	r.sseSubscribers.Dec()
}

func classifyStatus(status int) string {
	switch {
	case status >= 500:
		return "5xx"
	case status >= 400:
		return "4xx"
	case status >= 300:
		return "3xx"
	case status >= 200:
		return "2xx"
	default:
		return "1xx"
	}
}

// RetentionRegisterFailed counts a failed retained-objects ledger write.
func (r *Registry) RetentionRegisterFailed() {
	if r == nil {
		return
	}
	r.retentionRegisterFailed.Inc()
}

// RetentionSwept counts ledger rows the sweeper deleted.
func (r *Registry) RetentionSwept(kind string, n int) {
	if r == nil || n <= 0 {
		return
	}
	r.retentionSwept.WithLabelValues(kind).Add(float64(n))
}

// RetentionWouldDelete counts rows a dry-run sweep would have deleted.
func (r *Registry) RetentionWouldDelete(kind string, n int) {
	if r == nil || n <= 0 {
		return
	}
	r.retentionWouldDelete.WithLabelValues(kind).Add(float64(n))
}

// RetentionSweepError counts one failed delete attempt.
func (r *Registry) RetentionSweepError(kind string) {
	if r == nil {
		return
	}
	r.retentionSweepErrors.WithLabelValues(kind).Inc()
}

// RetentionGaveUp counts one row that hit the attempts ceiling.
func (r *Registry) RetentionGaveUp(kind string) {
	if r == nil {
		return
	}
	r.retentionGaveUp.WithLabelValues(kind).Inc()
}

// SetRetentionBacklog sets the retention_backlog gauge.
func (r *Registry) SetRetentionBacklog(due, gaveUp int64) {
	if r == nil {
		return
	}
	r.retentionBacklog.WithLabelValues("due").Set(float64(due))
	r.retentionBacklog.WithLabelValues("gave_up").Set(float64(gaveUp))
}

// AccountDeleted counts a finished DELETE /api/account by result
// (completed, incomplete, files_pending).
func (r *Registry) AccountDeleted(result string) {
	if r == nil {
		return
	}
	r.accountDeleted.WithLabelValues(result).Inc()
}

// PushSend counts one FCM attempt (outcome: sent, failed, token_disabled).
func (r *Registry) PushSend(platform, outcome string) {
	if r == nil {
		return
	}
	r.pushSends.WithLabelValues(platform, outcome).Inc()
}

// PushTokenDisabled counts a token disabled after an FCM verdict.
func (r *Registry) PushTokenDisabled(reason string) {
	if r == nil {
		return
	}
	r.pushTokensDisabled.WithLabelValues(reason).Inc()
}

// DataDeleted counts a user-initiated deletion by scope (item, project, all).
func (r *Registry) DataDeleted(scope string) {
	if r == nil {
		return
	}
	r.dataDeleted.WithLabelValues(scope).Inc()
}

// BillingUnknownPrice counts a subscription whose price id is not in the
// configured price -> tier table (granted premium) (MM39).
func (r *Registry) BillingUnknownPrice() {
	if r == nil {
		return
	}
	r.billingUnknownPrice.Inc()
}

// JobStatusWouldDeny counts a job-status/SSE request allowed only because
// JOB_STATUS_OWNERSHIP_ENFORCE is off (MA08).
func (r *Registry) JobStatusWouldDeny() {
	if r == nil {
		return
	}
	r.jobStatusWouldDeny.Inc()
}

// AA09 monitor metrics --------------------------------------------------------

// SetJobsOverdue sets mm_jobs_overdue for every family in families (0 when
// absent from counts), so each family keeps one stable series.
func (r *Registry) SetJobsOverdue(families []string, counts map[string]int) {
	if r == nil {
		return
	}
	for _, f := range families {
		r.jobsOverdue.WithLabelValues(f).Set(float64(counts[f]))
	}
}

// SetJobOldestProcessing sets mm_job_oldest_processing_seconds.
func (r *Registry) SetJobOldestProcessing(seconds float64) {
	if r == nil {
		return
	}
	r.jobOldestProcessing.Set(seconds)
}

// SetGPUQueueDepth sets mm_gpu_queue_depth{gpu="all"}.
func (r *Registry) SetGPUQueueDepth(waiting int) {
	if r == nil {
		return
	}
	r.gpuQueueDepth.WithLabelValues("all").Set(float64(waiting))
}

// SetBillingWebhookUnprocessed sets mm_billing_webhook_unprocessed.
func (r *Registry) SetBillingWebhookUnprocessed(n int64) {
	if r == nil {
		return
	}
	r.billingWebhookUnproc.Set(float64(n))
}

// BillingWebhookFailure counts one webhook whose processing returned an error.
// eventType must already be reduced to the closed set (billing.Processor does).
func (r *Registry) BillingWebhookFailure(eventType string) {
	if r == nil {
		return
	}
	r.billingWebhookFailures.WithLabelValues(eventType).Inc()
}

// SetAssistantSpend sets mm_assistant_spend_usd{window="today"} and the cap.
func (r *Registry) SetAssistantSpend(todayUSD, capUSD float64) {
	if r == nil {
		return
	}
	r.assistantSpend.WithLabelValues("today").Set(todayUSD)
	r.assistantSpendCap.Set(capUSD)
}

// SetBurstSpend sets mm_burst_spend_usd and mm_burst_spend_cap_usd for the
// today and month windows.
func (r *Registry) SetBurstSpend(todayUSD, monthUSD, dayCapUSD, monthCapUSD float64) {
	if r == nil {
		return
	}
	r.burstSpend.WithLabelValues("today").Set(todayUSD)
	r.burstSpend.WithLabelValues("month").Set(monthUSD)
	r.burstSpendCap.WithLabelValues("today").Set(dayCapUSD)
	r.burstSpendCap.WithLabelValues("month").Set(monthCapUSD)
}

// SetBurstInstances sets mm_burst_instance_oldest_seconds and
// mm_burst_orphan_instances.
func (r *Registry) SetBurstInstances(oldestSeconds float64, orphans int) {
	if r == nil {
		return
	}
	r.burstInstanceOldest.Set(oldestSeconds)
	r.burstOrphanInstances.Set(float64(orphans))
}

// WorkerSucceeded stamps mm_worker_last_success_timestamp_seconds{worker} with
// the current time.
func (r *Registry) WorkerSucceeded(worker string) {
	if r == nil {
		return
	}
	r.workerLastSuccess.WithLabelValues(worker).SetToCurrentTime()
}

// SetNotifyOutboxBacklog sets mm_notify_outbox_pending and _oldest_seconds.
func (r *Registry) SetNotifyOutboxBacklog(pending int64, oldestSeconds float64) {
	if r == nil {
		return
	}
	r.notifyOutboxPending.Set(float64(pending))
	r.notifyOutboxOldest.Set(oldestSeconds)
}

// NotifyOutboxDelivered counts n rows with one dispatcher outcome
// (delivered | retry).
func (r *Registry) NotifyOutboxDelivered(outcome string, n int) {
	if r == nil || n <= 0 {
		return
	}
	r.notifyOutboxDeliveries.WithLabelValues(outcome).Add(float64(n))
}

// NotifyOutboxWriteFailed counts one failed outbox insert of eventType (one
// of the seven outbox types, else "other").
func (r *Registry) NotifyOutboxWriteFailed(eventType string) {
	if r == nil {
		return
	}
	r.notifyOutboxWriteFailures.WithLabelValues(eventType).Inc()
}

// SetWorkerInterval sets mm_worker_interval_seconds{worker}.
func (r *Registry) SetWorkerInterval(worker string, interval time.Duration) {
	if r == nil {
		return
	}
	r.workerInterval.WithLabelValues(worker).Set(interval.Seconds())
}
