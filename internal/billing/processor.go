package billing

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrrobotisreal/media_manipulator_api/internal/analyticsemit"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// Store is the persistence the billing code needs. *telemetry.Store implements
// it; tests use an in-memory fake. SetUserTier is the single tier writer.
type Store interface {
	UserByFirebaseUID(ctx context.Context, firebaseUID string) (*models.User, error)
	UserByID(ctx context.Context, id string) (*models.User, error)
	UserByStripeCustomer(ctx context.Context, customerID string) (*models.User, error)
	SetStripeCustomer(ctx context.Context, userID, customerID string) (string, error)
	UpdateSubscriptionState(ctx context.Context, userID, subscriptionID, status, interval string, cancelAtPeriodEnd bool) error
	// SetBillingCurrency mirrors the currency Stripe bills the user in (MM69).
	SetBillingCurrency(ctx context.Context, userID, currency string) error
	SetUserTier(ctx context.Context, firebaseUID, tier, source, grantedBy, reason string, expiresAt *time.Time) (*models.User, error)
	InsertBillingEvent(ctx context.Context, eventID, eventType string) (alreadyProcessed bool, err error)
	MarkBillingEvent(ctx context.Context, eventID string, processed bool, note string) error
	// AttributeBillingEvent stamps a recorded event with the user and Stripe
	// subscription it belongs to (invoice.paid only, MM33).
	AttributeBillingEvent(ctx context.Context, eventID, userID, subscriptionID string) error
	// CountPaidPeriods counts processed, attributed invoice.paid events for this
	// user and subscription: the periods paid so far. No Stripe call.
	CountPaidPeriods(ctx context.Context, userID, subscriptionID string) (int, error)
	// WithTx runs fn in ONE database transaction (AA16): it commits when fn
	// returns nil and rolls everything back otherwise. The processor never
	// calls Stripe inside fn.
	WithTx(ctx context.Context, fn func(tx TxStore) error) error
}

// Emitter is the slice of *analyticsemit.Emitter the processor uses. A nil
// *analyticsemit.Emitter is a valid no-op implementation.
type Emitter interface {
	Emit(analyticsemit.Event)
}

// Mailer is the slice of *email.Service the processor uses (MM31). Sends are
// best-effort goroutines inside the implementation; they never fail a webhook.
type Mailer interface {
	PaymentFailed(*models.User)
}

// Metrics is the slice of *metrics.Registry the processor reports to. Nil = no
// metrics.
type Metrics interface {
	// BillingUnknownPrice counts a granting decision whose price id was not in
	// the PriceTiers table (mm_billing_unknown_price_total).
	BillingUnknownPrice()
	// BillingWebhookFailure counts an event whose processing returned an error
	// (mm_billing_webhook_failures_total{type}, AA09). eventType is the Stripe
	// type when it is in HandledEventTypes, else "other".
	BillingWebhookFailure(eventType string)
}

// webhookFailureType is the closed label set of
// mm_billing_webhook_failures_total: a handled type, else "other".
func webhookFailureType(t string) string {
	if IsHandledEvent(t) {
		return t
	}
	return "other"
}

// GrantedByStripe is mm_tier_grants.granted_by for every webhook-driven change.
const GrantedByStripe = "stripe"

// Processor turns verified webhook events into mirror-column updates and, via
// SetUserTier, tier changes. It is idempotent per event id.
type Processor struct {
	Store   Store
	Client  BillingClient
	Emitter Emitter
	// Mailer sends the payment-failed email. Nil = no email.
	Mailer Mailer
	Grace  time.Duration
	// Prices maps price ids to tiers (NewPriceTiers). Nil = every price is
	// unknown, i.e. premium.
	Prices PriceTiers
	// Metrics counts unknown price ids. Nil = none.
	Metrics Metrics
	Log     *slog.Logger
	// Now is injectable for tests.
	Now func() time.Time
	// LiveKey is the Stripe secret key's mode (strings.HasPrefix(key,
	// "sk_live_"), set at wiring; the key itself never reaches the processor).
	// Synthetic events, which have no Stripe envelope, take Livemode from it
	// so the notify outbox labels test-mode traffic (AA16).
	LiveKey bool
	// Display is the configured price table (cfg.DisplayPrices()) the notify
	// outbox's MRR is computed from; zero = MRR 0.
	Display config.DisplayPrices
	// OutboxReady reports whether mm_notify_outbox exists (probed once at
	// boot). Nil = ready. When it reports false (the binary was deployed
	// before the migration ran), billing skips its outbox rows, counting each
	// in mm_notify_outbox_write_failures_total, instead of failing every
	// webhook: a paid tier is never held back by a notification.
	OutboxReady func() bool
}

