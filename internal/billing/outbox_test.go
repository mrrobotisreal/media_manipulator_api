package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
)

// AA16: the notify outbox rows the billing processor writes in its
// transaction (docs/admin-app/tickets/AA16-api-notify-outbox.md).

var testDisplay = config.DisplayPrices{PremiumMonthly: 8, PremiumYearly: 80, ProMonthly: 15, ProYearly: 150}

const checkoutObj = `{"id":"cs_1","customer":"cus_1","subscription":"sub_1","client_reference_id":"u1"}`

func outboxRig(u *models.User) *rig {
	r := newRig(u)
	r.p.Prices = NewPriceTiers(priceCfg())
	r.p.Display = testDisplay
	return r
}

// deliverMode signs an event with an explicit livemode.
func (r *rig) deliverMode(t *testing.T, id, typ, object string, live bool) error {
	t.Helper()
	body := []byte(fmt.Sprintf(`{"id":%q,"object":"event","api_version":"2026-09-30.endive","type":%q,"created":1,"livemode":%t,"data":{"object":%s}}`, id, typ, live, object))
	ev, err := r.fc.ConstructEvent(body, SignPayload(body, testSecret, time.Now()))
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	return r.p.Handle(context.Background(), ev)
}

func subscribedUser(tier, interval, currency string) *models.User {
	u := freeUser()
	end := time.Now().UTC().Add(20 * 24 * time.Hour).Truncate(time.Second)
	u.Tier, u.TierSource, u.TierExpiresAt = tier, "subscription", &end
	u.StripeCustomerID, u.StripeSubscriptionID, u.SubscriptionStatus = "cus_1", "sub_1", StatusActive
	u.BillingInterval, u.BillingCurrency = interval, currency
	return u
}

func TestConstructEventReadsLivemode(t *testing.T) {
	f := NewFakeClient(testSecret)
	for _, live := range []bool{true, false} {
		body := []byte(fmt.Sprintf(`{"id":"evt_l","object":"event","api_version":"2026-09-30.endive","type":"invoice.payment_failed","created":1,"livemode":%t,"data":{"object":{"id":"in_1","subscription":"sub_1","attempt_count":3}}}`, live))
		ev, err := f.ConstructEvent(body, SignPayload(body, testSecret, time.Now()))
		if err != nil {
			t.Fatal(err)
		}
		if ev.Livemode != live || ev.AttemptCount != 3 {
			t.Fatalf("live=%v: ev = %+v", live, ev)
		}
	}
	// An envelope without livemode reads as test mode (false), never live.
	body := []byte(`{"id":"evt_n","object":"event","type":"invoice.paid","data":{"object":{"id":"in_1"}}}`)
	if ev, err := f.ConstructEvent(body, SignPayload(body, testSecret, time.Now())); err != nil || ev.Livemode {
		t.Fatalf("absent livemode = %+v %v", ev, err)
	}
}

func TestSyntheticEventsUseKeyMode(t *testing.T) {
	for _, live := range []bool{true, false} {
		r := outboxRig(freeUser())
		r.p.LiveKey = live
		sub := activeSub(time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second))
		sub.PriceID = "price_pm"
		r.fc.PutSubscription(sub)
		r.fc.PutSession(&CheckoutSession{ID: "cs_1", UserID: "u1", CustomerID: "cus_1", SubscriptionID: "sub_1", Paid: true})
		if err := r.p.ApplyCheckout(context.Background(), &CheckoutSession{ID: "cs_1", UserID: "u1", CustomerID: "cus_1", SubscriptionID: "sub_1", Paid: true}); err != nil {
			t.Fatal(err)
		}
		rows := r.store.OutboxOf(notifyoutbox.TypeSubscriptionCreated)
		if len(rows) != 1 || rows[0].TestMode == live {
			t.Fatalf("LiveKey=%v: rows = %+v", live, rows)
		}
	}
}

