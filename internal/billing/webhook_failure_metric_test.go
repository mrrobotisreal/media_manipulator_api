package billing

import (
	"errors"
	"testing"
	"time"
)

// AA09: an apply error counts mm_billing_webhook_failures_total{type} once per
// failed delivery; a replay of a processed event, or a success, never counts.
func TestWebhookFailureCounter(t *testing.T) {
	r := newRig(freeUser())
	m := &countMetrics{}
	r.p.Metrics = m
	r.fc.PutSubscription(activeSub(time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second)))
	r.fc.GetSubErr = errors.New("stripe down")

	if err := r.deliver(t, "evt_f", EventSubscriptionUpdated, subObj); err == nil {
		t.Fatal("apply error must surface so Stripe retries")
	}
	if m.failures[EventSubscriptionUpdated] != 1 || len(m.failures) != 1 {
		t.Fatalf("failures = %v, want one %s", m.failures, EventSubscriptionUpdated)
	}
	if e := r.store.Events["evt_f"]; e == nil || e.Processed || e.Note != "get subscription: stripe down" {
		t.Fatalf("event row = %+v", e)
	}

	// Stripe's retry succeeds: no increment.
	r.fc.GetSubErr = nil
	if err := r.deliver(t, "evt_f", EventSubscriptionUpdated, subObj); err != nil {
		t.Fatal(err)
	}
	// Replay of the processed event: no increment.
	if err := r.deliver(t, "evt_f", EventSubscriptionUpdated, subObj); err != nil {
		t.Fatal(err)
	}
	if m.failures[EventSubscriptionUpdated] != 1 {
		t.Fatalf("failures = %v after retry + replay, want still 1", m.failures)
	}

	// A nil Metrics never panics on failure.
	r.p.Metrics = nil
	r.fc.GetSubErr = errors.New("again")
	_ = r.deliver(t, "evt_g", EventInvoicePaid, `{"id":"in_1","customer":"cus_1","subscription":"sub_1"}`)
}

func TestWebhookFailureTypeIsClosedSet(t *testing.T) {
	for _, typ := range HandledEventTypes {
		if webhookFailureType(typ) != typ {
			t.Errorf("%s must keep its own label", typ)
		}
	}
	for _, typ := range []string{"charge.refunded", "", "customer.created"} {
		if webhookFailureType(typ) != "other" {
			t.Errorf("%q must be other", typ)
		}
	}
}
