package reviews

import (
	"fmt"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
)

var (
	t0       = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	defaults = Thresholds{MinAccountAge: 48 * time.Hour, MinCompleted: 3, MinDistinctDays: 2, FailCooldown: time.Hour, LifetimeMax: 3}
)

func ptr(t time.Time) *time.Time { return &t }

func qualified() Input {
	return Input{
		EmailVerified:    true,
		AccountCreatedAt: t0.Add(-72 * time.Hour),
		Qual:             Qualification{CompletedJobs: 3, DistinctDays: 2},
		Now:              t0,
	}
}

func TestThresholdsFromConfigDefaults(t *testing.T) {
	cfg := config.Load()
	if got := ThresholdsFrom(cfg.Reviews); got != defaults {
		t.Fatalf("defaults = %+v, want %+v (design §3.1)", got, defaults)
	}
	if cfg.Reviews.Enabled {
		t.Error("REVIEWS_ENABLED must default to off")
	}
	if cfg.Reviews.MarqueeMin != 8 {
		t.Errorf("marquee min = %d", cfg.Reviews.MarqueeMin)
	}
}

func TestThresholdsFromEnv(t *testing.T) {
	t.Setenv("REVIEW_MIN_ACCOUNT_AGE_HOURS", "0")
	t.Setenv("REVIEW_MIN_COMPLETED_JOBS", "5")
	t.Setenv("REVIEW_MIN_DISTINCT_DAYS", "-4") // negative falls back to the default
	t.Setenv("REVIEW_FAIL_COOLDOWN_MIN", "15")
	t.Setenv("REVIEW_PROMPT_LIFETIME_MAX", "2")
	got := ThresholdsFrom(config.Load().Reviews)
	want := Thresholds{MinAccountAge: 0, MinCompleted: 5, MinDistinctDays: 2, FailCooldown: 15 * time.Minute, LifetimeMax: 2}
	if got != want {
		t.Fatalf("env = %+v, want %+v", got, want)
	}
}