func TestHandleWritesSubscriptionCreatedInTx(t *testing.T) {
	r := outboxRig(freeUser())
	sub := activeSub(time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second))
	sub.PriceID, sub.UnitAmountCents, sub.Currency, sub.CustomerCountry = "price_prom", cents(1500), "eur", "DE"
	r.fc.PutSubscription(sub)
	if err := r.deliverMode(t, "evt_c1", EventCheckoutCompleted, checkoutObj, true); err != nil {
		t.Fatal(err)
	}
	rows := r.store.OutboxOf(notifyoutbox.TypeSubscriptionCreated)
	if len(rows) != 1 {
		t.Fatalf("outbox = %+v", r.store.Outbox)
	}
	got := rows[0].Payload.(notifyoutbox.SubscriptionCreatedPayload)
	want := notifyoutbox.SubscriptionCreatedPayload{Plan: "pro", Interval: "monthly", AmountCents: 1500, Currency: "eur",
		Country: "DE", ActiveSubscribers: 1, MRRCentsUSD: 0, MRRCentsEUR: 1500}
	if got != want || rows[0].TestMode {
		t.Fatalf("payload = %+v test=%v", got, rows[0].TestMode)
	}
	// The row, the writes and the processed mark share one transaction.
	tx := txOf(t, r.store.TxLog, "InsertOutbox")
	for _, m := range []string{"UpdateSubscriptionState", "SetUserTier", "MarkBillingEvent", "LockUser"} {
		if txOf(t, r.store.TxLog, m) != tx {
			t.Errorf("%s ran outside the outbox transaction: %v", m, r.store.TxLog)
		}
	}
	if !r.store.Events["evt_c1"].Processed {
		t.Fatal("event not marked processed")
	}
	// A later webhook for the same subscription (the state is already adopted) writes nothing.
	if err := r.deliver(t, "evt_c2", EventSubscriptionCreated, subObj); err != nil {
		t.Fatal(err)
	}
	if n := len(r.store.OutboxOf(notifyoutbox.TypeSubscriptionCreated)); n != 1 {
		t.Fatalf("created rows = %d", n)
	}
}

// txOf returns the transaction tag of the first call of method.
func txOf(t *testing.T, log []string, method string) string {
	t.Helper()
	for _, l := range log {
		if strings.HasSuffix(l, ":"+method) {
			return strings.SplitN(l, ":", 2)[0]
		}
	}
	t.Fatalf("%s never called in a tx: %v", method, log)
	return ""
}

func TestHandleRollbackWritesNoOutboxRow(t *testing.T) {
	// The outbox insert fails: the tier, mirror and processed mark roll back.
	r := outboxRig(freeUser())
	sub := activeSub(time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second))
	sub.PriceID = "price_pm"
	r.fc.PutSubscription(sub)
	r.store.FailOutbox = errors.New("outbox table missing")
	if err := r.deliver(t, "evt_rb", EventCheckoutCompleted, checkoutObj); err == nil {
		t.Fatal("an outbox failure must fail the billing transaction so Stripe retries")
	}
	u := r.store.User("u1")
	if u.Tier != "free" || u.StripeSubscriptionID != "" || u.StripeCustomerID != "" || len(r.store.TierWrites) != 0 {
		t.Fatalf("writes survived the rollback: %+v tier writes %d", u, len(r.store.TierWrites))
	}
	if e := r.store.Events["evt_rb"]; e.Processed || e.Note == "" {
		t.Fatalf("event = %+v", e)
	}
	if len(r.store.Outbox) != 0 {
		t.Fatalf("outbox = %+v", r.store.Outbox)
	}
	if len(r.em.events) != 0 {
		t.Fatalf("analytics emitted for a rolled-back effect: %v", r.em.names())
	}
	// The tier write fails: nothing is written, not even the outbox row.
	r2 := outboxRig(freeUser())
	r2.fc.PutSubscription(sub)
	r2.store.FailSetTier = errors.New("db down")
	if err := r2.deliver(t, "evt_rb2", EventCheckoutCompleted, checkoutObj); err == nil {
		t.Fatal("expected error")
	}
	if n := len(r2.store.OutboxOf(notifyoutbox.TypeSubscriptionCreated)); n != 0 || r2.store.User("u1").StripeSubscriptionID != "" {
		t.Fatalf("created rows %d, user %+v", n, r2.store.User("u1"))
	}
	// Stripe's retry converges and writes the row once.
	r2.store.FailSetTier = nil
	if err := r2.deliver(t, "evt_rb2", EventCheckoutCompleted, checkoutObj); err != nil {
		t.Fatal(err)
	}
	if n := len(r2.store.OutboxOf(notifyoutbox.TypeSubscriptionCreated)); n != 1 {
		t.Fatalf("created rows after retry = %d", n)
	}
}

