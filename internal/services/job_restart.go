package services

import (
	"context"
	"log/slog"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// MM237: a job cut off by an API restart gives its allowance back, exactly once.
//
// The charge itself has always been durable (mm_usage_counters), but the record
// of "this job owes these units back if it fails" lived only in quotaByJob, in
// this process's memory. A restart (every deploy) lost it, so a job running at
// that moment kept its units and delivered nothing: one AI job before MM236, up
// to 40 for a long restoration since.
//
// Now the job's units are also written to mm_quota_holds when the job takes its
// charge. The hold is removed exactly once:
//   - the job completes: released (the units stay counted);
//   - the job fails: refunded, the DELETE of the hold and the counter decrement
//     in one statement, so nothing can give the same units back twice;
//   - the API stops: InterruptRunning (the SIGTERM drain) fails every running
//     job with models.ErrorCodeInterruptedByRestart, which refunds it; anything
//     the drain could not reach (SIGKILL, a crash, a database blip) is refunded
//     by SweepInterruptedJobs when the next process starts.

// QuotaHoldStore is the slice of *telemetry.Store the durable holds need.
type QuotaHoldStore interface {
	HoldQuota(ctx context.Context, jobID string, holds []telemetry.QuotaHold) error
	RefundQuotaHolds(ctx context.Context, jobID string) (int, error)
	ReleaseQuotaHolds(ctx context.Context, jobID string) error
}

// RestartSweepStore is what the boot sweep needs on top of QuotaHoldStore.
type RestartSweepStore interface {
	QuotaHoldStore
	ReleaseCompletedQuotaHolds(ctx context.Context) (int64, error)
	FailInterruptedJobs(ctx context.Context, heldMessage, plainMessage string) ([]string, error)
	QuotaHoldJobs(ctx context.Context) ([]string, error)
}

// DurableQuota is a charge that can be held in Postgres: the units it stands
// for, and a switch that routes its Refund through the hold.
// *middleware.QuotaCharge and middleware.QuotaCharges satisfy it.
type DurableQuota interface {
	QuotaHolds() []telemetry.QuotaHold
	// HoldDurably routes later refunds through refund (nil: back to the direct
	// decrement). False when the charge was already given back.
	HoldDurably(refund func(reason string) bool) bool
}

// quotaHoldTimeout bounds every hold statement; a slow database must not hold
// up a job start or a pipeline's last step for long.
const quotaHoldTimeout = 5 * time.Second

// SetQuotaHoldStore turns the durable holds on (boot, after the migration is
// known to have run). Nil leaves the pre-MM237 in-memory refund only.
func (jm *JobManager) SetQuotaHoldStore(s QuotaHoldStore) {
	if jm == nil {
		return
	}
	jm.emitMu.Lock()
	jm.holds = s
	jm.emitMu.Unlock()
}

func (jm *JobManager) quotaHoldStore() QuotaHoldStore {
	jm.emitMu.RLock()
	defer jm.emitMu.RUnlock()
	return jm.holds
}

// holdQuotaDurably writes the job's hold and routes the charge's refund
// through it. Fails open: if the hold cannot be written the charge keeps its
// in-memory refund, exactly as before MM237.
func (jm *JobManager) holdQuotaDurably(jobID string, charge QuotaRefunder) {
	store := jm.quotaHoldStore()
	dq, ok := charge.(DurableQuota)
	if store == nil || !ok {
		return
	}
	holds := dq.QuotaHolds()
	if len(holds) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), quotaHoldTimeout)
	err := store.HoldQuota(ctx, jobID, holds)
	cancel()
	if err != nil {
		slog.Warn("quota: hold not recorded; a restart during this job will not refund it",
			"job_id", jobID, "error", err.Error())
		return
	}
	jm.emitMu.Lock()
	if jm.heldJobs == nil {
		jm.heldJobs = make(map[string]struct{})
	}
	jm.heldJobs[jobID] = struct{}{}
	jm.emitMu.Unlock()
	if !dq.HoldDurably(func(reason string) bool { return jm.refundHold(store, jobID, reason) }) {
		// Refunded between the charge and the hold (a cache hit): the hold
		// must not give the same units back a second time.
		jm.releaseQuotaHold(jobID)
	}
}