func (p *Processor) outboxReady() bool { return p.OutboxReady == nil || p.OutboxReady() }

// skipOutbox counts and logs rows not written because the table is missing.
func (p *Processor) skipOutbox(rows []notifyoutbox.Event) {
	for _, r := range rows {
		notifyoutbox.RecordWriteFailure(r.Type)
	}
	if len(rows) > 0 {
		p.logger().Error("billing: notify outbox table missing; rows skipped (run the migration and restart)", "rows", len(rows))
	}
}

func (p *Processor) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

// Notes stored on mm_billing_events.error for events that were processed on
// purpose without a tier write. (processed_at is set; this is not a failure.)
const (
	NoteDuplicate      = "duplicate"
	NoteUnhandledType  = "unhandled_type"
	NoteUnknownUser    = "unknown_user"
	NoteNoSubscription = "no_subscription"
	NoteManualGrant    = "manual_grant_precedence"
	NoteSuperseded     = "superseded_subscription"
	NoteTierUnchanged  = "tier_unchanged"
)

// Handle processes one verified event. A nil return means "acknowledge with
// 200"; an error means 500 so Stripe retries (the error text is stored).
//
// Transaction boundary (AA16): InsertBillingEvent (the idempotency gate) runs
// on its own, then every Stripe read happens in fetch with no transaction
// open, then ONE transaction holds all the writes (applyTx), the notify outbox
// rows they imply and the processed mark. If any of it fails, all of it rolls
// back and a second small transaction stores the error on the event and writes
// a billing_webhook_failed outbox row (recordFailure).
func (p *Processor) Handle(ctx context.Context, ev Event) error {
	done, err := p.Store.InsertBillingEvent(ctx, ev.ID, ev.Type)
	if err != nil {
		return fmt.Errorf("record billing event: %w", err)
	}
	if done {
		return nil // replay: exactly-once effect
	}
	if _, err := p.process(ctx, ev, true); err != nil {
		if p.Metrics != nil {
			p.Metrics.BillingWebhookFailure(webhookFailureType(ev.Type))
		}
		p.recordFailure(ctx, ev, err)
		return err
	}
	return nil
}

// recordFailure stores the processing error on the event (processed_at stays
// NULL so Stripe's retry reprocesses) and, in the same transaction, the
// billing_webhook_failed outbox row (error class only, never the text). If
// that transaction fails (for example the outbox table is missing), the
// error is still stored on its own, as before AA16.
func (p *Processor) recordFailure(ctx context.Context, ev Event, procErr error) {
	row := notifyoutbox.Event{
		Type:       notifyoutbox.TypeBillingWebhookFailed,
		OccurredAt: p.now(),
		TestMode:   !ev.Livemode,
		Payload: notifyoutbox.BillingWebhookFailedPayload{
			StripeEventType: webhookFailureType(ev.Type),
			ErrorClass:      ErrorClass(procErr),
		},
	}
	ready := p.outboxReady()
	if !ready {
		p.skipOutbox([]notifyoutbox.Event{row})
	}
	err := p.Store.WithTx(ctx, func(tx TxStore) error {
		if err := tx.MarkBillingEvent(ctx, ev.ID, false, procErr.Error()); err != nil {
			return err
		}
		if !ready {
			return nil
		}
		return tx.InsertOutbox(ctx, row)
	})
	if err == nil {
		return
	}
	p.logger().Warn("billing: could not record the failure with its outbox row; storing the error alone", "eventId", ev.ID, "error", err.Error())
	if mErr := p.Store.MarkBillingEvent(ctx, ev.ID, false, procErr.Error()); mErr != nil {
		p.logger().Warn("billing: could not store event error", "eventId", ev.ID, "error", mErr.Error())
	}
}

