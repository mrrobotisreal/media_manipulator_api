package main

import (
	"context"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// AA16 notify outbox wiring (RUNBOOK §4.22). Rows are written from deploy
// (billing, account sync, contact); the dispatcher starts only when
// NOTIFY_OUTBOX_ENABLED is true, a database is configured and
// NOTIFY_MONITOR_KEY is set. With the flag on and no key it logs one ERROR
// and does not start (fail closed): rows keep accumulating, none is dropped.

// startNotifyOutbox attaches the insert-failure counter and, when enabled,
// starts the dispatcher. It returns the dispatcher (nil when not started).
func startNotifyOutbox(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, m *metrics.Registry, log *slog.Logger) *notifyoutbox.Dispatcher {
	if m != nil {
		notifyoutbox.SetMetrics(m)
	}
	d, reason := newNotifyDispatcher(cfg, pool, m, log)
	if d == nil {
		if reason != "" {
			log.Error("notify outbox: dispatcher not started; rows accumulate until it is", "reason", reason)
		}
		return nil
	}
	log.Info("notify outbox: dispatcher started", "url", d.URL, "every", d.Interval.String(), "batch", d.Batch)
	go d.Run(ctx)
	return d
}

// newNotifyDispatcher builds the dispatcher or says why not ("" = disabled
// by flag, which is the default and not an error).
func newNotifyDispatcher(cfg *config.Config, pool *pgxpool.Pool, m *metrics.Registry, log *slog.Logger) (*notifyoutbox.Dispatcher, string) {
	if cfg == nil || !cfg.NotifyOutboxEnabled {
		return nil, ""
	}
	if strings.TrimSpace(cfg.NotifyMonitorKey) == "" {
		return nil, "NOTIFY_OUTBOX_ENABLED=true but NOTIFY_MONITOR_KEY is not set"
	}
	if pool == nil {
		return nil, "no database"
	}
	var om notifyoutbox.Metrics
	if m != nil {
		om = m
	}
	d, err := notifyoutbox.New(notifyoutbox.PgStore{Pool: pool}, cfg.NotifyAnalyticsURL, cfg.NotifyMonitorKey, om, log)
	if err != nil {
		return nil, err.Error()
	}
	return d, ""
}

// notifyOutboxTableReady probes once at boot whether the AA16 migration ran.
func notifyOutboxTableReady(store *telemetry.Store) bool {
	if store == nil || store.Pool == nil {
		return true
	}
	return notifyoutbox.TableExists(context.Background(), store.Pool)
}

// stripeLiveKey reports a live-mode Stripe secret key by its prefix only
// (AA16: synthetic billing events take test_mode from it). The key is never
// logged or stored.
func stripeLiveKey(key string) bool {
	return strings.HasPrefix(strings.TrimSpace(key), "sk_live_") || strings.HasPrefix(strings.TrimSpace(key), "rk_live_")
}
