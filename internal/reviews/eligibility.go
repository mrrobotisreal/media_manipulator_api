// Package reviews holds the pure rules of MM149 reviews (docs/design/REVIEWS.md
// §3, ADR-0022): who qualifies for the automatic in-app ask, the server-side
// cooldown ladder that caps it at a few prompts per account ever, and the text
// normalisation a submitted review goes through. Nothing here touches a
// database or a request; telemetry/review_store.go and handlers/reviews.go
// feed it plain values, so every branch is table-tested.
package reviews

import (
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
)

// Prompt actions (mm_review_prompt_state.last_action). Submitted is set by
// PUT /api/reviews/me, never by a client prompt event.
const (
	ActionShown     = "shown"
	ActionNotNow    = "not_now"
	ActionNever     = "never"
	ActionAbandoned = "abandoned"
	ActionSubmitted = "submitted"
)

// IsClientAction reports whether a is one POST /api/reviews/prompt-events accepts.
func IsClientAction(a string) bool {
	switch a {
	case ActionShown, ActionNotNow, ActionNever, ActionAbandoned:
		return true
	}
	return false
}

// Surfaces (mm_reviews.source and the prompt-event surface). Account and link
// are the passive entries (design §4.4): they never count toward the cap.
const (
	SurfaceResult       = "result"
	SurfaceStudioExport = "studio_export"
	SurfacePhotoExport  = "photo_export"
	SurfaceVectorExport = "vector_export"
	SurfaceAccount      = "account"
	SurfaceLink         = "link"
)

// IsSurface reports whether s is a known surface.
func IsSurface(s string) bool {
	switch s {
	case SurfaceResult, SurfaceStudioExport, SurfacePhotoExport, SurfaceVectorExport, SurfaceAccount, SurfaceLink:
		return true
	}
	return false
}

// IsPassiveSurface reports whether s is an always-available entry that never
// moves the ladder (design §3.3 last line, §4.4).
func IsPassiveSurface(s string) bool { return s == SurfaceAccount || s == SurfaceLink }

// Reasons of GET /api/reviews/me prompt.reason.
const (
	ReasonOK           = "ok"
	ReasonNotQualified = "not_qualified"
	ReasonCooldown     = "cooldown"
	ReasonOptedOut     = "opted_out"
	ReasonCapped       = "capped"
	ReasonHasReview    = "has_review"
	ReasonUnverified   = "unverified"
)

// Ladder intervals (design §3.3) and the shown idempotency window (§6).
const (
	IgnoredCooldown   = 14 * 24 * time.Hour
	NotNowCooldown    = 30 * 24 * time.Hour
	AbandonedCooldown = 30 * 24 * time.Hour
	ShownDedupWindow  = 12 * time.Hour
)

// Thresholds are the qualification rules (design §3.1). Zero turns the
// account-age, jobs, days and failure rules off; LifetimeMax < 1 means 1.
type Thresholds struct {
	MinAccountAge   time.Duration
	MinCompleted    int
	MinDistinctDays int
	FailCooldown    time.Duration
	LifetimeMax     int
}

// ThresholdsFrom reads the REVIEW_* settings.
func ThresholdsFrom(c config.ReviewsConfig) Thresholds {
	return Thresholds{
		MinAccountAge:   time.Duration(c.MinAccountAgeHours) * time.Hour,
		MinCompleted:    c.MinCompletedJobs,
		MinDistinctDays: c.MinDistinctDays,
		FailCooldown:    time.Duration(c.FailCooldownMin) * time.Minute,
		LifetimeMax:     c.PromptLifetimeMax,
	}
}

func (t Thresholds) lifetimeMax() int {
	if t.LifetimeMax < 1 {
		return 1
	}
	return t.LifetimeMax
}

// Qualification is the user's job history, from one query over
// mm_conversion_jobs by user_id.
type Qualification struct {
	CompletedJobs int
	DistinctDays  int
	// LastFailureAt is the newest failed job's time; nil = none.
	LastFailureAt *time.Time
}

// PromptState is one mm_review_prompt_state row; the zero value is "never asked".
type PromptState struct {
	Shows          int
	LastShownAt    *time.Time
	LastAction     string
	NextEligibleAt *time.Time
	OptedOut       bool
}

// Capped reports whether the lifetime cap is reached.
func (s PromptState) Capped(t Thresholds) bool { return s.Shows >= t.lifetimeMax() }