// process is fetch (network, no transaction) then applyTx in one
// transaction, plus the processed mark when mark is set (webhooks; the
// synthetic Apply* paths bypass mm_billing_events). Analytics emits and the
// payment-failed email run only after the commit, so nothing is reported for
// an effect that rolled back.
func (p *Processor) process(ctx context.Context, ev Event, mark bool) (string, error) {
	f, note, err := p.fetch(ctx, ev)
	if err != nil {
		return "", err
	}
	if f == nil && !mark {
		return note, nil
	}
	var effects []func()
	err = p.Store.WithTx(ctx, func(tx TxStore) error {
		effects = nil
		n := note
		if f != nil {
			var e error
			if n, effects, e = p.applyTx(ctx, tx, ev, f, mark); e != nil {
				return e
			}
		}
		if mark {
			if e := tx.MarkBillingEvent(ctx, ev.ID, true, n); e != nil {
				return classed(notifyoutbox.ErrorClassDBWrite, fmt.Errorf("mark billing event: %w", e))
			}
		}
		note = n
		return nil
	})
	if err != nil {
		return "", classed(notifyoutbox.ErrorClassDBWrite, err)
	}
	for _, fx := range effects {
		fx()
	}
	return note, nil
}

// ApplyCheckout applies a paid Checkout Session's subscription directly, the
// same way a checkout.session.completed webhook would. The success page calls
// it so a buyer is never left on Free waiting for a delayed (or failing)
// webhook. It is idempotent: the webhook arriving later finds the same state
// and records tier_unchanged. It bypasses mm_billing_events on purpose, so the
// real event is still recorded when it arrives.
func (p *Processor) ApplyCheckout(ctx context.Context, sess *CheckoutSession) error {
	if sess == nil || !sess.Paid || sess.SubscriptionID == "" {
		return nil
	}
	_, err := p.process(ctx, Event{
		ID:             "checkout-return:" + sess.ID,
		Type:           EventCheckoutCompleted,
		CustomerID:     sess.CustomerID,
		SubscriptionID: sess.SubscriptionID,
		UserID:         sess.UserID,
		Livemode:       p.LiveKey,
	}, false)
	return err
}

// Resync re-applies a subscription read from Stripe when the stored mirror is
// stale (for example a cancel_at set before the API understood it). Same path
// as a customer.subscription.updated webhook; idempotent.
func (p *Processor) Resync(ctx context.Context, sub *Subscription, userID string) error {
	if sub == nil || sub.ID == "" {
		return nil
	}
	_, err := p.process(ctx, Event{
		ID:             "status-resync:" + sub.ID,
		Type:           EventSubscriptionUpdated,
		CustomerID:     sub.CustomerID,
		SubscriptionID: sub.ID,
		UserID:         userID,
		Livemode:       p.LiveKey,
	}, false)
	return err
}

// ApplyRetained applies a subscription the retention flow just un-cancelled,
// exactly like ApplyCheckout, so the UI flips without waiting for the
// customer.subscription.updated webhook (which then finds identical state), and
// emits server_subscription_retained. offer is "retain7", "retain6" or "none".
func (p *Processor) ApplyRetained(ctx context.Context, sub *Subscription, userID, offer string) error {
	if sub == nil || sub.ID == "" {
		return nil
	}
	if _, err := p.process(ctx, Event{
		ID:             "retain:" + sub.ID,
		Type:           EventSubscriptionUpdated,
		CustomerID:     sub.CustomerID,
		SubscriptionID: sub.ID,
		UserID:         userID,
		Livemode:       p.LiveKey,
	}, false); err != nil {
		return err
	}
	if p.Emitter != nil {
		if u, err := p.Store.UserByID(ctx, userID); err == nil && u != nil {
			p.emit(Event{ID: "retain:" + sub.ID + ":" + offer}, sub, u, analyticsemit.ServerSubscriptionRetained,
				map[string]any{"interval": sub.Interval, "offer": offer, "plan": p.PlanFor(sub)}, "")
		}
	}
	return nil
}

// PlanChangeKeyPrefix starts every Stripe idempotency key the change-plan
// flow uses; an event carrying it was caused by this API (MM39).
const PlanChangeKeyPrefix = "plan-"