func TestHandleFailureWritesWebhookFailedRow(t *testing.T) {
	cases := []struct {
		name  string
		setup func(r *rig)
		class string
	}{
		{"stripe", func(r *rig) { r.fc.GetSubErr = errors.New("stripe down") }, notifyoutbox.ErrorClassStripeFetch},
		{"tier", func(r *rig) { r.store.FailSetTier = errors.New("db down") }, notifyoutbox.ErrorClassTierWrite},
		{"totals", func(r *rig) { r.store.FailTotals = errors.New("db down") }, notifyoutbox.ErrorClassDBWrite},
	}
	for _, tc := range cases {
		r := outboxRig(freeUser())
		r.fc.PutSubscription(activeSub(time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second)))
		tc.setup(r)
		if err := r.deliverMode(t, "evt_f", EventCheckoutCompleted, checkoutObj, false); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
		rows := r.store.OutboxOf(notifyoutbox.TypeBillingWebhookFailed)
		if len(rows) != 1 || len(r.store.Outbox) != 1 {
			t.Fatalf("%s: outbox = %+v", tc.name, r.store.Outbox)
		}
		p := rows[0].Payload.(notifyoutbox.BillingWebhookFailedPayload)
		if p.StripeEventType != EventCheckoutCompleted || p.ErrorClass != tc.class || !rows[0].TestMode {
			t.Fatalf("%s: row = %+v %+v", tc.name, rows[0], p)
		}
		// The failure mark and the row share their own transaction.
		var failTx string
		for _, l := range r.store.TxLog {
			if strings.HasSuffix(l, ":InsertOutbox") {
				failTx = strings.SplitN(l, ":", 2)[0]
			}
		}
		marked := false
		for _, l := range r.store.TxLog {
			marked = marked || l == failTx+":MarkBillingEvent"
		}
		if !marked {
			t.Fatalf("%s: failure mark not in the outbox row's tx: %v", tc.name, r.store.TxLog)
		}
		if e := r.store.Events["evt_f"]; e.Processed || e.Note == "" {
			t.Fatalf("%s: event = %+v", tc.name, e)
		}
	}
	// An unhandled-type label is "other"; an outbox failure on the failure
	// path still stores the error (the pre-AA16 behaviour).
	r := outboxRig(freeUser())
	r.fc.GetSubErr = errors.New("stripe down")
	r.store.FailOutbox = errors.New("no table")
	if err := r.deliver(t, "evt_g", EventSubscriptionUpdated, subObj); err == nil {
		t.Fatal("expected error")
	}
	if e := r.store.Events["evt_g"]; e.Processed || e.Note != "get subscription: stripe down" {
		t.Fatalf("event = %+v", e)
	}
}

func TestHandleReplayWritesNothing(t *testing.T) {
	r := outboxRig(freeUser())
	r.fc.PutSubscription(activeSub(time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second)))
	for i := 0; i < 3; i++ {
		if err := r.deliver(t, "evt_same", EventCheckoutCompleted, checkoutObj); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.store.Outbox) != 1 {
		t.Fatalf("outbox = %+v", r.store.Outbox)
	}
	// Unhandled types and unknown users write no outbox row.
	if err := r.deliver(t, "evt_u", "charge.refunded", `{"id":"ch_1"}`); err != nil {
		t.Fatal(err)
	}
	if len(r.store.Outbox) != 1 {
		t.Fatalf("outbox = %+v", r.store.Outbox)
	}
}

