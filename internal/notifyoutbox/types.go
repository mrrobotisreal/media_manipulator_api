// Package notifyoutbox is the API's durable notify outbox (AA16, ADR AA-0008,
// docs/admin-app/design/API_OUTBOX_AND_METRICS.md §2). A row in
// mm_notify_outbox is written in the same transaction as the business change
// it describes (billing), under a savepoint of it (account sync), or right
// after it (contact form), and the Dispatcher delivers it at-least-once to the
// analytics monitor (POST {NOTIFY_ANALYTICS_URL}/v1/monitor/events), which
// dedupes on the row id. Rows are never dropped.
//
// Payload hygiene is binding (ADR AA-0013): no email, name, user id, Stripe
// id, message body or payment detail ever goes into a payload. Every payload
// type is a struct below so the field list is closed and testable.
//
// The existing fire-and-forget emitter (internal/analyticsemit) is unrelated
// and unchanged: it feeds charts, this feeds notifications.
package notifyoutbox

import (
	"sync/atomic"
	"time"
)

// Event types (mm_notify_outbox.type; the migration's CHECK lists the same set).
const (
	TypeSignup                = "signup"
	TypeSubscriptionCreated   = "subscription_created"
	TypePlanChanged           = "plan_changed"
	TypeSubscriptionCancelled = "subscription_cancelled"
	TypePaymentFailed         = "payment_failed"
	TypeBillingWebhookFailed  = "billing_webhook_failed"
	TypeContactSubmitted      = "contact_submitted"
	// TypeReviewSubmitted (MM149) is a review created through PUT
	// /api/reviews/me (never an edit); the analytics monitor mirrors it (MM150).
	TypeReviewSubmitted = "review_submitted"
	// TypeToolFeedbackReceived (MM164) is a tool feedback record with text or a
	// failure report (docs/design/TOOL_FEEDBACK.md §5); the analytics monitor
	// mirrors it (MM165). A quiet thumbs up never writes one.
	TypeToolFeedbackReceived = "tool_feedback_received"
)

// Types is the closed set of event types.
var Types = []string{
	TypeSignup, TypeSubscriptionCreated, TypePlanChanged, TypeSubscriptionCancelled,
	TypePaymentFailed, TypeBillingWebhookFailed, TypeContactSubmitted, TypeReviewSubmitted,
	TypeToolFeedbackReceived,
}

// IsType reports whether t is one of Types.
func IsType(t string) bool {
	for _, k := range Types {
		if k == t {
			return true
		}
	}
	return false
}

// Event is one outbox row as written. ID empty = a fresh uuid.New() at insert.
// Payload is one of the *Payload structs below (marshalled to jsonb).
type Event struct {
	ID         string
	Type       string
	OccurredAt time.Time
	// TestMode is !livemode for billing types (Stripe test-mode traffic is
	// labelled, never excluded; ADR AA-0008); always false otherwise.
	TestMode bool
	Payload  any
}

// Plan / interval / direction / effective vocabularies used in payloads.
const (
	DirectionUp        = "up"
	DirectionDown      = "down"
	EffectiveNow       = "now"
	EffectivePeriodEnd = "period_end"
)

// Error classes of billing_webhook_failed.error_class (closed set, never the
// raw error text).
const (
	ErrorClassStripeFetch = "stripe_fetch"
	ErrorClassUserResolve = "user_resolve"
	ErrorClassDBWrite     = "db_write"
	ErrorClassTierWrite   = "tier_write"
	ErrorClassOther       = "other"
)

// SignupPayload: account sync created the mm_users row.
type SignupPayload struct {
	Tier string `json:"tier"`
	// Method is email|google|apple|other, "unknown" when the client sent none.
	Method string `json:"method"`
	// Platform is web|android|ios (from the consumer app's User-Agent).
	Platform string `json:"platform"`
	// Country is ISO 3166-1 alpha-2, "" when unknown.
	Country    string `json:"country"`
	TotalUsers int64  `json:"total_users"`
}

// SubscriptionCreatedPayload: a new paid subscription was adopted.
type SubscriptionCreatedPayload struct {
	Plan     string `json:"plan"`
	Interval string `json:"interval"`
	// AmountCents / Currency are the price's unit amount (0 / "" when Stripe
	// carried none). Not a payment detail: it is the list price paid.
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency"`
	// Country is the Stripe Customer's address country (ISO-2), "" when unknown.
	Country           string `json:"country"`
	ActiveSubscribers int64  `json:"active_subscribers"`
	// MRR in cents, USD and EUR reported separately and never summed.
	MRRCentsUSD int64 `json:"mrr_cents_usd"`
	MRRCentsEUR int64 `json:"mrr_cents_eur"`
}

