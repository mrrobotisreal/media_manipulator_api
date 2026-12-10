package retention

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// fakePurgeDB holds counts per rule and applies the cutoff semantics so the
// tests exercise batching, dry run and the legal-hold carve-out.
type fakePurgeDB struct {
	rows     map[string]int64
	holds    int64 // legal-hold incidents that must survive
	cutoffs  map[string]time.Time
	batches  map[string]int
	unparked int64
	failRule string
	dryCalls int
}

func (f *fakePurgeDB) PurgeBatch(_ context.Context, rule string, cutoff time.Time, limit int, dry bool) (int64, error) {
	if rule == f.failRule {
		return 0, errors.New("boom")
	}
	if f.cutoffs == nil {
		f.cutoffs, f.batches = map[string]time.Time{}, map[string]int{}
	}
	f.cutoffs[rule] = cutoff
	if dry {
		f.dryCalls++
		return f.rows[rule], nil
	}
	f.batches[rule]++
	n := f.rows[rule]
	if n > int64(limit) {
		n = int64(limit)
	}
	f.rows[rule] -= n
	return n, nil
}

func (f *fakePurgeDB) UnparkMetadataReports(context.Context, time.Time) (int64, error) {
	return f.unparked, nil
}

func TestPurgerAppliesEachRuleWithItsOwnCutoff(t *testing.T) {
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	f := &fakePurgeDB{rows: map[string]int64{
		telemetry.PurgeUsageCounters: 3, telemetry.PurgeSafetyIncident: 2, telemetry.PurgeAPIRequestIPs: 4,
		telemetry.PurgeRateLimitIPs: 5, telemetry.PurgeCleanupRuns: 6, telemetry.PurgeLedgerDeleted: 7}}
	p := NewPurger(f, nil)
	p.SetClock(func() time.Time { return now })
	got := p.Run(t.Context(), false)

	want := map[string]int64{telemetry.PurgeUsageCounters: 3, telemetry.PurgeSafetyIncident: 2, telemetry.PurgeAPIRequestIPs: 4,
		telemetry.PurgeRateLimitIPs: 5, telemetry.PurgeCleanupRuns: 6, telemetry.PurgeLedgerDeleted: 7}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s purged %d, want %d", k, got[k], v)
		}
	}
	checks := map[string]time.Time{
		telemetry.PurgeUsageCounters:  now.AddDate(0, 0, -400),
		telemetry.PurgeSafetyIncident: now,
		telemetry.PurgeAPIRequestIPs:  now.AddDate(0, 0, -90),
		telemetry.PurgeRateLimitIPs:   now.AddDate(0, 0, -90),
		telemetry.PurgeCleanupRuns:    now.AddDate(0, 0, -180),
		telemetry.PurgeLedgerDeleted:  now.AddDate(0, 0, -30),
	}
	for rule, c := range checks {
		if !f.cutoffs[rule].Equal(c) {
			t.Errorf("%s cutoff = %v, want %v", rule, f.cutoffs[rule], c)
		}
	}
}

func TestPurgerBatchesAt5000(t *testing.T) {
	f := &fakePurgeDB{rows: map[string]int64{telemetry.PurgeAPIRequestIPs: 12001}}
	got := NewPurger(f, nil).Run(t.Context(), false)
	if got[telemetry.PurgeAPIRequestIPs] != 12001 || f.batches[telemetry.PurgeAPIRequestIPs] != 3 {
		t.Errorf("12001 rows should take 3 batches of <=5000: purged %d in %d", got[telemetry.PurgeAPIRequestIPs], f.batches[telemetry.PurgeAPIRequestIPs])
	}
}

func TestPurgerDryRunCountsAndChangesNothing(t *testing.T) {
	f := &fakePurgeDB{rows: map[string]int64{telemetry.PurgeUsageCounters: 9, telemetry.PurgeSafetyIncident: 1}, unparked: 4}
	got := NewPurger(f, nil).Run(t.Context(), true)
	if got[telemetry.PurgeUsageCounters] != 9 || f.rows[telemetry.PurgeUsageCounters] != 9 {
		t.Errorf("dry run must report and not change: %v rows=%v", got, f.rows)
	}
	if _, ok := got["metadata_unparked"]; ok {
		t.Error("dry run must not un-park metadata reports")
	}
	if len(f.batches) != 0 {
		t.Error("dry run must not call the mutating path")
	}
}

func TestPurgerOneFailingRuleDoesNotStopTheOthers(t *testing.T) {
	f := &fakePurgeDB{rows: map[string]int64{telemetry.PurgeUsageCounters: 1, telemetry.PurgeCleanupRuns: 2}, failRule: telemetry.PurgeUsageCounters}
	got := NewPurger(f, nil).Run(t.Context(), false)
	if got[telemetry.PurgeCleanupRuns] != 2 || got[telemetry.PurgeUsageCounters] != 0 {
		t.Errorf("got %v", got)
	}
}

func TestPurgerNilStoreIsANoOp(t *testing.T) {
	if got := NewPurger(nil, nil).Run(t.Context(), false); len(got) != 0 {
		t.Errorf("got %v", got)
	}
	var p *Purger
	if got := p.Run(t.Context(), false); len(got) != 0 {
		t.Errorf("nil purger: %v", got)
	}
}

