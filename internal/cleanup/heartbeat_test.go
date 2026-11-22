package cleanup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/retention"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// workerGauge returns the value of a {worker=name} series, and whether it exists.
func workerGauge(t *testing.T, m *metrics.Registry, metric, worker string) (float64, bool) {
	t.Helper()
	fams, err := m.Reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fams {
		if f.GetName() != metric {
			continue
		}
		for _, s := range f.GetMetric() {
			for _, l := range s.GetLabel() {
				if l.GetName() == "worker" && l.GetValue() == worker {
					return s.GetGauge().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

const lastSuccess = "mm_worker_last_success_timestamp_seconds"

type failingClaimDB struct{ oneRowDB }

func (d *failingClaimDB) ClaimDue(context.Context, time.Time, int, time.Duration, int) ([]telemetry.LedgerRow, error) {
	return nil, errors.New("db down")
}

// AA09: cleanup is stamped only after a tick whose run status is ok; retention
// only when the ledger sweep returned no error.
func TestCleanupHeartbeatOnlyOnOK(t *testing.T) {
	m := metrics.New()
	w := NewWorker(&config.Config{RetentionSweepDryRun: true, OutputDir: t.TempDir(), OutputRetention: time.Hour}, nil, m, quiet(), nil)
	w.tick(context.Background())
	if v, ok := workerGauge(t, m, lastSuccess, metrics.WorkerCleanup); !ok || v < float64(time.Now().Add(-time.Minute).Unix()) {
		t.Fatalf("clean tick: cleanup = %v (present %v), want ~now", v, ok)
	}
	if _, ok := workerGauge(t, m, lastSuccess, metrics.WorkerRetention); ok {
		t.Fatal("no sweeper configured: the retention series must be absent")
	}

	// A tick with an error (a root that is a file, not a directory) stamps nothing.
	m2 := metrics.New()
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	w2 := NewWorker(&config.Config{RetentionSweepDryRun: true, TempDir: file, TempRetention: time.Hour}, nil, m2, quiet(), nil)
	w2.tick(context.Background())
	if _, ok := workerGauge(t, m2, lastSuccess, metrics.WorkerCleanup); ok {
		t.Fatal("a tick with an error must not stamp cleanup")
	}
}

func TestRetentionHeartbeatFollowsSweepErr(t *testing.T) {
	outputs := t.TempDir()
	cfg := &config.Config{OutputDir: outputs, OutputRetention: 24 * time.Hour, CleanupAuditMaxPathsPerRun: 10}

	m := metrics.New()
	w := NewWorker(cfg, nil, m, quiet(), nil)
	w.Sweeper = retention.NewSweeper(&oneRowDB{claimed: true}, nil, nil, nil, nil, quiet(), retention.SweepConfig{OutputDir: outputs, MaxAttempts: 10, Budget: time.Minute})
	w.tick(context.Background())
	if _, ok := workerGauge(t, m, lastSuccess, metrics.WorkerRetention); !ok {
		t.Fatal("a sweep with no error stamps retention")
	}

	m2 := metrics.New()
	w2 := NewWorker(cfg, nil, m2, quiet(), nil)
	w2.Sweeper = retention.NewSweeper(&failingClaimDB{}, nil, nil, nil, nil, quiet(), retention.SweepConfig{OutputDir: outputs, MaxAttempts: 10, Budget: time.Minute})
	w2.tick(context.Background())
	if _, ok := workerGauge(t, m2, lastSuccess, metrics.WorkerRetention); ok {
		t.Fatal("a sweep error must not stamp retention")
	}
	if _, ok := workerGauge(t, m2, lastSuccess, metrics.WorkerCleanup); ok {
		t.Fatal("a sweep error makes the tick an error: no cleanup stamp either")
	}
}

func TestCleanupIntervalExported(t *testing.T) {
	m := metrics.New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Run ticks once, then returns on the cancelled context
	w := NewWorker(&config.Config{CleanupEnabled: true, CleanupInterval: 600 * time.Second, RetentionSweepDryRun: true}, nil, m, quiet(), nil)
	w.Sweeper = retention.NewSweeper(&oneRowDB{claimed: true}, nil, nil, nil, nil, quiet(), retention.SweepConfig{MaxAttempts: 10, Budget: time.Minute, DryRun: true})
	w.Run(ctx)
	for _, name := range []string{metrics.WorkerCleanup, metrics.WorkerRetention} {
		if v, ok := workerGauge(t, m, "mm_worker_interval_seconds", name); !ok || v != 600 {
			t.Errorf("interval{%s} = %v (present %v), want 600", name, v, ok)
		}
	}
	// Disabled worker: no series at all.
	m2 := metrics.New()
	NewWorker(&config.Config{CleanupEnabled: false}, nil, m2, quiet(), nil).Run(ctx)
	if _, ok := workerGauge(t, m2, "mm_worker_interval_seconds", metrics.WorkerCleanup); ok {
		t.Fatal("a disabled cleanup worker exports no interval")
	}
}