// ApplyPlanChange applies a subscription the change-plan upgrade just
// re-priced, exactly like ApplyRetained, so the tier flips without waiting for
// the customer.subscription.updated webhook (which then finds identical state).
// server_plan_changed is emitted with source change_plan.
func (p *Processor) ApplyPlanChange(ctx context.Context, sub *Subscription, userID string) error {
	if sub == nil || sub.ID == "" {
		return nil
	}
	_, err := p.process(ctx, Event{
		ID:             "change-plan:" + sub.ID + ":" + sub.PriceID,
		Type:           EventSubscriptionUpdated,
		CustomerID:     sub.CustomerID,
		SubscriptionID: sub.ID,
		UserID:         userID,
		IdempotencyKey: PlanChangeKeyPrefix + sub.ID,
		Livemode:       p.LiveKey,
	}, false)
	return err
}

// PlanChangeSource labels server_plan_changed: change_plan when this API
// caused it, webhook for an automatic change (no request, e.g. the downgrade
// schedule's Premium phase starting), portal for any other request-initiated
// change (the Customer Portal; a Dashboard edit also lands here).
func PlanChangeSource(ev Event) string {
	switch {
	case strings.HasPrefix(ev.IdempotencyKey, PlanChangeKeyPrefix):
		return "change_plan"
	case ev.RequestID == "":
		return "webhook"
	default:
		return "portal"
	}
}

// PlanFor is the plan a subscription's price grants (premium for unknown).
func (p *Processor) PlanFor(sub *Subscription) string {
	if sub == nil {
		return ""
	}
	tier, _ := p.Prices.TierFor(sub.PriceID)
	return tier
}

func (p *Processor) logger() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// fetched is what fetch read before any transaction opens.
type fetched struct {
	sub  *Subscription
	user *models.User
}

// fetch is every network and lookup step: the Stripe re-fetch and the user
// resolution. No transaction is open while Stripe is called. A nil *fetched
// with a note means "processed on purpose, nothing to write".
func (p *Processor) fetch(ctx context.Context, ev Event) (*fetched, string, error) {
	if !IsHandledEvent(ev.Type) {
		return nil, NoteUnhandledType, nil
	}
	if ev.SubscriptionID == "" {
		return nil, NoteNoSubscription, nil
	}

	// Re-fetch: the event body is never trusted for state, which also makes
	// out-of-order delivery converge on whatever Stripe says right now.
	sub, err := p.Client.GetSubscription(ctx, ev.SubscriptionID)
	if err != nil {
		return nil, "", classed(notifyoutbox.ErrorClassStripeFetch, fmt.Errorf("get subscription: %w", err))
	}

	user, err := p.resolveUser(ctx, ev, sub)
	if err != nil {
		return nil, "", classed(notifyoutbox.ErrorClassUserResolve, err)
	}
	if user == nil {
		p.logger().Warn("billing: event for unknown user", "eventId", ev.ID, "type", ev.Type)
		return nil, NoteUnknownUser, nil
	}
	return &fetched{sub: sub, user: user}, "", nil
}

