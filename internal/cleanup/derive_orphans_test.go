package cleanup

import (
	"context"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/retention"
)

type fakeDeriveOrphans struct {
	calls []bool // dryRun per call
	n     int64
}

func (f *fakeDeriveOrphans) SweepDeriveOrphans(_ context.Context, dry bool) (int64, error) {
	f.calls = append(f.calls, dry)
	return f.n, nil
}

// MM227: the derive-orphan rule runs with the hourly purges, in the worker's
// dry-run mode, never more than once an hour.
func TestDeriveOrphansRunHourlyWithThePurgesAndHonourDryRun(t *testing.T) {
	d := &fakeDeriveOrphans{n: 3}
	w := NewWorker(&config.Config{RetentionSweepDryRun: true}, nil, nil, quiet(), nil)
	w.Purger = retention.NewPurger(&fakePurger{}, quiet())
	w.DeriveOrphans = d
	clock := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return clock }

	w.tick(context.Background())
	if len(d.calls) != 1 || !d.calls[0] {
		t.Fatalf("first tick: one dry-run pass, got %v", d.calls)
	}
	clock = clock.Add(15 * time.Minute)
	w.tick(context.Background())
	if len(d.calls) != 1 {
		t.Fatal("must not run again within the hour")
	}
	clock = clock.Add(50 * time.Minute)
	w.Cfg.RetentionSweepDryRun = false
	w.tick(context.Background())
	if len(d.calls) != 2 || d.calls[1] {
		t.Fatalf("after an hour it runs for real: %v", d.calls)
	}
	// CLEANUP_DRY_RUN still forces dry run.
	clock = clock.Add(2 * time.Hour)
	w.Cfg.CleanupDryRun = true
	w.tick(context.Background())
	if len(d.calls) != 3 || !d.calls[2] {
		t.Fatalf("CLEANUP_DRY_RUN must keep it in dry run: %v", d.calls)
	}
}
