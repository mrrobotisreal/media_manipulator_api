package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
)

type fakeBacklog struct {
	pending int64
	oldest  float64
	err     error
}

func (f *fakeBacklog) NotifyOutboxBacklog(context.Context) (int64, float64, error) {
	return f.pending, f.oldest, f.err
}

var _ outboxBacklogger = pgMonitorQueries{}

// AA16: the outbox metrics exist on the registry, satisfy the outbox's
// consumer interface, and the collector refreshes / freezes the gauges.
func TestOutboxMetricsRegistered(t *testing.T) {
	reg := metrics.New()
	var _ notifyoutbox.Metrics = reg
	reg.SetNotifyOutboxBacklog(3, 42)
	reg.NotifyOutboxDelivered(notifyoutbox.OutcomeDelivered, 2)
	reg.NotifyOutboxDelivered(notifyoutbox.OutcomeRetry, 1)
	reg.NotifyOutboxWriteFailed(notifyoutbox.TypeSignup)
	reg.WorkerSucceeded(metrics.WorkerNotifyOutbox)
	reg.SetWorkerInterval(metrics.WorkerNotifyOutbox, notifyoutbox.DefaultInterval)
	if metrics.WorkerNotifyOutbox != notifyoutbox.WorkerLabel {
		t.Fatal("worker label drifted from AA09's")
	}
	for name, labels := range map[string][]string{
		"mm_notify_outbox_pending":                 nil,
		"mm_notify_outbox_oldest_seconds":          nil,
		"mm_notify_outbox_deliveries_total":        {"outcome", "delivered"},
		"mm_notify_outbox_write_failures_total":    {"type", "signup"},
		"mm_worker_interval_seconds":               {"worker", "notify_outbox"},
		"mm_worker_last_success_timestamp_seconds": {"worker", "notify_outbox"},
	} {
		if _, ok := gauge(t, reg, name, labels...); !ok {
			t.Errorf("%s%v not gathered", name, labels)
		}
	}
	if v, _ := gauge(t, reg, "mm_worker_interval_seconds", "worker", "notify_outbox"); v != 5 {
		t.Errorf("interval = %v, want 5", v)
	}
	var nilReg *metrics.Registry
	nilReg.SetNotifyOutboxBacklog(1, 1)
	nilReg.NotifyOutboxDelivered("delivered", 1)
	nilReg.NotifyOutboxWriteFailed("signup")

	// The collector sets the gauges and freezes them on a query error.
	m := metrics.New()
	c, logs := testCollector(m, collectorNow)
	fb := &fakeBacklog{pending: 4, oldest: 90}
	c.outbox = fb
	c.refresh(context.Background())
	if v, _ := gauge(t, m, "mm_notify_outbox_pending"); v != 4 {
		t.Errorf("pending = %v", v)
	}
	if v, _ := gauge(t, m, "mm_notify_outbox_oldest_seconds"); v != 90 {
		t.Errorf("oldest = %v", v)
	}
	fb.err = errors.New(`relation "mm_notify_outbox" does not exist`)
	c.refresh(context.Background())
	c.refresh(context.Background())
	if v, _ := gauge(t, m, "mm_notify_outbox_pending"); v != 4 {
		t.Errorf("pending = %v, want frozen at 4", v)
	}
	if n := strings.Count(logs.String(), "notify outbox backlog"); n != 1 {
		t.Errorf("warns = %d, want 1 (throttled)", n)
	}
}

func TestNotifyDispatcherWiring(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	// Default: flag off, nothing started, nothing logged at ERROR.
	if d := startNotifyOutbox(context.Background(), &config.Config{}, nil, nil, log); d != nil || strings.Contains(logs.String(), "ERROR") {
		t.Fatalf("default must stay dark: %v %s", d, logs.String())
	}
	// Flag on, no key: one ERROR, no dispatcher (fail closed), key never logged.
	cfg := &config.Config{NotifyOutboxEnabled: true, NotifyAnalyticsURL: "http://127.0.0.1:59998"}
	if d := startNotifyOutbox(context.Background(), cfg, nil, nil, log); d != nil {
		t.Fatal("no key must not start the dispatcher")
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "NOTIFY_MONITOR_KEY is not set") {
		t.Fatalf("logs = %s", logs.String())
	}
	// Key but no database: not started either.
	logs.Reset()
	cfg.NotifyMonitorKey = "secret-value-xyz"
	if d, reason := newNotifyDispatcher(cfg, nil, nil, log); d != nil || reason != "no database" {
		t.Fatalf("no pool: %v %q", d, reason)
	}
	if strings.Contains(logs.String(), "secret-value-xyz") {
		t.Fatal("the key leaked into a log")
	}
}

func TestStripeLiveKeyPrefixOnly(t *testing.T) {
	for key, want := range map[string]bool{"sk_live_abc": true, "rk_live_abc": true, "sk_test_abc": false, "": false, " sk_live_x ": true} {
		if stripeLiveKey(key) != want {
			t.Errorf("stripeLiveKey(%q) != %v", key, want)
		}
	}
}

func TestNotifyOutboxConfigDefaults(t *testing.T) {
	t.Setenv("NOTIFY_OUTBOX_ENABLED", "")
	t.Setenv("NOTIFY_ANALYTICS_URL", "")
	t.Setenv("NOTIFY_MONITOR_KEY", "")
	cfg := config.Load()
	if cfg.NotifyOutboxEnabled || cfg.NotifyAnalyticsURL != "http://127.0.0.1:59998" || cfg.NotifyMonitorKey != "" {
		t.Fatalf("defaults = %v %q keySet=%v", cfg.NotifyOutboxEnabled, cfg.NotifyAnalyticsURL, cfg.NotifyMonitorKey != "")
	}
}