// applyTx is every write of one event, on tx. It returns the note, the
// post-commit side effects (analytics emits, the payment-failed email) in
// their original order, and inserts the notify outbox rows the transitions
// imply (AA16) before returning, so they commit with the writes. webhook is
// set for a real Stripe event (Handle): its rows get ids derived from the
// event id (eventOutboxID), so a retried or concurrently redelivered event
// cannot insert a second row of the same type.
func (p *Processor) applyTx(ctx context.Context, tx TxStore, ev Event, f *fetched, webhook bool) (note string, effects []func(), err error) {
	sub := f.sub
	// Re-read the account under a row lock: the lifecycle transitions below
	// (adopted, wasTerminal, the cancelling flag) must come from the state as
	// this transaction sees it, so two concurrent deliveries for one account
	// (e.g. the checkout return and the checkout webhook) cannot both report
	// a new subscriber.
	user, err := tx.LockUser(ctx, f.user.ID)
	if err != nil {
		return "", nil, classed(notifyoutbox.ErrorClassUserResolve, fmt.Errorf("lock user: %w", err))
	}
	if user == nil {
		p.logger().Warn("billing: event for unknown user", "eventId", ev.ID, "type", ev.Type)
		return NoteUnknownUser, nil, nil
	}
	emit := func(name string, props map[string]any, tier string) {
		u := user
		effects = append(effects, func() { p.emit(ev, sub, u, name, props, tier) })
	}
	var rows []notifyoutbox.Event
	addRow := func(typ string, payload any) {
		row := notifyoutbox.Event{Type: typ, OccurredAt: p.now(), TestMode: !ev.Livemode, Payload: payload}
		if webhook {
			row.ID = eventOutboxID(ev.ID, typ)
		}
		rows = append(rows, row)
	}

	// MM33: remember whose invoice this was so the status route can count paid
	// periods without asking Stripe. A failure here must not fail the webhook's
	// tier handling, but it is retried by Stripe like any other error so the
	// count never silently misses a period.
	if ev.Type == EventInvoicePaid {
		if err := tx.AttributeBillingEvent(ctx, ev.ID, user.ID, sub.ID); err != nil {
			return "", nil, classed(notifyoutbox.ErrorClassDBWrite, fmt.Errorf("attribute billing event: %w", err))
		}
	}

	if user.StripeCustomerID == "" && sub.CustomerID != "" {
		if _, err := tx.SetStripeCustomer(ctx, user.ID, sub.CustomerID); err != nil {
			return "", nil, classed(notifyoutbox.ErrorClassDBWrite, fmt.Errorf("link customer: %w", err))
		}
		user.StripeCustomerID = sub.CustomerID
	}

	// An old subscription's terminal event arriving after the user started a new
	// one must not downgrade or overwrite the new one.
	if user.StripeSubscriptionID != "" && user.StripeSubscriptionID != sub.ID &&
		!IsTerminalStatus(user.SubscriptionStatus) && sub.IsTerminal() {
		return NoteSuperseded, nil, nil
	}

	adopted := user.StripeSubscriptionID != sub.ID
	wasTerminal := IsTerminalStatus(user.SubscriptionStatus)
	prevStatus := user.SubscriptionStatus
	wasCancelling := user.CancelAtPeriodEnd
	cancelling := sub.IsCancelling(p.now())

	if err := tx.UpdateSubscriptionState(ctx, user.ID, sub.ID, sub.Status, sub.Interval, cancelling); err != nil {
		return "", nil, classed(notifyoutbox.ErrorClassDBWrite, fmt.Errorf("update subscription state: %w", err))
	}
	// MM69: mirror the currency Stripe bills this subscription in. It is the
	// Customer's locked currency from now on (checkout refuses the other one).
	if cur, ok := NormalizeCurrency(sub.Currency); ok && cur != user.BillingCurrency {
		if err := tx.SetBillingCurrency(ctx, user.ID, cur); err != nil {
			return "", nil, classed(notifyoutbox.ErrorClassDBWrite, fmt.Errorf("set billing currency: %w", err))
		}
		user.BillingCurrency = cur
	}

	now := p.now()
	d := Entitlement(sub, now, p.Grace, p.Prices)
	if d.UnknownPrice {
		// A price we do not sell (or a mis-set STRIPE_PRICE_* env): premium,
		// never pro. Ids only; no customer data.
		p.logger().Warn("billing: subscription price id is not configured; granting premium",
			"eventId", ev.ID, "subscriptionId", sub.ID, "priceId", sub.PriceID)
		if p.Metrics != nil {
			p.Metrics.BillingUnknownPrice()
		}
	}
	graceFloor := now.Add(p.Grace)
	if ev.Type == EventInvoicePaymentFailed && d.Change && tiers.Paid(tiers.Tier(d.Tier)) {
		if d.ExpiresAt == nil || d.ExpiresAt.Before(graceFloor) {
			floor := graceFloor
			d.ExpiresAt = &floor
		}
	}

	fromTier := string(tiers.Resolve(true, user))
	storedTier, storedSource := user.Tier, user.TierSource
	note = ""
	switch {
	case !d.Change:
		note = NoteTierUnchanged
	case manualGrantWins(user, d, now):
		note = NoteManualGrant
	case sameTierState(user, d):
		note = NoteTierUnchanged
	default:
		updated, err := tx.SetUserTier(ctx, user.FirebaseUID, d.Tier, d.Source, GrantedByStripe, ev.Type, d.ExpiresAt)
		if err != nil {
			return "", nil, classed(notifyoutbox.ErrorClassTierWrite, fmt.Errorf("set user tier: %w", err))
		}
		if toTier := string(tiers.Resolve(true, updated)); toTier != fromTier {
			emit(analyticsemit.ServerTierChanged, map[string]any{"from": fromTier, "to": toTier, "source": "subscription"}, toTier)
		}
		// MM39: a subscription moving between paid plans (premium <-> pro).
		if storedSource == "subscription" && tiers.Paid(tiers.Tier(storedTier)) &&
			tiers.Paid(tiers.Tier(d.Tier)) && storedTier != d.Tier {
			emit(analyticsemit.ServerPlanChanged, planChangedProps(sub, ev, storedTier, d.Tier), d.Tier)
			addRow(notifyoutbox.TypePlanChanged, notifyoutbox.PlanChangedPayload{
				FromPlan: storedTier, ToPlan: d.Tier, Interval: sub.Interval,
				Direction: planDirection(storedTier, d.Tier), Effective: notifyoutbox.EffectiveNow,
			})
		}
	}

	// Subscription lifecycle events. Each is derived from a state TRANSITION in
	// the stored mirror, so redeliveries and the several events Stripe sends per
	// change cannot double count.
	var totalsRows []int // indexes of rows whose payload needs the totals
	switch {
	case adopted && !sub.IsTerminal() && sub.Status != StatusIncomplete:
		emit(analyticsemit.ServerSubscriptionCreated, p.subProps(sub, ev, ""), "")
		amount, currency := int64(0), ""
		if sub.UnitAmountCents != nil && sub.Currency != "" {
			amount, currency = *sub.UnitAmountCents, sub.Currency
		}
		addRow(notifyoutbox.TypeSubscriptionCreated, notifyoutbox.SubscriptionCreatedPayload{
			Plan: p.PlanFor(sub), Interval: sub.Interval, AmountCents: amount, Currency: currency,
			Country: sub.CustomerCountry,
		})
		totalsRows = append(totalsRows, len(rows)-1)
	case ev.Type == EventInvoicePaid && ev.BillingReason == "subscription_cycle":
		emit(analyticsemit.ServerSubscriptionRenewed, p.subProps(sub, ev, "paid"), "")
	}
	if sub.IsTerminal() && !wasTerminal && prevStatus != "" && !adopted {
		emit(analyticsemit.ServerSubscriptionCancelled, p.subProps(sub, ev, ""), "")
		addRow(notifyoutbox.TypeSubscriptionCancelled, notifyoutbox.SubscriptionCancelledPayload{
			Plan: p.PlanFor(sub), Interval: sub.Interval, AtPeriodEnd: false,
		})
		totalsRows = append(totalsRows, len(rows)-1)
	} else if cancelling && !wasCancelling && !adopted && !sub.IsTerminal() {
		// AA16: a cancellation was scheduled (portal cancel, cancel_at). The
		// analytics feed has no event for this; the outbox does.
		addRow(notifyoutbox.TypeSubscriptionCancelled, notifyoutbox.SubscriptionCancelledPayload{
			Plan: p.PlanFor(sub), Interval: sub.Interval, AtPeriodEnd: true,
		})
		totalsRows = append(totalsRows, len(rows)-1)
	}
	if ev.Type == EventInvoicePaymentFailed {
		emit(analyticsemit.ServerSubscriptionPaymentFailed, p.subProps(sub, ev, "due"), "")
		attempt := ev.AttemptCount
		if attempt < 1 {
			attempt = 1
		}
		addRow(notifyoutbox.TypePaymentFailed, notifyoutbox.PaymentFailedPayload{
			Plan: p.PlanFor(sub), Interval: sub.Interval, Attempt: attempt,
			GraceEndsAt: graceFloor.UTC().Format(time.RFC3339),
		})
		// MM31: best-effort, deduped per user per 3-day window (Stripe retries the
		// invoice several times, each with its own event id).
		if p.Mailer != nil {
			u := user
			effects = append(effects, func() { p.Mailer.PaymentFailed(u) })
		}
	}
	if row, ok := p.scheduledPlanChange(sub, now, ev); ok {
		rows = append(rows, row)
	}

	// AA16: totals as this transaction sees them (after the writes above), then
	// the rows; all commit or roll back with the event.
	if !p.outboxReady() {
		p.skipOutbox(rows)
		return note, effects, nil
	}
	if len(totalsRows) > 0 {
		t, err := tx.BillingTotals(ctx)
		if err != nil {
			return "", nil, classed(notifyoutbox.ErrorClassDBWrite, fmt.Errorf("billing totals: %w", err))
		}
		active := t.ActiveSubscribers()
		usd, eur := t.MRR(p.Display)
		for _, i := range totalsRows {
			switch pl := rows[i].Payload.(type) {
			case notifyoutbox.SubscriptionCreatedPayload:
				pl.ActiveSubscribers, pl.MRRCentsUSD, pl.MRRCentsEUR = active, usd, eur
				rows[i].Payload = pl
			case notifyoutbox.SubscriptionCancelledPayload:
				pl.ActiveSubscribers = active
				rows[i].Payload = pl
			}
		}
	}
	for _, row := range rows {
		if err := tx.InsertOutbox(ctx, row); err != nil {
			return "", nil, classed(notifyoutbox.ErrorClassDBWrite, fmt.Errorf("notify outbox: %w", err))
		}
	}
	return note, effects, nil
}