// Every branch of design §3.1, in Decide's order.
func TestDecideEveryBranch(t *testing.T) {
	noAgeNoFail := Thresholds{MinCompleted: 3, MinDistinctDays: 2, LifetimeMax: 3}
	capOne := Thresholds{MinCompleted: 3, MinDistinctDays: 2, LifetimeMax: 1}
	capZero := Thresholds{LifetimeMax: 0}
	cases := []struct {
		name   string
		mut    func(*Input)
		th     *Thresholds
		reason string
		next   *time.Time
	}{
		{"qualified", func(*Input) {}, nil, ReasonOK, nil},
		{"unverified wins over everything", func(in *Input) { in.EmailVerified = false; in.HasReview = true }, nil, ReasonUnverified, nil},
		{"live review", func(in *Input) { in.HasReview = true }, nil, ReasonHasReview, nil},
		{"submitted before (review since deleted)", func(in *Input) { in.State.LastAction = ActionSubmitted }, nil, ReasonHasReview, nil},
		{"opted out", func(in *Input) { in.State.OptedOut = true }, nil, ReasonOptedOut, nil},
		{"capped at 3 shows", func(in *Input) { in.State.Shows = 3 }, nil, ReasonCapped, nil},
		{"two shows is not capped", func(in *Input) { in.State.Shows = 2 }, nil, ReasonOK, nil},
		{"cap from env 1", func(in *Input) { in.State.Shows = 1 }, &capOne, ReasonCapped, nil},
		{"cap 0 means 1", func(in *Input) { in.State.Shows = 1 }, &capZero, ReasonCapped, nil},
		{"account too young", func(in *Input) { in.AccountCreatedAt = t0.Add(-47 * time.Hour) }, nil, ReasonNotQualified, nil},
		{"account exactly 48 h", func(in *Input) { in.AccountCreatedAt = t0.Add(-48 * time.Hour) }, nil, ReasonOK, nil},
		{"age rule off", func(in *Input) { in.AccountCreatedAt = t0 }, &noAgeNoFail, ReasonOK, nil},
		{"too few jobs", func(in *Input) { in.Qual.CompletedJobs = 2 }, nil, ReasonNotQualified, nil},
		{"one day, free", func(in *Input) { in.Qual.DistinctDays = 1 }, nil, ReasonNotQualified, nil},
		{"one day, paid waives", func(in *Input) { in.Qual.DistinctDays = 1; in.PaidTier = true }, nil, ReasonOK, nil},
		{"paid still needs jobs", func(in *Input) { in.Qual.CompletedJobs = 1; in.PaidTier = true }, nil, ReasonNotQualified, nil},
		{"failure 59 min ago", func(in *Input) { in.Qual.LastFailureAt = ptr(t0.Add(-59 * time.Minute)) }, nil, ReasonCooldown, ptr(t0.Add(time.Minute))},
		{"failure 60 min ago", func(in *Input) { in.Qual.LastFailureAt = ptr(t0.Add(-60 * time.Minute)) }, nil, ReasonOK, nil},
		{"failure rule off", func(in *Input) { in.Qual.LastFailureAt = ptr(t0) }, &noAgeNoFail, ReasonOK, nil},
		{"ladder cooldown", func(in *Input) { in.State.NextEligibleAt = ptr(t0.Add(time.Hour)) }, nil, ReasonCooldown, ptr(t0.Add(time.Hour))},
		{"ladder cooldown elapsed", func(in *Input) { in.State.NextEligibleAt = ptr(t0) }, nil, ReasonOK, nil},
		{"opted out beats not qualified", func(in *Input) { in.State.OptedOut = true; in.Qual.CompletedJobs = 0 }, nil, ReasonOptedOut, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := qualified()
			tc.mut(&in)
			th := defaults
			if tc.th != nil {
				th = *tc.th
			}
			d := Decide(in, th)
			if d.Reason != tc.reason || d.Eligible != (tc.reason == ReasonOK) {
				t.Fatalf("Decide = %+v, want reason %s", d, tc.reason)
			}
			if !sameTime(tc.next, d.NextEligibleAt) {
				t.Errorf("next = %v, want %v", d.NextEligibleAt, tc.next)
			}
		})
	}
}