func TestPlanChangedDirectionAndEffective(t *testing.T) {
	// Upgrade premium -> pro, applied now.
	r := outboxRig(subscribedUser(TierPremium, IntervalYearly, ""))
	sub := activeSub(time.Now().UTC().Add(300 * 24 * time.Hour).Truncate(time.Second))
	sub.PriceID, sub.Interval = "price_proy", IntervalYearly
	r.fc.PutSubscription(sub)
	if err := r.deliver(t, "evt_up", EventSubscriptionUpdated, subObj); err != nil {
		t.Fatal(err)
	}
	rows := r.store.OutboxOf(notifyoutbox.TypePlanChanged)
	want := notifyoutbox.PlanChangedPayload{FromPlan: "premium", ToPlan: "pro", Interval: "yearly", Direction: "up", Effective: "now"}
	if len(rows) != 1 || rows[0].Payload.(notifyoutbox.PlanChangedPayload) != want {
		t.Fatalf("up rows = %+v", rows)
	}

	// Downgrade scheduled for the period end (MM39 two-phase schedule).
	now := time.Now().UTC()
	end := now.Add(10 * 24 * time.Hour).Truncate(time.Second)
	r2 := outboxRig(subscribedUser(TierPro, IntervalMonthly, ""))
	s2 := activeSub(end)
	s2.PriceID = "price_prom"
	s2.Schedule = &Schedule{ID: "sub_sched_1", Status: ScheduleStatusActive, PlanChange: true, Phases: []SchedulePhase{
		{PriceID: "price_prom", Start: now.Add(-20 * 24 * time.Hour), End: end},
		{PriceID: "price_pm", Start: end},
	}}
	r2.fc.PutSubscription(s2)
	r2.p.Now = func() time.Time { return now }
	for _, id := range []string{"evt_d1", "evt_d2"} { // a second event sees the same schedule
		if err := r2.deliver(t, id, EventSubscriptionUpdated, subObj); err != nil {
			t.Fatal(err)
		}
	}
	rows = r2.store.OutboxOf(notifyoutbox.TypePlanChanged)
	want = notifyoutbox.PlanChangedPayload{FromPlan: "pro", ToPlan: "premium", Interval: "monthly", Direction: "down", Effective: "period_end"}
	if len(rows) != 1 || rows[0].Payload.(notifyoutbox.PlanChangedPayload) != want {
		t.Fatalf("scheduled rows = %+v", rows)
	}
	if r2.store.User("u1").Tier != TierPro {
		t.Fatal("a scheduled downgrade must not change the tier yet")
	}

	// The schedule fires: the tier moves now, direction down, effective now.
	s3 := activeSub(end.Add(30 * 24 * time.Hour))
	s3.PriceID = "price_pm"
	r2.fc.PutSubscription(s3)
	r2.p.Now = func() time.Time { return end.Add(time.Minute) }
	if err := r2.deliver(t, "evt_fire", EventSubscriptionUpdated, subObj); err != nil {
		t.Fatal(err)
	}
	rows = r2.store.OutboxOf(notifyoutbox.TypePlanChanged)
	if len(rows) != 2 || rows[1].Payload.(notifyoutbox.PlanChangedPayload).Effective != "now" ||
		rows[1].Payload.(notifyoutbox.PlanChangedPayload).Direction != "down" {
		t.Fatalf("fired rows = %+v", rows)
	}
}

func TestCancelledAtPeriodEndVsTerminal(t *testing.T) {
	r := outboxRig(subscribedUser(TierPremium, IntervalYearly, ""))
	end := time.Now().UTC().Add(20 * 24 * time.Hour).Truncate(time.Second)
	sub := activeSub(end)
	sub.PriceID, sub.Interval, sub.CancelAtPeriodEnd = "price_py", IntervalYearly, true
	r.fc.PutSubscription(sub)
	for _, id := range []string{"evt_c1", "evt_c2"} { // Stripe sends several events per change
		if err := r.deliver(t, id, EventSubscriptionUpdated, subObj); err != nil {
			t.Fatal(err)
		}
	}
	rows := r.store.OutboxOf(notifyoutbox.TypeSubscriptionCancelled)
	want := notifyoutbox.SubscriptionCancelledPayload{Plan: "premium", Interval: "yearly", AtPeriodEnd: true, ActiveSubscribers: 1}
	if len(rows) != 1 || rows[0].Payload.(notifyoutbox.SubscriptionCancelledPayload) != want {
		t.Fatalf("scheduled cancel rows = %+v", rows)
	}
	// The period ends: the terminal transition, at_period_end false, 0 active.
	ended := activeSub(end)
	ended.PriceID, ended.Interval, ended.Status = "price_py", IntervalYearly, StatusCanceled
	r.fc.PutSubscription(ended)
	if err := r.deliver(t, "evt_del", EventSubscriptionDeleted, subObj); err != nil {
		t.Fatal(err)
	}
	rows = r.store.OutboxOf(notifyoutbox.TypeSubscriptionCancelled)
	want = notifyoutbox.SubscriptionCancelledPayload{Plan: "premium", Interval: "yearly", AtPeriodEnd: false, ActiveSubscribers: 0}
	if len(rows) != 2 || rows[1].Payload.(notifyoutbox.SubscriptionCancelledPayload) != want {
		t.Fatalf("terminal rows = %+v", rows)
	}
}

