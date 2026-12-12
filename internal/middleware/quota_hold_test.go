package middleware

import (
	"sync"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// MM237: once a job holds its units in Postgres, a refund goes through the
// hold (one statement deletes it and gives the units back), never also through
// the direct decrement.

func TestHoldDurablyRoutesTheRefundThroughTheHold(t *testing.T) {
	store := &refundStore{}
	charge := &QuotaCharge{SubjectKind: models.UsageSubjectUser, SubjectKey: "u", Metric: models.MetricAIOps, Day: time.Now(), store: store}
	var holds int
	if !charge.HoldDurably(func(string) bool { holds++; return true }) {
		t.Fatal("an unrefunded charge takes the hold")
	}
	if !charge.Refund("job_failed") || charge.Refund("again") {
		t.Fatal("the first refund performs it, the second is a no-op")
	}
	if holds != 1 || store.decs != 0 {
		t.Fatalf("hold refunds = %d, direct decrements = %d; want 1 and 0", holds, store.decs)
	}
	if charge.QuotaHolds() != nil {
		t.Fatal("a refunded unit describes no hold")
	}
}

func TestHoldDurablyRefusedAfterRefund(t *testing.T) {
	store := &refundStore{}
	charge := &QuotaCharge{store: store, Day: time.Now()}
	charge.Refund("cache_hit")
	if charge.HoldDurably(func(string) bool { return true }) {
		t.Fatal("a refunded unit must not be held (the job would refund it twice)")
	}
	if store.decs != 1 {
		t.Fatalf("decs = %d", store.decs)
	}
}

func TestHoldDurablyNilGoesBackToTheDirectRefund(t *testing.T) {
	store := &refundStore{}
	charge := &QuotaCharge{store: store, Day: time.Now()}
	charge.HoldDurably(func(string) bool { t.Fatal("released hold used"); return false })
	charge.HoldDurably(nil)
	if !charge.Refund("late") || store.decs != 1 {
		t.Fatalf("decs = %d", store.decs)
	}
}

// An MM236 long restoration charged 4 AI jobs: one hold of 4 units, and the
// refund through it happens once however many units race to give it back.
func TestQuotaChargesHoldAsOneRowAndRefundOnce(t *testing.T) {
	store := &refundStore{}
	day := time.Date(2026, 12, 11, 23, 0, 0, 0, time.UTC)
	var qs QuotaCharges
	for i := 0; i < 4; i++ {
		qs = append(qs, &QuotaCharge{SubjectKind: models.UsageSubjectUser, SubjectKey: "u", Metric: models.MetricAIOps, Day: day, store: store})
	}
	h := qs.QuotaHolds()
	if len(h) != 1 || h[0].Units != 4 || h[0].Metric != models.MetricAIOps || h[0].SubjectKey != "u" {
		t.Fatalf("holds = %+v, want one row of 4", h)
	}
	var mu sync.Mutex
	given := 0
	refund := func(string) bool {
		mu.Lock()
		defer mu.Unlock()
		if given > 0 {
			return false // the hold row is gone
		}
		given = 4
		return true
	}
	if !qs.HoldDurably(refund) {
		t.Fatal("hold refused")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); qs.Refund("job_failed") }()
	}
	wg.Wait()
	if given != 4 || store.decs != 0 {
		t.Fatalf("given = %d decs = %d", given, store.decs)
	}
}

func TestQuotaChargesHoldRefusedWhenOneUnitWasRefunded(t *testing.T) {
	store := &refundStore{}
	qs := QuotaCharges{{store: store, Day: time.Now()}, {store: store, Day: time.Now()}}
	qs[1].Refund("x")
	if qs.HoldDurably(func(string) bool { return true }) {
		t.Fatal("refused expected")
	}
	// Both units stay on the direct path: the other one still refunds once.
	qs.Refund("job_failed")
	if store.decs != 2 {
		t.Fatalf("decs = %d, want 2", store.decs)
	}
}
