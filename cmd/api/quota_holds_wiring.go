package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// startQuotaHolds is MM237's boot step. Before the HTTP server accepts a
// request: give back the units of every job the previous process left
// unfinished (and mark those rows failed, interrupted_by_restart), then turn
// on the durable hold for this process's jobs. Until migration
// 20261211001_add_quota_holds has run, both are skipped with one warning and
// the pre-MM237 in-memory refund is all there is.
func startQuotaHolds(ctx context.Context, store *telemetry.Store, jm *services.JobManager, log *slog.Logger) {
	if store == nil || !store.Enabled() || jm == nil {
		return
	}
	if !store.QuotaHoldsReady(ctx) {
		log.Warn("quota holds: mm_quota_holds is missing (run migration 20261211001); jobs cut off by a restart are not refunded")
		return
	}
	sweepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	res, err := services.SweepInterruptedJobs(sweepCtx, store)
	cancel()
	if err != nil {
		// Whatever was not swept stays in the table for the next start.
		log.Error("quota holds: restart sweep failed", "error", err.Error(),
			"jobs_failed", res.Jobs, "jobs_refunded", res.RefundedJobs, "units_refunded", res.RefundedUnits)
	} else {
		log.Info("quota holds: restart sweep", "jobs_failed", res.Jobs,
			"jobs_refunded", res.RefundedJobs, "units_refunded", res.RefundedUnits, "completed_released", res.Released)
	}
	jm.SetQuotaHoldStore(store)
}
