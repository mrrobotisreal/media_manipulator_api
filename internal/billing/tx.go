package billing

import (
	"context"
	"errors"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
)

// AA16 transaction seam (docs/admin-app/design/API_OUTBOX_AND_METRICS.md §2,
// RUNBOOK §4.22). One webhook's database effects (mirror columns, currency,
// customer link, tier + its audit row, invoice attribution, the
// mm_billing_events processed mark) and its notify outbox rows commit or roll
// back together. Stripe is never called inside a transaction: the processor
// fetches first (fetch), then opens the transaction (applyTx).

// TxStore is every billing write, bound to one database transaction.
type TxStore interface {
	// LockUser re-reads the account inside the transaction with a row lock
	// (SELECT ... FOR UPDATE), so two webhooks for one account serialise and
	// each derives its lifecycle transition from the state the other left.
	// (nil, nil) when the row no longer exists.
	LockUser(ctx context.Context, userID string) (*models.User, error)
	SetStripeCustomer(ctx context.Context, userID, customerID string) (string, error)
	UpdateSubscriptionState(ctx context.Context, userID, subscriptionID, status, interval string, cancelAtPeriodEnd bool) error
	SetBillingCurrency(ctx context.Context, userID, currency string) error
	SetUserTier(ctx context.Context, firebaseUID, tier, source, grantedBy, reason string, expiresAt *time.Time) (*models.User, error)
	AttributeBillingEvent(ctx context.Context, eventID, userID, subscriptionID string) error
	MarkBillingEvent(ctx context.Context, eventID string, processed bool, note string) error
	// InsertOutbox writes one mm_notify_outbox row in this transaction.
	InsertOutbox(ctx context.Context, ev notifyoutbox.Event) error
	// BillingTotals counts active subscribers as this transaction sees them.
	BillingTotals(ctx context.Context) (Totals, error)
}

// SubscriberGroup is one (plan, interval, currency) bucket of active
// subscribers (subscription_status active, trialing or past_due).
type SubscriberGroup struct {
	Plan     string // premium | pro (from mm_users.tier; anything else reads premium)
	Interval string // monthly | yearly
	Currency string // usd | eur (billing_currency; NULL reads usd)
	Count    int64
}

// Totals is what BillingTotals returns.
type Totals struct {
	Groups []SubscriberGroup
}

// ActiveSubscribers is the sum of the groups.
func (t Totals) ActiveSubscribers() int64 {
	var n int64
	for _, g := range t.Groups {
		n += g.Count
	}
	return n
}

// MRR is the API's monthly recurring revenue in cents, USD and EUR kept apart
// and never summed (RECAPS §3). mm_users stores no price, so each active
// subscriber counts at the configured display price of its plan and interval
// (BILLING_PRICE_*_USD; MM69 sells identical numerals in EUR), yearly / 12 in
// integer cents. A retention-offer price or a coupon is not visible here, so
// this can differ slightly from the analytics billing ledger
// (internal/rollup/billing.go in analytics), which is built from events.
func (t Totals) MRR(prices config.DisplayPrices) (usdCents, eurCents int64) {
	for _, g := range t.Groups {
		monthly := int64(prices.For(g.Plan, g.Interval)) * 100
		if g.Interval == IntervalYearly {
			monthly /= 12
		}
		if g.Currency == CurrencyEUR {
			eurCents += monthly * g.Count
		} else {
			usdCents += monthly * g.Count
		}
	}
	return usdCents, eurCents
}

// classedError carries the closed error_class of billing_webhook_failed
// (notifyoutbox.ErrorClass*). Its text is the wrapped error's, unchanged, so
// the note stored on mm_billing_events reads exactly as before AA16.
type classedError struct {
	class string
	err   error
}

func (e *classedError) Error() string { return e.err.Error() }
func (e *classedError) Unwrap() error { return e.err }

func classed(class string, err error) error {
	if err == nil {
		return nil
	}
	var ce *classedError
	if errors.As(err, &ce) {
		return err
	}
	return &classedError{class: class, err: err}
}

// ErrorClass reduces a processing error to the closed set: stripe_fetch,
// user_resolve, db_write, tier_write, other. Never the raw text.
func ErrorClass(err error) string {
	var ce *classedError
	if errors.As(err, &ce) {
		return ce.class
	}
	return notifyoutbox.ErrorClassOther
}