// planDirection is up when the new plan ranks higher (premium -> pro).
func planDirection(from, to string) string {
	if tiers.Rank(tiers.Tier(to)) > tiers.Rank(tiers.Tier(from)) {
		return notifyoutbox.DirectionUp
	}
	return notifyoutbox.DirectionDown
}

// outboxIDSpace namespaces the name-based outbox ids (uuid v5). A name-based
// id makes a fact that has no stored transition idempotent: the insert is ON
// CONFLICT (id) DO NOTHING and the receiver dedupes on id too.
var outboxIDSpace = uuid.MustParse("6f1c1f9e-5a8e-4b8e-9d0e-aa16a0000001")

// eventOutboxID is the id of the outbox row of type typ that the Stripe event
// eventID produced: uuid v5 of the event id plus the type. The same event
// processed twice (a Stripe retry after a rollback, two deliveries racing
// past the mm_billing_events gate) maps to the same row and the second insert
// is a no-op (ON CONFLICT (id) DO NOTHING). payment_failed relies on it: it is
// not derived from a stored transition. One event yields at most one row per
// type (the scheduled plan change has its own, schedule-derived id).
// Synthetic events (ApplyCheckout, Resync, ApplyRetained, ApplyPlanChange)
// have no Stripe event id and keep random ids; their rows are all
// transition-gated under LockUser.
func eventOutboxID(eventID, typ string) string {
	return uuid.NewSHA1(outboxIDSpace, []byte("event:"+eventID+":"+typ)).String()
}

