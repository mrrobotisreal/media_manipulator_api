package notifyoutbox

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// allPayloads is one filled value of every payload type (fake values).
func allPayloads() map[string]any {
	return map[string]any{
		TypeSignup: SignupPayload{Tier: "free", Method: "google", Platform: "android", Country: "BR", TotalUsers: 1234},
		TypeSubscriptionCreated: SubscriptionCreatedPayload{Plan: "pro", Interval: "monthly", AmountCents: 1500, Currency: "eur",
			Country: "DE", ActiveSubscribers: 9, MRRCentsUSD: 12000, MRRCentsEUR: 3000},
		TypePlanChanged:           PlanChangedPayload{FromPlan: "premium", ToPlan: "pro", Interval: "yearly", Direction: DirectionUp, Effective: EffectiveNow},
		TypeSubscriptionCancelled: SubscriptionCancelledPayload{Plan: "premium", Interval: "yearly", AtPeriodEnd: true, ActiveSubscribers: 8},
		TypePaymentFailed:         PaymentFailedPayload{Plan: "pro", Interval: "monthly", Attempt: 2, GraceEndsAt: "2026-11-29T12:00:00Z"},
		TypeBillingWebhookFailed:  BillingWebhookFailedPayload{StripeEventType: "invoice.paid", ErrorClass: ErrorClassDBWrite},
		TypeContactSubmitted:      ContactSubmittedPayload{Topic: "billing", Reference: "ABCD2345EFGH"},
		TypeReviewSubmitted:       ReviewSubmittedPayload{Rating: 4, HasText: true, ConsentPublic: true, Locale: "de", Tool: "caption_translator", Tier: "pro"},
		TypeToolFeedbackReceived:  ToolFeedbackReceivedPayload{Kind: "result", Verdict: "down", Tool: "ai_remove_background", ReasonsCount: 2, HasText: true, Tier: "anonymous"},
	}
}

// ADR AA-0008 / AA-0013: no payload carries an email, name, user id, Stripe
// id, message body or payment detail. Every type in Types has a payload here.
func TestOutboxPayloadsHaveNoPII(t *testing.T) {
	banned := []string{"email", "name", "user_id", "uid", "customer", "subscription_id", "message", "body", "card", "last4", "ip"}
	payloads := allPayloads()
	if len(payloads) != len(Types) {
		t.Fatalf("payload table covers %d of %d types", len(payloads), len(Types))
	}
	for typ, p := range payloads {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		for k, v := range m {
			for _, b := range banned {
				if k == b || strings.Contains(k, b) && b != "ip" {
					t.Errorf("%s: key %q is banned", typ, k)
				}
			}
			if s, ok := v.(string); ok {
				if strings.Contains(s, "@") {
					t.Errorf("%s: value %q looks like an email", typ, s)
				}
				if _, err := uuid.Parse(s); err == nil {
					t.Errorf("%s: value %q is a uuid", typ, s)
				}
			}
		}
		// The struct is the closed field list: every field has a json tag.
		rt := reflect.TypeOf(p)
		for i := 0; i < rt.NumField(); i++ {
			if rt.Field(i).Tag.Get("json") == "" {
				t.Errorf("%s.%s has no json tag", rt.Name(), rt.Field(i).Name)
			}
		}
	}
}

func TestDispatcherBackoffSchedule(t *testing.T) {
	want := []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, time.Hour, time.Hour}
	for i, w := range want {
		if got := Backoff(i + 1); got != w {
			t.Errorf("Backoff(%d) = %v, want %v", i+1, got, w)
		}
	}
	if Backoff(0) != 10*time.Second || Backoff(1000) != time.Hour {
		t.Error("out-of-range attempts must clamp")
	}
}

type recQ struct {
	sql  string
	args []any
	err  error
}

func (q *recQ) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.sql, q.args = sql, args
	return pgconn.CommandTag{}, q.err
}

type recMetrics struct{ writeFails map[string]int }

func (m *recMetrics) NotifyOutboxWriteFailed(t string)        { m.writeFails[t]++ }
func (m *recMetrics) NotifyOutboxDelivered(string, int)       {}
func (m *recMetrics) WorkerSucceeded(string)                  {}
func (m *recMetrics) SetWorkerInterval(string, time.Duration) {}

func TestInsertFillsIDAndCountsFailures(t *testing.T) {
	m := &recMetrics{writeFails: map[string]int{}}
	SetMetrics(m)
	defer SetMetrics(nil)
	q := &recQ{}
	if err := Insert(context.Background(), q, Event{Type: TypeContactSubmitted, Payload: ContactSubmittedPayload{Topic: "bug", Reference: "X"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(q.sql, "INSERT INTO mm_notify_outbox (id, type, occurred_at, test_mode, payload)") {
		t.Errorf("sql = %s", q.sql)
	}
	if _, err := uuid.Parse(q.args[0].(string)); err != nil {
		t.Errorf("id %v is not a uuid", q.args[0])
	}
	if q.args[3] != false || !strings.Contains(q.args[4].(string), `"topic":"bug"`) {
		t.Errorf("args = %v", q.args)
	}
	if err := Insert(context.Background(), q, Event{Type: "nope"}); err == nil {
		t.Error("unknown type must fail")
	}
	q.err = errors.New("db down")
	if err := Insert(context.Background(), q, Event{Type: TypeSignup}); err == nil {
		t.Error("exec error must surface")
	}
	if m.writeFails["other"] != 1 || m.writeFails[TypeSignup] != 1 {
		t.Errorf("write failures = %v", m.writeFails)
	}
}

// MM149/MM150 cross-repo contract: review_submitted carries exactly these keys.
func TestReviewSubmittedPayloadKeys(t *testing.T) {
	raw, _ := json.Marshal(ReviewSubmittedPayload{})
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	want := []string{"consent_public", "has_text", "locale", "rating", "tier", "tool"}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("review_submitted keys = %v, want %v", got, want)
	}
	if TypeReviewSubmitted != "review_submitted" || !IsType(TypeReviewSubmitted) {
		t.Fatal("type string is the MM150 monitor type")
	}
}

// MM164: tool_feedback_received carries exactly the six fields the MM165
// monitor mirrors byte for byte, in this JSON shape.
func TestToolFeedbackReceivedPayloadShape(t *testing.T) {
	raw, err := json.Marshal(ToolFeedbackReceivedPayload{Kind: "result", Verdict: "failed", Tool: "convert", ReasonsCount: 1, HasText: false, Tier: "pro"})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"kind":"result","verdict":"failed","tool":"convert","reasons_count":1,"has_text":false,"tier":"pro"}` {
		t.Fatalf("payload = %s", raw)
	}
	if TypeToolFeedbackReceived != "tool_feedback_received" || !IsType(TypeToolFeedbackReceived) {
		t.Fatal("type string is the MM165 monitor type")
	}
}