func TestPurgerReportsUnparkedMetadata(t *testing.T) {
	f := &fakePurgeDB{rows: map[string]int64{}, unparked: 3}
	if got := NewPurger(f, nil).Run(t.Context(), false); got["metadata_unparked"] != 3 {
		t.Errorf("got %v", got)
	}
}

func TestAccountTombstonesPurgedAfterThirtyDays(t *testing.T) {
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	got := Cutoff(telemetry.PurgeAccountDeletes, now)
	if want := now.AddDate(0, 0, -30); !got.Equal(want) {
		t.Errorf("cutoff %v want %v", got, want)
	}
	found := false
	for _, r := range telemetry.PurgeRuleNames() {
		if r == telemetry.PurgeAccountDeletes {
			found = true
		}
	}
	if !found {
		t.Error("the purger must run the account_deletions rule")
	}
}

// MM124: the burst_runs ledger is swept after 400 days, terminated rows only.
func TestBurstRunsPurgeRule(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	if got, want := Cutoff(telemetry.PurgeBurstRuns, now), now.AddDate(0, 0, -400); !got.Equal(want) {
		t.Errorf("cutoff %v want %v", got, want)
	}
	f := &fakePurgeDB{rows: map[string]int64{telemetry.PurgeBurstRuns: 9}}
	p := NewPurger(f, nil)
	p.SetClock(func() time.Time { return now })
	if got := p.Run(t.Context(), false); got[telemetry.PurgeBurstRuns] != 9 {
		t.Errorf("burst_runs purged %d, want 9", got[telemetry.PurgeBurstRuns])
	}
}

// AA16: delivered notify outbox rows are swept after 30 days.
func TestPurgeRuleNotifyOutbox(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	if got, want := Cutoff(telemetry.PurgeNotifyOutbox, now), now.AddDate(0, 0, -30); !got.Equal(want) {
		t.Errorf("cutoff %v want %v", got, want)
	}
	f := &fakePurgeDB{rows: map[string]int64{telemetry.PurgeNotifyOutbox: 4}}
	p := NewPurger(f, nil)
	p.SetClock(func() time.Time { return now })
	if got := p.Run(t.Context(), false); got[telemetry.PurgeNotifyOutbox] != 4 {
		t.Errorf("notify_outbox purged %d, want 4", got[telemetry.PurgeNotifyOutbox])
	}
}

// MM164: the tool feedback text cutoff is two years.
func TestCutoffToolFeedbackText(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if got, want := Cutoff(telemetry.PurgeToolFeedbackText, now), now.AddDate(-2, 0, 0); !got.Equal(want) {
		t.Errorf("cutoff = %v, want %v", got, want)
	}
}

// MM208 decision 8: the connector's call record goes after 30 days, as do
// grants that can no longer be used; expired tokens and abandoned sign-ins a
// day after they expire.
func TestConnectorPurgeRules(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for rule, want := range map[string]time.Time{
		telemetry.PurgeConnectorCalls:    now.AddDate(0, 0, -30),
		telemetry.PurgeConnectorGrants:   now.AddDate(0, 0, -30),
		telemetry.PurgeConnectorTokens:   now.AddDate(0, 0, -1),
		telemetry.PurgeConnectorSessions: now.AddDate(0, 0, -1),
	} {
		if got := Cutoff(rule, now); !got.Equal(want) {
			t.Errorf("%s cutoff %v want %v", rule, got, want)
		}
	}
	f := &fakePurgeDB{rows: map[string]int64{telemetry.PurgeConnectorCalls: 7}}
	p := NewPurger(f, nil)
	p.SetClock(func() time.Time { return now })
	if got := p.Run(t.Context(), false); got[telemetry.PurgeConnectorCalls] != 7 {
		t.Errorf("connector_calls purged %d, want 7", got[telemetry.PurgeConnectorCalls])
	}
}

// MM180: the sweeper deletes unconfirmed waitlist rows 7 days after their last
// confirmation email, and every row after 24 months.
func TestPurgeRulesAppWaitlist(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if got, want := Cutoff(telemetry.PurgeAppWaitlistUnconfirmed, now), now.AddDate(0, 0, -7); !got.Equal(want) {
		t.Errorf("unconfirmed cutoff %v want %v", got, want)
	}
	if got, want := Cutoff(telemetry.PurgeAppWaitlistExpired, now), now.AddDate(-2, 0, 0); !got.Equal(want) {
		t.Errorf("expired cutoff %v want %v", got, want)
	}
	f := &fakePurgeDB{rows: map[string]int64{telemetry.PurgeAppWaitlistUnconfirmed: 3, telemetry.PurgeAppWaitlistExpired: 2}}
	p := NewPurger(f, nil)
	p.SetClock(func() time.Time { return now })
	got := p.Run(t.Context(), false)
	if got[telemetry.PurgeAppWaitlistUnconfirmed] != 3 || got[telemetry.PurgeAppWaitlistExpired] != 2 {
		t.Errorf("waitlist purged %v", got)
	}
}
