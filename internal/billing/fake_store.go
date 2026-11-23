package billing

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
)

// TierWrite records one SetUserTier call.
type TierWrite struct {
	FirebaseUID, Tier, Source, GrantedBy, Reason string
	ExpiresAt                                    *time.Time
}

// FakeStore is an in-memory billing Store for tests. It enforces the same
// idempotency contract as mm_billing_events.
type FakeStore struct {
	mu          sync.Mutex
	Users       map[string]*models.User // by mm_users.id
	Events      map[string]*FakeEvent
	TierWrites  []TierWrite
	FailSetTier error
	FailCount   error
	// CurrencyWrites counts SetBillingCurrency calls (MM69).
	CurrencyWrites int

	// AA16 transaction seam. Outbox holds committed mm_notify_outbox rows.
	Outbox []notifyoutbox.Event
	// FailOutbox / FailTotals fail InsertOutbox / BillingTotals inside a tx.
	FailOutbox error
	FailTotals error
	// TxLog records "tx<n>:<Method>" for every call made through a TxStore,
	// so a test can assert which transaction a call ran in.
	TxLog []string
	// Commits / Rollbacks count finished transactions.
	Commits, Rollbacks int
	txSeq              int
}

// FakeEvent mirrors a mm_billing_events row.
type FakeEvent struct {
	Type      string
	Processed bool
	Note      string
	UserID    string
	SubID     string
}

// NewFakeStore returns an empty FakeStore.
func NewFakeStore(users ...*models.User) *FakeStore {
	f := &FakeStore{Users: map[string]*models.User{}, Events: map[string]*FakeEvent{}}
	for _, u := range users {
		f.Users[u.ID] = u
	}
	return f
}

func (f *FakeStore) find(match func(*models.User) bool) *models.User {
	for _, u := range f.Users {
		if match(u) {
			cp := *u
			return &cp
		}
	}
	return nil
}

func (f *FakeStore) UserByFirebaseUID(_ context.Context, uid string) (*models.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.find(func(u *models.User) bool { return u.FirebaseUID == uid }), nil
}

func (f *FakeStore) UserByID(_ context.Context, id string) (*models.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.find(func(u *models.User) bool { return u.ID == id }), nil
}

func (f *FakeStore) UserByStripeCustomer(_ context.Context, cus string) (*models.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.find(func(u *models.User) bool { return u.StripeCustomerID == cus }), nil
}

func (f *FakeStore) SetStripeCustomer(_ context.Context, userID, cus string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.Users[userID]
	if u == nil {
		return "", errors.New("no such user")
	}
	if u.StripeCustomerID == "" {
		u.StripeCustomerID = cus
	}
	return u.StripeCustomerID, nil
}

func (f *FakeStore) UpdateSubscriptionState(_ context.Context, userID, subID, status, interval string, cancel bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.Users[userID]
	if u == nil {
		return errors.New("no such user")
	}
	u.StripeSubscriptionID, u.SubscriptionStatus, u.BillingInterval, u.CancelAtPeriodEnd = subID, status, interval, cancel
	return nil
}

// SetBillingCurrency mirrors the subscription currency (MM69).
func (f *FakeStore) SetBillingCurrency(_ context.Context, userID, currency string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.Users[userID]
	if u == nil {
		return errors.New("no such user")
	}
	f.CurrencyWrites++
	u.BillingCurrency = currency
	return nil
}

func (f *FakeStore) SetUserTier(_ context.Context, uid, tier, source, by, reason string, exp *time.Time) (*models.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailSetTier != nil {
		return nil, f.FailSetTier
	}
	f.TierWrites = append(f.TierWrites, TierWrite{uid, tier, source, by, reason, exp})
	for _, u := range f.Users {
		if u.FirebaseUID == uid {
			u.Tier, u.TierSource, u.TierExpiresAt = tier, source, exp
			cp := *u
			return &cp, nil
		}
	}
	return nil, errors.New("no such user")
}

func (f *FakeStore) InsertBillingEvent(_ context.Context, id, typ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e, ok := f.Events[id]; ok {
		return e.Processed, nil
	}
	f.Events[id] = &FakeEvent{Type: typ}
	return false, nil
}

func (f *FakeStore) MarkBillingEvent(_ context.Context, id string, processed bool, note string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.Events[id]
	if e == nil {
		return errors.New("no such event")
	}
	e.Processed, e.Note = processed, note
	return nil
}

func (f *FakeStore) AttributeBillingEvent(_ context.Context, id, userID, subID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.Events[id]
	if e == nil {
		return errors.New("no such event")
	}
	e.UserID, e.SubID = userID, subID
	return nil
}

func (f *FakeStore) CountPaidPeriods(_ context.Context, userID, subID string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailCount != nil {
		return 0, f.FailCount
	}
	n := 0
	for _, e := range f.Events {
		if e.Type == "invoice.paid" && e.Processed && e.UserID == userID && e.SubID == subID {
			n++
		}
	}
	return n, nil
}

// User returns a copy of the stored user (test helper).
func (f *FakeStore) User(id string) *models.User {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u := f.Users[id]; u != nil {
		cp := *u
		return &cp
	}
	return nil
}

// fakeSnapshot is everything a rolled-back transaction must restore.
type fakeSnapshot struct {
	users          map[string]models.User
	events         map[string]FakeEvent
	tierWrites     int
	currencyWrites int
	outbox         int
}