func TestPaymentFailedAttemptAndGrace(t *testing.T) {
	r := outboxRig(subscribedUser(TierPro, IntervalMonthly, ""))
	sub := activeSub(time.Now().UTC().Add(-time.Hour).Truncate(time.Second))
	sub.PriceID, sub.Status = "price_prom", StatusPastDue
	r.fc.PutSubscription(sub)
	inv := `{"id":"in_1","customer":"cus_1","subscription":"sub_1","attempt_count":2,"amount_due":1500,"currency":"usd"}`
	if err := r.deliver(t, "evt_pf", EventInvoicePaymentFailed, inv); err != nil {
		t.Fatal(err)
	}
	rows := r.store.OutboxOf(notifyoutbox.TypePaymentFailed)
	want := notifyoutbox.PaymentFailedPayload{Plan: "pro", Interval: "monthly", Attempt: 2,
		GraceEndsAt: t0.Add(7 * 24 * time.Hour).Format(time.RFC3339)}
	if len(rows) != 1 || rows[0].Payload.(notifyoutbox.PaymentFailedPayload) != want {
		t.Fatalf("rows = %+v", rows)
	}
	// No attempt_count on the invoice reads as attempt 1.
	if err := r.deliver(t, "evt_pf2", EventInvoicePaymentFailed, `{"id":"in_2","customer":"cus_1","subscription":"sub_1"}`); err != nil {
		t.Fatal(err)
	}
	if rows = r.store.OutboxOf(notifyoutbox.TypePaymentFailed); len(rows) != 2 || rows[1].Payload.(notifyoutbox.PaymentFailedPayload).Attempt != 1 {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestTotalsComputedInTx(t *testing.T) {
	other := &models.User{ID: "u2", FirebaseUID: "fb2", Tier: TierPremium, TierSource: "subscription",
		StripeCustomerID: "cus_2", StripeSubscriptionID: "sub_2", SubscriptionStatus: StatusActive, BillingInterval: IntervalYearly}
	r := outboxRig(freeUser())
	r.store.Users["u2"] = other
	sub := activeSub(time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second))
	sub.PriceID = "price_pm"
	r.fc.PutSubscription(sub)
	if err := r.deliver(t, "evt_t", EventCheckoutCompleted, checkoutObj); err != nil {
		t.Fatal(err)
	}
	if txOf(t, r.store.TxLog, "BillingTotals") != txOf(t, r.store.TxLog, "InsertOutbox") {
		t.Fatalf("totals and the row ran in different transactions: %v", r.store.TxLog)
	}
	// Totals are read after this event's own writes: the new subscriber counts.
	p := r.store.OutboxOf(notifyoutbox.TypeSubscriptionCreated)[0].Payload.(notifyoutbox.SubscriptionCreatedPayload)
	if p.ActiveSubscribers != 2 || p.MRRCentsUSD != 800+8000/12 || p.MRRCentsEUR != 0 {
		t.Fatalf("payload = %+v", p)
	}
}

func TestMRRSplitByCurrency(t *testing.T) {
	tot := Totals{Groups: []SubscriberGroup{
		{Plan: "premium", Interval: "monthly", Currency: "usd", Count: 3}, // 3 x 800
		{Plan: "pro", Interval: "yearly", Currency: "usd", Count: 1},      // 15000/12 = 1250
		{Plan: "pro", Interval: "monthly", Currency: "eur", Count: 2},     // 2 x 1500
		{Plan: "premium", Interval: "yearly", Currency: "eur", Count: 1},  // 8000/12 = 666
	}}
	usd, eur := tot.MRR(testDisplay)
	if usd != 2400+1250 || eur != 3000+666 || tot.ActiveSubscribers() != 7 {
		t.Fatalf("usd %d eur %d active %d", usd, eur, tot.ActiveSubscribers())
	}
	if u, e := (Totals{}).MRR(testDisplay); u != 0 || e != 0 {
		t.Fatal("no subscribers = 0")
	}
}

func TestTestModeFlag(t *testing.T) {
	for _, live := range []bool{true, false} {
		r := outboxRig(freeUser())
		r.fc.PutSubscription(activeSub(time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second)))
		if err := r.deliverMode(t, "evt_m", EventCheckoutCompleted, checkoutObj, live); err != nil {
			t.Fatal(err)
		}
		for _, row := range r.store.Outbox {
			if row.TestMode != !live {
				t.Fatalf("livemode=%v: row %s test_mode=%v", live, row.Type, row.TestMode)
			}
		}
	}
}

