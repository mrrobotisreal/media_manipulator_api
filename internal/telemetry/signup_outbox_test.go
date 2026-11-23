package telemetry

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
)

// fakeSavepoint records what the sign-up outbox write does on its SAVEPOINT.
type fakeSavepoint struct {
	total      int64
	countErr   error
	execErr    error
	execSQL    []string
	execArgs   [][]any
	committed  bool
	rolledBack bool
}

type fakeRow struct {
	v   int64
	err error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*(dest[0].(*int64)) = r.v
	return nil
}

func (f *fakeSavepoint) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.execSQL, f.execArgs = append(f.execSQL, sql), append(f.execArgs, args)
	return pgconn.CommandTag{}, f.execErr
}

func (f *fakeSavepoint) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if sql != totalUsersQuery {
		return fakeRow{err: errors.New("unexpected query " + sql)}
	}
	return fakeRow{v: f.total, err: f.countErr}
}

func (f *fakeSavepoint) Commit(context.Context) error   { f.committed = true; return nil }
func (f *fakeSavepoint) Rollback(context.Context) error { f.rolledBack = true; return nil }

func signupBuilder(got *int64) SignupOutboxBuilder {
	return func(u *models.User, total int64) notifyoutbox.Event {
		*got = total
		return notifyoutbox.Event{Type: notifyoutbox.TypeSignup, OccurredAt: time.Now(),
			Payload: notifyoutbox.SignupPayload{Tier: u.Tier, Method: "google", Platform: "web", TotalUsers: total}}
	}
}

func TestSignupOutboxOnCreateOnly(t *testing.T) {
	s := &Store{Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}
	u := &models.User{ID: "11111111-1111-4111-8111-111111111111", Tier: "free", Email: "a@example.com"}
	for _, created := range []bool{false, true} {
		sp := &fakeSavepoint{total: 42}
		began := false
		begin := func(context.Context) (savepointTx, error) { began = true; return sp, nil }
		var total int64
		s.signupOutboxAfterUpsert(context.Background(), created, begin, u, signupBuilder(&total))
		if began != created {
			t.Fatalf("created=%v: savepoint opened=%v", created, began)
		}
		if !created {
			continue
		}
		if total != 42 || !sp.committed || sp.rolledBack || len(sp.execSQL) != 1 ||
			!strings.Contains(sp.execSQL[0], "INSERT INTO mm_notify_outbox") {
			t.Fatalf("sp = %+v total %d", sp, total)
		}
		payload := sp.execArgs[0][4].(string)
		if sp.execArgs[0][1] != notifyoutbox.TypeSignup || sp.execArgs[0][3] != false ||
			!strings.Contains(payload, `"total_users":42`) || strings.Contains(payload, "@") || strings.Contains(payload, u.ID) {
			t.Fatalf("args = %v", sp.execArgs[0])
		}
	}
	// A nil builder writes nothing.
	s.signupOutboxAfterUpsert(context.Background(), true, func(context.Context) (savepointTx, error) {
		t.Fatal("no builder must not open a savepoint")
		return nil, nil
	}, u, nil)
}

type countingMetrics struct{ fails map[string]int }

func (m *countingMetrics) NotifyOutboxWriteFailed(t string)        { m.fails[t]++ }
func (m *countingMetrics) NotifyOutboxDelivered(string, int)       {}
func (m *countingMetrics) WorkerSucceeded(string)                  {}
func (m *countingMetrics) SetWorkerInterval(string, time.Duration) {}

func TestSignupOutboxFailureDoesNotFailSync(t *testing.T) {
	var logs bytes.Buffer
	s := &Store{Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	m := &countingMetrics{fails: map[string]int{}}
	notifyoutbox.SetMetrics(m)
	defer notifyoutbox.SetMetrics(nil)
	u := &models.User{ID: "11111111-1111-4111-8111-111111111111", Tier: "free", Email: "a@example.com", DisplayName: "Ada"}
	for name, sp := range map[string]*fakeSavepoint{
		"insert": {execErr: errors.New("relation mm_notify_outbox does not exist")},
		"count":  {countErr: errors.New("timeout")},
	} {
		var total int64
		// The helper returns nothing: the account row's transaction carries on.
		s.signupOutboxAfterUpsert(context.Background(), true, func(context.Context) (savepointTx, error) { return sp, nil }, u, signupBuilder(&total))
		if !sp.rolledBack || sp.committed {
			t.Fatalf("%s: must roll back to the savepoint, sp = %+v", name, sp)
		}
	}
	if m.fails[notifyoutbox.TypeSignup] != 2 {
		t.Fatalf("write failures = %v, want signup counted once per failure", m.fails)
	}
	if out := logs.String(); !strings.Contains(out, "account kept") || strings.Contains(out, "a@example.com") ||
		strings.Contains(out, "Ada") || strings.Contains(out, u.ID) {
		t.Fatalf("log = %s", out)
	}
	// The savepoint itself cannot be opened: still swallowed and counted.
	s.signupOutboxAfterUpsert(context.Background(), true, func(context.Context) (savepointTx, error) {
		return nil, errors.New("conn busy")
	}, u, signupBuilder(new(int64)))
	if m.fails[notifyoutbox.TypeSignup] != 3 {
		t.Fatalf("write failures = %v", m.fails)
	}
}

func TestUpsertUserWithOutboxNoStore(t *testing.T) {
	s := &Store{}
	if _, created, err := s.UpsertUserWithOutbox(context.Background(), UserSyncInput{FirebaseUID: "uid"}, nil); err != ErrNoStore || created {
		t.Fatalf("no pool: created=%v err=%v", created, err)
	}
	if err := s.WithTx(context.Background(), nil); err != ErrNoStore {
		t.Fatalf("WithTx no pool: %v", err)
	}
}

// AA16: the billing transaction's SQL keeps its two properties.
func TestBillingTxQueries(t *testing.T) {
	if !strings.HasSuffix(strings.TrimSpace(lockUserQuery), "FOR NO KEY UPDATE") {
		t.Error("LockUser must take a FOR NO KEY UPDATE row lock")
	}
	// FOR NO KEY UPDATE is only safe while no billing statement writes the
	// referenced key, mm_users.id.
	for _, q := range []string{setStripeCustomerQuery, updateSubscriptionStateQuery, setBillingCurrencyQuery, setUserTierQuery} {
		set := q[strings.Index(q, "SET"):strings.Index(q, "WHERE")]
		if strings.Contains(" "+strings.ReplaceAll(set, ",", " ")+" ", " id =") {
			t.Errorf("a billing statement writes mm_users.id: %s", q)
		}
	}
	for _, want := range []string{"stripe_subscription_id IS NOT NULL", "subscription_status IN ('active', 'trialing', 'past_due')",
		"WHEN tier = 'pro' THEN 'pro' ELSE 'premium'", "WHEN billing_currency = 'eur' THEN 'eur' ELSE 'usd'", "GROUP BY 1, 2, 3"} {
		if !strings.Contains(billingTotalsQuery, want) {
			t.Errorf("billing totals query missing %q", want)
		}
	}
	// The tier write and its audit row are the same statements on both paths.
	if !strings.Contains(setUserTierQuery, "UPDATE mm_users") || !strings.Contains(tierGrantAuditQuery, "INSERT INTO mm_tier_grants") {
		t.Error("tier write queries changed")
	}
}