// PlanChangedPayload: premium <-> pro, now or scheduled for the period end.
type PlanChangedPayload struct {
	FromPlan  string `json:"from_plan"`
	ToPlan    string `json:"to_plan"`
	Interval  string `json:"interval"`
	Direction string `json:"direction"`
	Effective string `json:"effective"`
}

// SubscriptionCancelledPayload: cancellation scheduled (at_period_end true) or
// the subscription ended (false).
type SubscriptionCancelledPayload struct {
	Plan              string `json:"plan"`
	Interval          string `json:"interval"`
	AtPeriodEnd       bool   `json:"at_period_end"`
	ActiveSubscribers int64  `json:"active_subscribers"`
}

// PaymentFailedPayload: a renewal payment failed.
type PaymentFailedPayload struct {
	Plan     string `json:"plan"`
	Interval string `json:"interval"`
	// Attempt is the invoice's attempt_count (1 when Stripe carried none).
	Attempt int `json:"attempt"`
	// GraceEndsAt is RFC 3339 UTC: now + BILLING_GRACE_DAYS.
	GraceEndsAt string `json:"grace_ends_at"`
}

// BillingWebhookFailedPayload: processing a Stripe webhook returned an error.
type BillingWebhookFailedPayload struct {
	// StripeEventType is a handled event type, else "other".
	StripeEventType string `json:"stripe_event_type"`
	ErrorClass      string `json:"error_class"`
}

// ContactSubmittedPayload: the contact form was sent (topic + reference only;
// the message stays in the support inbox).
type ContactSubmittedPayload struct {
	Topic     string `json:"topic"`
	Reference string `json:"reference"`
}

// ReviewSubmittedPayload: a review was created (MM149, design REVIEWS.md §6).
// No review text, no display name, no user or job id: the facts the monitor
// needs to say "New review (★4) waiting" and nothing more.
type ReviewSubmittedPayload struct {
	Rating        int    `json:"rating"`
	HasText       bool   `json:"has_text"`
	ConsentPublic bool   `json:"consent_public"`
	Locale        string `json:"locale"`
	// Tool is the tool id the review is about; "" = the whole site.
	Tool string `json:"tool"`
	// Tier is the author's plan at submit (free|premium|pro).
	Tier string `json:"tier"`
}

// ToolFeedbackReceivedPayload: a tool feedback record arrived with text or as
// a failure report (MM164, design TOOL_FEEDBACK.md §5). Exactly these six
// fields: no text, no reasons, no job, user or session id, no email.
type ToolFeedbackReceivedPayload struct {
	// Kind is result|general.
	Kind string `json:"kind"`
	// Verdict is up|down|failed for a result record; for a general record it
	// carries the general kind (idea|problem|other), which the MM165 monitor
	// reads for its "Feedback: Idea" title (the payload has no separate field).
	Verdict string `json:"verdict"`
	// Tool is the job's tool id (copied from the job row), "" for a general
	// record or a job whose row named none.
	Tool string `json:"tool"`
	// ReasonsCount is how many reason chips were picked (never which).
	ReasonsCount int  `json:"reasons_count"`
	HasText      bool `json:"has_text"`
	// Tier is anonymous|free|premium|pro (operator is stored as pro).
	Tier string `json:"tier"`
}

// Metrics is the slice of *metrics.Registry the outbox reports to.
type Metrics interface {
	NotifyOutboxWriteFailed(eventType string)
	NotifyOutboxDelivered(outcome string, n int)
	WorkerSucceeded(worker string)
	SetWorkerInterval(worker string, interval time.Duration)
}

// Delivery outcomes of mm_notify_outbox_deliveries_total{outcome}.
const (
	OutcomeDelivered = "delivered"
	OutcomeRetry     = "retry"
)

// WorkerLabel is the mm_worker_* label of the dispatcher (metrics.WorkerNotifyOutbox).
const WorkerLabel = "notify_outbox"

type metricsBox struct{ m Metrics }

var globalMetrics atomic.Pointer[metricsBox]

// SetMetrics attaches the registry every writer reports insert failures to
// (cmd/api wiring). Nil detaches.
func SetMetrics(m Metrics) {
	if m == nil {
		globalMetrics.Store(nil)
		return
	}
	globalMetrics.Store(&metricsBox{m})
}

func currentMetrics() Metrics {
	if b := globalMetrics.Load(); b != nil {
		return b.m
	}
	return nil
}

// RecordWriteFailure counts one failed outbox insert
// (mm_notify_outbox_write_failures_total{type}). Unknown types count as "other".
func RecordWriteFailure(eventType string) {
	if !IsType(eventType) {
		eventType = "other"
	}
	if m := currentMetrics(); m != nil {
		m.NotifyOutboxWriteFailed(eventType)
	}
}