func TestErrorClassClosedSet(t *testing.T) {
	if ErrorClass(errors.New("raw text")) != notifyoutbox.ErrorClassOther {
		t.Error("an unclassed error is other")
	}
	e := classed(notifyoutbox.ErrorClassStripeFetch, errors.New("get subscription: x"))
	if ErrorClass(fmt.Errorf("wrapped: %w", e)) != notifyoutbox.ErrorClassStripeFetch || e.Error() != "get subscription: x" {
		t.Error("class must survive wrapping and keep the text")
	}
	if ErrorClass(classed(notifyoutbox.ErrorClassDBWrite, e)) != notifyoutbox.ErrorClassStripeFetch {
		t.Error("the innermost class wins")
	}
}

type outboxFailMetrics struct{ fails map[string]int }

func (m *outboxFailMetrics) NotifyOutboxWriteFailed(t string)        { m.fails[t]++ }
func (m *outboxFailMetrics) NotifyOutboxDelivered(string, int)       {}
func (m *outboxFailMetrics) WorkerSucceeded(string)                  {}
func (m *outboxFailMetrics) SetWorkerInterval(string, time.Duration) {}

// Deployed before the migration: the boot probe says the table is missing,
// so billing grants the tier as before and skips (and counts) the rows
// instead of failing every webhook.
func TestOutboxTableMissingNeverBlocksBilling(t *testing.T) {
	m := &outboxFailMetrics{fails: map[string]int{}}
	notifyoutbox.SetMetrics(m)
	defer notifyoutbox.SetMetrics(nil)
	r := outboxRig(freeUser())
	r.p.OutboxReady = func() bool { return false }
	r.store.FailOutbox = errors.New(`relation "mm_notify_outbox" does not exist`)
	r.fc.PutSubscription(activeSub(time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second)))
	if err := r.deliver(t, "evt_nm", EventCheckoutCompleted, checkoutObj); err != nil {
		t.Fatalf("billing must not fail on a missing outbox table: %v", err)
	}
	if u := r.store.User("u1"); u.Tier != TierPremium || !r.store.Events["evt_nm"].Processed {
		t.Fatalf("user = %+v", u)
	}
	if len(r.store.Outbox) != 0 || m.fails[notifyoutbox.TypeSubscriptionCreated] != 1 {
		t.Fatalf("outbox %d fails %v", len(r.store.Outbox), m.fails)
	}
	// The failure path stores the error without touching the outbox.
	r.fc.GetSubErr = errors.New("stripe down")
	if err := r.deliver(t, "evt_nm2", EventSubscriptionUpdated, subObj); err == nil {
		t.Fatal("expected error")
	}
	if e := r.store.Events["evt_nm2"]; e.Processed || e.Note != "get subscription: stripe down" || m.fails[notifyoutbox.TypeBillingWebhookFailed] != 1 {
		t.Fatalf("event %+v fails %v", e, m.fails)
	}
}