// refundHold gives a held job's units back through its hold, once. Every unit
// of a multi-unit charge calls it; after the first success the job is no
// longer in heldJobs and the rest return at once.
func (jm *JobManager) refundHold(store QuotaHoldStore, jobID, reason string) bool {
	jm.emitMu.RLock()
	_, held := jm.heldJobs[jobID]
	jm.emitMu.RUnlock()
	if !held {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), quotaHoldTimeout)
	defer cancel()
	n, err := store.RefundQuotaHolds(ctx, jobID)
	if err != nil {
		// The hold stays; the next start's sweep gives the units back.
		slog.Warn("quota: refund failed; the next API start retries it",
			"job_id", jobID, "reason", reason, "error", err.Error())
		return false
	}
	jm.emitMu.Lock()
	delete(jm.heldJobs, jobID)
	jm.emitMu.Unlock()
	return n > 0
}

// releaseQuotaHold drops a delivered job's hold: its units stay counted, and
// its charge goes back to the direct decrement.
func (jm *JobManager) releaseQuotaHold(jobID string) {
	jm.emitMu.Lock()
	_, held := jm.heldJobs[jobID]
	delete(jm.heldJobs, jobID)
	store := jm.holds
	charge := jm.quotaByJob[jobID]
	jm.emitMu.Unlock()
	if !held || store == nil {
		return
	}
	if dq, ok := charge.(DurableQuota); ok {
		dq.HoldDurably(nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), quotaHoldTimeout)
	defer cancel()
	if err := store.ReleaseQuotaHolds(ctx, jobID); err != nil {
		slog.Warn("quota: hold not released", "job_id", jobID, "error", err.Error())
	}
}

// InterruptRunning is the SIGTERM drain (MM237): every job still pending or
// processing fails with models.ErrorCodeInterruptedByRestart and gives its
// units back, and the failure is written to mm_conversion_jobs before the
// process exits (bounded by timeout). Later updates from the pipelines still
// running in these last seconds are ignored. Returns how many jobs it ended.
func (jm *JobManager) InterruptRunning(timeout time.Duration) int {
	if jm == nil {
		return 0
	}
	jm.mu.RLock()
	var ids []string
	for id, job := range jm.jobs {
		if job.Status == models.StatusPending || job.Status == models.StatusProcessing {
			ids = append(ids, id)
		}
	}
	jm.mu.RUnlock()
	for _, id := range ids {
		_ = jm.updateJobError(id, models.InterruptedByRestartMessage, models.ErrorCodeInterruptedByRestart, models.ErrorCodeInterruptedByRestart)
	}
	// Every queued lifecycle write lands before exit, these failures and any
	// completion of the last seconds alike: a completed job whose row still
	// said processing would be failed by the next start's sweep.
	jm.flushRecords(timeout)
	return len(ids)
}

// RestartSweep is what SweepInterruptedJobs did.
type RestartSweep struct {
	// Jobs is how many job rows the previous process left unfinished and the
	// sweep marked failed.
	Jobs int
	// RefundedJobs and RefundedUnits are the holds given back.
	RefundedJobs  int
	RefundedUnits int
	// Released is how many holds of completed jobs were dropped (their
	// release had not reached the database).
	Released int64
}

// SweepInterruptedJobs runs once at boot, before the HTTP server accepts a
// request, so every unfinished row and every hold belongs to a previous
// process (the API runs one process). Completed jobs' leftover holds are
// released first, so only undelivered work is refunded; each refund deletes
// its hold, so a second sweep finds nothing.
func SweepInterruptedJobs(ctx context.Context, store RestartSweepStore) (RestartSweep, error) {
	var out RestartSweep
	if store == nil {
		return out, nil
	}
	released, err := store.ReleaseCompletedQuotaHolds(ctx)
	if err != nil {
		return out, err
	}
	out.Released = released
	failed, err := store.FailInterruptedJobs(ctx, models.InterruptedByRestartMessage, models.InterruptedNoRefundMessage)
	if err != nil {
		return out, err
	}
	out.Jobs = len(failed)
	held, err := store.QuotaHoldJobs(ctx)
	if err != nil {
		return out, err
	}
	for _, id := range held {
		n, err := store.RefundQuotaHolds(ctx, id)
		if err != nil {
			return out, err
		}
		if n > 0 {
			out.RefundedJobs++
			out.RefundedUnits += n
		}
	}
	return out, nil
}

// FlushForTest waits until every queued job-row write has reached the
// recorder. Tests in other packages use it; production never waits on the queue.
func (jm *JobManager) FlushForTest(timeout time.Duration) bool { return jm.flushRecords(timeout) }