// Every ladder transition of design §3.3, plus the 12 h idempotent shown.
func TestApplyLadder(t *testing.T) {
	day := 24 * time.Hour
	cases := []struct {
		name    string
		start   PromptState
		action  string
		surface string
		changed bool
		want    PromptState
	}{
		{"first shown: +14 d ignored", PromptState{}, ActionShown, SurfaceResult, true,
			PromptState{Shows: 1, LastShownAt: ptr(t0), LastAction: ActionShown, NextEligibleAt: ptr(t0.Add(14 * day))}},
		{"shown again within 12 h is a no-op", PromptState{Shows: 1, LastShownAt: ptr(t0.Add(-11 * time.Hour)), LastAction: ActionShown}, ActionShown, SurfaceResult, false,
			PromptState{Shows: 1, LastShownAt: ptr(t0.Add(-11 * time.Hour)), LastAction: ActionShown}},
		{"shown after 12 h counts", PromptState{Shows: 1, LastShownAt: ptr(t0.Add(-12 * time.Hour))}, ActionShown, SurfaceStudioExport, true,
			PromptState{Shows: 2, LastShownAt: ptr(t0), LastAction: ActionShown, NextEligibleAt: ptr(t0.Add(14 * day))}},
		{"not now after the show: +30 d, same show", PromptState{Shows: 1, LastShownAt: ptr(t0.Add(-time.Minute))}, ActionNotNow, SurfaceResult, true,
			PromptState{Shows: 1, LastShownAt: ptr(t0.Add(-time.Minute)), LastAction: ActionNotNow, NextEligibleAt: ptr(t0.Add(30 * day))}},
		{"not now without a show counts one", PromptState{}, ActionNotNow, SurfaceResult, true,
			PromptState{Shows: 1, LastShownAt: ptr(t0), LastAction: ActionNotNow, NextEligibleAt: ptr(t0.Add(30 * day))}},
		{"abandoned: +30 d", PromptState{Shows: 2, LastShownAt: ptr(t0.Add(-time.Minute))}, ActionAbandoned, SurfacePhotoExport, true,
			PromptState{Shows: 2, LastShownAt: ptr(t0.Add(-time.Minute)), LastAction: ActionAbandoned, NextEligibleAt: ptr(t0.Add(30 * day))}},
		{"never: opted out", PromptState{Shows: 1}, ActionNever, SurfaceResult, true,
			PromptState{Shows: 1, LastAction: ActionNever, OptedOut: true}},
		{"never from the account page is honoured", PromptState{}, ActionNever, SurfaceAccount, true,
			PromptState{LastAction: ActionNever, OptedOut: true}},
		{"submitted is final", PromptState{Shows: 1}, ActionSubmitted, SurfaceResult, true,
			PromptState{Shows: 1, LastAction: ActionSubmitted}},
		{"passive shown never counts", PromptState{}, ActionShown, SurfaceAccount, false, PromptState{}},
		{"passive abandoned never moves the cooldown", PromptState{Shows: 1}, ActionAbandoned, SurfaceLink, false, PromptState{Shows: 1}},
		{"unknown action", PromptState{}, "bogus", SurfaceResult, false, PromptState{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := Apply(tc.start, tc.action, tc.surface, t0)
			if changed != tc.changed {
				t.Errorf("changed = %v, want %v", changed, tc.changed)
			}
			if !sameState(got, tc.want) {
				t.Errorf("state = %s, want %s", dump(got), dump(tc.want))
			}
		})
	}
}

// The third show with no submit reaches the cap: never asked again.
func TestThirdShowCaps(t *testing.T) {
	s := PromptState{}
	now := t0
	for i := 0; i < 3; i++ {
		var ok bool
		if s, ok = Apply(s, ActionShown, SurfaceResult, now); !ok {
			t.Fatalf("show %d not recorded", i+1)
		}
		now = now.Add(15 * 24 * time.Hour)
	}
	in := qualified()
	in.State, in.Now = s, now
	if d := Decide(in, defaults); d.Reason != ReasonCapped {
		t.Fatalf("after 3 shows: %+v", d)
	}
}

func sameTime(a, b *time.Time) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && a.Equal(*b))
}

func sameState(a, b PromptState) bool {
	return a.Shows == b.Shows && a.LastAction == b.LastAction && a.OptedOut == b.OptedOut &&
		sameTime(a.LastShownAt, b.LastShownAt) && sameTime(a.NextEligibleAt, b.NextEligibleAt)
}

func dump(s PromptState) string {
	f := func(t *time.Time) string {
		if t == nil {
			return "nil"
		}
		return t.Format(time.RFC3339)
	}
	return fmt.Sprintf("shows=%d last=%s opted=%v shown=%s next=%s", s.Shows, s.LastAction, s.OptedOut, f(s.LastShownAt), f(s.NextEligibleAt))
}

func TestClientActionsAndSurfaces(t *testing.T) {
	for _, a := range []string{ActionShown, ActionNotNow, ActionNever, ActionAbandoned} {
		if !IsClientAction(a) {
			t.Errorf("%s should be a client action", a)
		}
	}
	if IsClientAction(ActionSubmitted) || IsClientAction("") {
		t.Error("submitted is server-only")
	}
	for _, s := range []string{"result", "studio_export", "photo_export", "vector_export", "account", "link"} {
		if !IsSurface(s) {
			t.Errorf("%s should be a surface", s)
		}
	}
	if IsSurface("home") || !IsPaidTier("pro") || !IsPaidTier("premium") || IsPaidTier("free") {
		t.Error("surface / tier sets")
	}
}
