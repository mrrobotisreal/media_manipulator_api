package telemetry

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrrobotisreal/media_manipulator_api/internal/billing"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
)

// AA16: the billing processor's transaction (billing.Store.WithTx). Every
// write of one webhook plus its notify outbox rows run on ONE pgx.Tx; the
// processor makes no Stripe call while it is open.

const (
	// lockUserQuery re-reads the account with a row lock so two webhooks for
	// one account serialise (billing.TxStore.LockUser). FOR NO KEY UPDATE
	// conflicts with itself, FOR UPDATE and every UPDATE/DELETE of the row,
	// so billing still serialises, but it does not block FOR KEY SHARE: an
	// insert into a table whose foreign key references mm_users(id) (jobs,
	// projects, push tokens, …) no longer waits on a webhook. Safe because no
	// statement in this transaction writes mm_users.id, the only column other
	// tables reference (every FK in internal/migrations targets
	// mm_users(id)). When an UPDATE here actually changes the UNIQUE
	// stripe_customer_id / stripe_subscription_id, Postgres upgrades that row
	// to FOR UPDATE by itself; that only strengthens the lock for the rest of
	// this transaction.
	lockUserQuery = `SELECT ` + userColumns + ` FROM mm_users WHERE id = $1::uuid FOR NO KEY UPDATE`

	// billingTotalsQuery: active subscribers (a subscription id and status
	// active, trialing or past_due) by plan, interval and currency. mm_users
	// has no price column: the plan comes from tier (pro, else premium) and
	// the currency from billing_currency (NULL = usd, the pre-MM69 default).
	billingTotalsQuery = `
SELECT CASE WHEN tier = 'pro' THEN 'pro' ELSE 'premium' END,
       coalesce(billing_interval, ''),
       CASE WHEN billing_currency = 'eur' THEN 'eur' ELSE 'usd' END,
       count(*)
FROM mm_users
WHERE stripe_subscription_id IS NOT NULL
  AND subscription_status IN ('active', 'trialing', 'past_due')
GROUP BY 1, 2, 3`
)

// WithTx runs fn in one transaction bounded by the store's write timeout:
// commit when fn returns nil, roll back otherwise.
func (s *Store) WithTx(ctx context.Context, fn func(tx billing.TxStore) error) error {
	if !s.Enabled() {
		return ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(billingTx{tx: tx, ctx: ctx}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// billingTx is billing.TxStore on one pgx.Tx. Every statement runs under
// ctx, the transaction's own bounded context (derived from the one WithTx
// was given, so the caller's cancellation still applies): the whole
// transaction, not each statement, gets the store's write timeout. The ctx
// argument of each method is accepted for the interface and not used.
type billingTx struct {
	tx  pgx.Tx
	ctx context.Context
}

func (b billingTx) LockUser(_ context.Context, userID string) (*models.User, error) {
	u, err := scanUser(b.tx.QueryRow(b.ctx, lockUserQuery, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

func (b billingTx) SetStripeCustomer(_ context.Context, userID, customerID string) (string, error) {
	var stored string
	err := b.tx.QueryRow(b.ctx, setStripeCustomerQuery, userID, customerID).Scan(&stored)
	return stored, err
}

func (b billingTx) UpdateSubscriptionState(_ context.Context, userID, subscriptionID, status, interval string, cancelAtPeriodEnd bool) error {
	_, err := b.tx.Exec(b.ctx, updateSubscriptionStateQuery, userID, subscriptionID, status, interval, cancelAtPeriodEnd)
	return err
}

func (b billingTx) SetBillingCurrency(_ context.Context, userID, currency string) error {
	_, err := b.tx.Exec(b.ctx, setBillingCurrencyQuery, userID, currency)
	return err
}

func (b billingTx) SetUserTier(_ context.Context, firebaseUID, tier, source, grantedBy, reason string, expiresAt *time.Time) (*models.User, error) {
	return setUserTierTx(b.ctx, b.tx, firebaseUID, tier, source, grantedBy, reason, expiresAt)
}

func (b billingTx) AttributeBillingEvent(_ context.Context, eventID, userID, subscriptionID string) error {
	_, err := b.tx.Exec(b.ctx, attributeBillingEventQuery, eventID, userID, subscriptionID)
	return err
}

func (b billingTx) MarkBillingEvent(_ context.Context, eventID string, processed bool, note string) error {
	_, err := b.tx.Exec(b.ctx, markBillingEventQuery, eventID, processed, note)
	return err
}

func (b billingTx) InsertOutbox(_ context.Context, ev notifyoutbox.Event) error {
	return notifyoutbox.Insert(b.ctx, b.tx, ev)
}

func (b billingTx) BillingTotals(_ context.Context) (billing.Totals, error) {
	rows, err := b.tx.Query(b.ctx, billingTotalsQuery)
	if err != nil {
		return billing.Totals{}, err
	}
	defer rows.Close()
	var out billing.Totals
	for rows.Next() {
		var g billing.SubscriberGroup
		if err := rows.Scan(&g.Plan, &g.Interval, &g.Currency, &g.Count); err != nil {
			return billing.Totals{}, err
		}
		out.Groups = append(out.Groups, g)
	}
	return out, rows.Err()
}

var (
	_ billing.Store   = (*Store)(nil)
	_ billing.TxStore = billingTx{}
)