func (f *FakeStore) snapshot() fakeSnapshot {
	sn := fakeSnapshot{users: map[string]models.User{}, events: map[string]FakeEvent{},
		tierWrites: len(f.TierWrites), currencyWrites: f.CurrencyWrites, outbox: len(f.Outbox)}
	for id, u := range f.Users {
		sn.users[id] = *u
	}
	for id, e := range f.Events {
		sn.events[id] = *e
	}
	return sn
}

func (f *FakeStore) restore(sn fakeSnapshot) {
	f.Users = map[string]*models.User{}
	for id, u := range sn.users {
		cp := u
		f.Users[id] = &cp
	}
	f.Events = map[string]*FakeEvent{}
	for id, e := range sn.events {
		cp := e
		f.Events[id] = &cp
	}
	f.TierWrites = f.TierWrites[:sn.tierWrites]
	f.CurrencyWrites = sn.currencyWrites
	f.Outbox = f.Outbox[:sn.outbox]
}

// WithTx runs fn against a TxStore and restores every write fn made when it
// returns an error (rollback), like the Postgres transaction.
func (f *FakeStore) WithTx(ctx context.Context, fn func(tx TxStore) error) error {
	f.mu.Lock()
	f.txSeq++
	tx := &fakeTx{f: f, id: f.txSeq}
	sn := f.snapshot()
	f.mu.Unlock()
	err := fn(tx)
	f.mu.Lock()
	defer f.mu.Unlock()
	tx.closed = true
	if err != nil {
		f.restore(sn)
		f.Rollbacks++
		return err
	}
	f.Commits++
	return nil
}

// OutboxOf returns the committed outbox rows of one type (test helper).
func (f *FakeStore) OutboxOf(typ string) []notifyoutbox.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []notifyoutbox.Event
	for _, e := range f.Outbox {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

// fakeTx is the in-memory TxStore: writes go straight to the store and
// WithTx undoes them on rollback.
type fakeTx struct {
	f      *FakeStore
	id     int
	closed bool
}

func (t *fakeTx) log(method string) {
	t.f.mu.Lock()
	t.f.TxLog = append(t.f.TxLog, fmt.Sprintf("tx%d:%s", t.id, method))
	t.f.mu.Unlock()
}

func (t *fakeTx) LockUser(ctx context.Context, userID string) (*models.User, error) {
	t.log("LockUser")
	return t.f.UserByID(ctx, userID)
}

func (t *fakeTx) SetStripeCustomer(ctx context.Context, userID, customerID string) (string, error) {
	t.log("SetStripeCustomer")
	return t.f.SetStripeCustomer(ctx, userID, customerID)
}

func (t *fakeTx) UpdateSubscriptionState(ctx context.Context, userID, subID, status, interval string, cancel bool) error {
	t.log("UpdateSubscriptionState")
	return t.f.UpdateSubscriptionState(ctx, userID, subID, status, interval, cancel)
}

func (t *fakeTx) SetBillingCurrency(ctx context.Context, userID, currency string) error {
	t.log("SetBillingCurrency")
	return t.f.SetBillingCurrency(ctx, userID, currency)
}

func (t *fakeTx) SetUserTier(ctx context.Context, uid, tier, source, by, reason string, exp *time.Time) (*models.User, error) {
	t.log("SetUserTier")
	return t.f.SetUserTier(ctx, uid, tier, source, by, reason, exp)
}

func (t *fakeTx) AttributeBillingEvent(ctx context.Context, id, userID, subID string) error {
	t.log("AttributeBillingEvent")
	return t.f.AttributeBillingEvent(ctx, id, userID, subID)
}

func (t *fakeTx) MarkBillingEvent(ctx context.Context, id string, processed bool, note string) error {
	t.log("MarkBillingEvent")
	return t.f.MarkBillingEvent(ctx, id, processed, note)
}

func (t *fakeTx) InsertOutbox(_ context.Context, ev notifyoutbox.Event) error {
	t.log("InsertOutbox")
	ev, _, err := notifyoutbox.Prepare(ev)
	if err != nil {
		return err
	}
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	if t.f.FailOutbox != nil {
		return t.f.FailOutbox
	}
	for _, e := range t.f.Outbox {
		if e.ID == ev.ID {
			return nil // ON CONFLICT (id) DO NOTHING
		}
	}
	t.f.Outbox = append(t.f.Outbox, ev)
	return nil
}

// BillingTotals mirrors the Postgres query: subscribers with a subscription
// id and status active, trialing or past_due, by plan (tier pro, else
// premium), interval and currency (usd when unset).
func (t *fakeTx) BillingTotals(context.Context) (Totals, error) {
	t.log("BillingTotals")
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	if t.f.FailTotals != nil {
		return Totals{}, t.f.FailTotals
	}
	idx := map[SubscriberGroup]int64{}
	for _, u := range t.f.Users {
		if u.StripeSubscriptionID == "" {
			continue
		}
		switch u.SubscriptionStatus {
		case StatusActive, StatusTrialing, StatusPastDue:
		default:
			continue
		}
		g := SubscriberGroup{Plan: TierPremium, Interval: u.BillingInterval, Currency: CurrencyUSD}
		if u.Tier == TierPro {
			g.Plan = TierPro
		}
		if u.BillingCurrency == CurrencyEUR {
			g.Currency = CurrencyEUR
		}
		idx[g]++
	}
	var out Totals
	for g, n := range idx {
		g.Count = n
		out.Groups = append(out.Groups, g)
	}
	return out, nil
}

var (
	_ Store   = (*FakeStore)(nil)
	_ TxStore = (*fakeTx)(nil)
)