// scheduledPlanChange is the plan_changed row for a live schedule that will
// switch the plan at a future phase (the MM39 Pro -> Premium downgrade):
// effective period_end. The mirror stores nothing about schedules, so the
// row id is derived from the schedule and its pending price: every event
// that sees the same pending switch maps to the same row.
func (p *Processor) scheduledPlanChange(sub *Subscription, now time.Time, ev Event) (notifyoutbox.Event, bool) {
	if sub == nil || sub.Schedule == nil || sub.IsTerminal() {
		return notifyoutbox.Event{}, false
	}
	price, _, ok := sub.Schedule.Pending(now)
	if !ok {
		return notifyoutbox.Event{}, false
	}
	from := p.PlanFor(sub)
	to, _ := p.Prices.TierFor(price)
	if from == to || !tiers.Paid(tiers.Tier(from)) || !tiers.Paid(tiers.Tier(to)) {
		return notifyoutbox.Event{}, false
	}
	return notifyoutbox.Event{
		ID:         uuid.NewSHA1(outboxIDSpace, []byte("plan_changed:period_end:"+sub.Schedule.ID+":"+price)).String(),
		Type:       notifyoutbox.TypePlanChanged,
		OccurredAt: now,
		TestMode:   !ev.Livemode,
		Payload: notifyoutbox.PlanChangedPayload{
			FromPlan: from, ToPlan: to, Interval: sub.Interval,
			Direction: planDirection(from, to), Effective: notifyoutbox.EffectivePeriodEnd,
		},
	}, true
}

// resolveUser: Stripe Customer id first, then the user id carried by the event
// or the subscription metadata (covers subscription.updated arriving before
// checkout.session.completed has linked the customer).
func (p *Processor) resolveUser(ctx context.Context, ev Event, sub *Subscription) (*models.User, error) {
	customer := ev.CustomerID
	if customer == "" {
		customer = sub.CustomerID
	}
	if customer != "" {
		u, err := p.Store.UserByStripeCustomer(ctx, customer)
		if err != nil {
			return nil, fmt.Errorf("user by customer: %w", err)
		}
		if u != nil {
			return u, nil
		}
	}
	for _, id := range []string{ev.UserID, sub.UserID} {
		if id == "" {
			continue
		}
		u, err := p.Store.UserByID(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("user by id: %w", err)
		}
		if u != nil {
			return u, nil
		}
	}
	return nil, nil
}