// Review follow-up (AA16): a Stripe event's outbox rows have ids derived from
// the event id and the type, so the same event processed twice (a retry
// after a rollback, or two deliveries racing past the mm_billing_events gate
// before either commits) yields one row per type. payment_failed is not
// transition-gated, so without this it really would duplicate.
func TestSameEventTwiceOneRowPerType(t *testing.T) {
	r := outboxRig(subscribedUser(TierPro, IntervalMonthly, ""))
	sub := activeSub(time.Now().UTC().Add(-time.Hour).Truncate(time.Second))
	sub.PriceID, sub.Status = "price_prom", StatusPastDue
	r.fc.PutSubscription(sub)
	inv := `{"id":"in_1","customer":"cus_1","subscription":"sub_1","attempt_count":1,"amount_due":1500,"currency":"usd"}`
	for i := 0; i < 2; i++ {
		// The second pass is the racing redelivery: it got past the gate
		// before the first one marked the event processed.
		if e := r.store.Events["evt_twice"]; e != nil {
			e.Processed = false
		}
		if err := r.deliver(t, "evt_twice", EventInvoicePaymentFailed, inv); err != nil {
			t.Fatal(err)
		}
	}
	rows := r.store.OutboxOf(notifyoutbox.TypePaymentFailed)
	if len(rows) != 1 || rows[0].ID != eventOutboxID("evt_twice", notifyoutbox.TypePaymentFailed) {
		t.Fatalf("payment_failed rows = %+v", rows)
	}
	seen := map[string]int{}
	for _, e := range r.store.Outbox {
		seen[e.Type]++
	}
	for typ, n := range seen {
		if n != 1 {
			t.Fatalf("%d rows of %s: %+v", n, typ, r.store.Outbox)
		}
	}
	// A different event (a later Stripe retry of the invoice) is a new fact.
	if err := r.deliver(t, "evt_next", EventInvoicePaymentFailed, inv); err != nil {
		t.Fatal(err)
	}
	if n := len(r.store.OutboxOf(notifyoutbox.TypePaymentFailed)); n != 2 {
		t.Fatalf("payment_failed rows after a new event = %d", n)
	}

	// subscription_created from a checkout webhook: same rule.
	r2 := outboxRig(freeUser())
	s2 := activeSub(time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second))
	s2.PriceID = "price_pm"
	r2.fc.PutSubscription(s2)
	if err := r2.deliver(t, "evt_co", EventCheckoutCompleted, checkoutObj); err != nil {
		t.Fatal(err)
	}
	created := r2.store.OutboxOf(notifyoutbox.TypeSubscriptionCreated)
	if len(created) != 1 || created[0].ID != eventOutboxID("evt_co", notifyoutbox.TypeSubscriptionCreated) {
		t.Fatalf("subscription_created rows = %+v", created)
	}

	// Ids differ per type and per event; synthetic paths keep random ids.
	if eventOutboxID("evt_a", notifyoutbox.TypePaymentFailed) == eventOutboxID("evt_a", notifyoutbox.TypeSubscriptionCancelled) ||
		eventOutboxID("evt_a", notifyoutbox.TypePaymentFailed) == eventOutboxID("evt_b", notifyoutbox.TypePaymentFailed) {
		t.Fatal("eventOutboxID collides")
	}
	r3 := outboxRig(freeUser())
	r3.fc.PutSubscription(s2)
	cs := &CheckoutSession{ID: "cs_1", UserID: "u1", CustomerID: "cus_1", SubscriptionID: "sub_1", Paid: true}
	if err := r3.p.ApplyCheckout(context.Background(), cs); err != nil {
		t.Fatal(err)
	}
	syn := r3.store.OutboxOf(notifyoutbox.TypeSubscriptionCreated)
	if len(syn) != 1 || syn[0].ID == eventOutboxID("checkout-return:cs_1", notifyoutbox.TypeSubscriptionCreated) {
		t.Fatalf("synthetic rows = %+v", syn)
	}
}