// Input is everything Decide needs.
type Input struct {
	EmailVerified    bool
	AccountCreatedAt time.Time
	// PaidTier waives the distinct-days rule (premium, pro, operator).
	PaidTier  bool
	HasReview bool
	Qual      Qualification
	State     PromptState
	Now       time.Time
}

// Decision is GET /api/reviews/me prompt.
type Decision struct {
	Eligible bool
	Reason   string
	// NextEligibleAt is set for a cooldown (when the ask may happen again).
	NextEligibleAt *time.Time
}

// IsPaidTier reports whether a resolved tier waives the distinct-days rule.
func IsPaidTier(tier string) bool {
	return tier == "premium" || tier == "pro" || tier == "operator"
}

// Decide applies design §3.1 in a fixed order: unverified, has_review (a live
// review, or any earlier submit: an answer is final), opted_out, capped,
// not_qualified (account age, completed jobs, distinct days), then the
// cooldowns (a recent failed job, then next_eligible_at).
func Decide(in Input, t Thresholds) Decision {
	switch {
	case !in.EmailVerified:
		return Decision{Reason: ReasonUnverified}
	case in.HasReview || in.State.LastAction == ActionSubmitted:
		return Decision{Reason: ReasonHasReview}
	case in.State.OptedOut:
		return Decision{Reason: ReasonOptedOut}
	case in.State.Capped(t):
		return Decision{Reason: ReasonCapped}
	}
	if t.MinAccountAge > 0 && in.Now.Sub(in.AccountCreatedAt) < t.MinAccountAge {
		return Decision{Reason: ReasonNotQualified}
	}
	if in.Qual.CompletedJobs < t.MinCompleted {
		return Decision{Reason: ReasonNotQualified}
	}
	if !in.PaidTier && in.Qual.DistinctDays < t.MinDistinctDays {
		return Decision{Reason: ReasonNotQualified}
	}
	if t.FailCooldown > 0 && in.Qual.LastFailureAt != nil {
		if until := in.Qual.LastFailureAt.Add(t.FailCooldown); in.Now.Before(until) {
			return Decision{Reason: ReasonCooldown, NextEligibleAt: &until}
		}
	}
	if n := in.State.NextEligibleAt; n != nil && in.Now.Before(*n) {
		at := *n
		return Decision{Reason: ReasonCooldown, NextEligibleAt: &at}
	}
	return Decision{Eligible: true, Reason: ReasonOK}
}

// Apply returns the state after one prompt event and whether it changed (an
// unchanged state is not written). The ladder (design §3.3):
//
//   - shown: counts one show and sets the "ignored" cooldown (+14 d). A shown
//     recorded within ShownDedupWindow (12 h) is a no-op, so a refresh or a
//     second tab never burns a show.
//   - not_now: +30 d. abandoned: +30 d. Both count the show that preceded them;
//     when no show was recorded within 12 h (a lost `shown`) they count one, so
//     the cap holds even against a client that skips `shown`.
//   - never: opted_out, for good.
//   - submitted: final (Decide reads it as has_review).
//
// Events from a passive surface (account, link) never count and never move the
// cooldown; only an explicit `never` is honoured there.
func Apply(s PromptState, action, surface string, now time.Time) (PromptState, bool) {
	recentShow := s.LastShownAt != nil && now.Sub(*s.LastShownAt) < ShownDedupWindow
	countShow := func() {
		s.Shows++
		t := now
		s.LastShownAt = &t
	}
	until := func(d time.Duration) *time.Time {
		t := now.Add(d)
		return &t
	}
	switch action {
	case ActionSubmitted:
		s.LastAction = ActionSubmitted
		return s, true
	case ActionNever:
		s.OptedOut = true
		s.LastAction = ActionNever
		return s, true
	}
	if IsPassiveSurface(surface) {
		return s, false
	}
	switch action {
	case ActionShown:
		if recentShow {
			return s, false
		}
		countShow()
		s.LastAction = ActionShown
		s.NextEligibleAt = until(IgnoredCooldown)
		return s, true
	case ActionNotNow, ActionAbandoned:
		if !recentShow {
			countShow()
		}
		s.LastAction = action
		if action == ActionNotNow {
			s.NextEligibleAt = until(NotNowCooldown)
		} else {
			s.NextEligibleAt = until(AbandonedCooldown)
		}
		return s, true
	}
	return s, false
}