// manualGrantWins implements manual-grant precedence: a live manual paid grant
// (premium or pro) is never touched by a webhook unless the subscription grants
// at least the same tier and would outlast it.
func manualGrantWins(u *models.User, d Decision, now time.Time) bool {
	granted := tiers.Tier(u.Tier)
	if !tiers.Paid(granted) || u.TierSource != "manual_grant" {
		return false
	}
	if u.TierExpiresAt != nil && !u.TierExpiresAt.After(now) {
		return false // the grant already lapsed
	}
	if !tiers.Paid(tiers.Tier(d.Tier)) || d.ExpiresAt == nil {
		return true // never let a webhook downgrade a live manual grant
	}
	if tiers.Rank(tiers.Tier(d.Tier)) < tiers.Rank(granted) {
		return true // a premium subscription never replaces a live manual pro grant
	}
	return u.TierExpiresAt == nil || u.TierExpiresAt.After(*d.ExpiresAt)
}

func sameTierState(u *models.User, d Decision) bool {
	if u.Tier != d.Tier || u.TierSource != d.Source {
		return false
	}
	switch {
	case u.TierExpiresAt == nil && d.ExpiresAt == nil:
		return true
	case u.TierExpiresAt == nil || d.ExpiresAt == nil:
		return false
	}
	return u.TierExpiresAt.Equal(*d.ExpiresAt)
}

// planChangedProps builds server_plan_changed: {from, to, source} (MM39)
// plus, since MM41, the NEW price's interval, amount_cents and currency and
// plan (= to). The analytics plan-split MRR ledger moves the subscription
// between plan buckets at that price; without them it falls back to list
// price. No extra Stripe call: the re-fetched subscription carries the price.
func planChangedProps(sub *Subscription, ev Event, from, to string) map[string]any {
	props := subProps(sub, ev, "")
	props["from"] = from
	props["to"] = to
	props["source"] = PlanChangeSource(ev)
	props["plan"] = to
	return props
}

// subProps is subProps plus the plan the subscription's price grants
// ("premium" | "pro", MM39).
func (p *Processor) subProps(sub *Subscription, ev Event, kind string) map[string]any {
	props := subProps(sub, ev, kind)
	props["plan"] = p.PlanFor(sub)
	return props
}

// subProps builds the properties of a server_subscription_* event: interval,
// plus amount_cents and currency (lowercase ISO 4217) when known. Renewed uses
// the invoice's amount_paid and payment_failed its amount_due (kind "paid" /
// "due"); everything else, and any invoice without the amount, falls back to
// the re-fetched subscription's price unit_amount. No extra Stripe call is made.
// Unknown values are omitted, never zeroed.
func subProps(sub *Subscription, ev Event, kind string) map[string]any {
	props := map[string]any{"interval": sub.Interval}
	var amount *int64
	currency := ""
	switch kind {
	case "paid":
		amount = ev.AmountPaidCents
	case "due":
		amount = ev.AmountDueCents
	}
	if amount != nil && ev.Currency != "" {
		currency = ev.Currency
	} else {
		amount, currency = sub.UnitAmountCents, sub.Currency
	}
	if amount != nil && currency != "" {
		props["amount_cents"] = *amount
		props["currency"] = currency
	}
	return props
}

func (p *Processor) emit(ev Event, sub *Subscription, user *models.User, name string, props map[string]any, tier string) {
	if p.Emitter == nil {
		return
	}
	// The analytics emitter DROPS events lacking browser visitor/session UUIDs
	// (by design). They come from the Checkout-time subscription metadata; a
	// subscription created any other way (Dashboard, CLI) has none and its
	// events are dropped. mm_billing_events / mm_tier_grants stay the record.
	p.Emitter.Emit(analyticsemit.Event{
		InsertID:   ev.ID + ":" + name,
		EventName:  name,
		EventTS:    p.now(),
		VisitorID:  sub.VisitorID,
		SessionID:  sub.SessionID,
		PersonHint: &analyticsemit.PersonHint{FirebaseUID: user.FirebaseUID},
		Context:    analyticsemit.Context("", "", "", tier),
		Properties: props,
	})
}
