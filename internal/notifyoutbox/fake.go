package notifyoutbox

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

// FakeWriter is an in-memory outbox writer for tests in other packages
// (contact handler). It applies Prepare's rules, so a bad type fails like the
// real insert.
type FakeWriter struct {
	mu     sync.Mutex
	Events []Event
	// Payloads are the marshalled payloads, index-aligned with Events.
	Payloads []json.RawMessage
	// Fail makes every insert fail (and be counted) without storing.
	Fail error
}

// Insert records ev.
func (f *FakeWriter) Insert(_ context.Context, ev Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	ev, raw, err := Prepare(ev)
	if err == nil {
		err = f.Fail
	}
	if err != nil {
		RecordWriteFailure(ev.Type)
		return err
	}
	f.Events = append(f.Events, ev)
	f.Payloads = append(f.Payloads, raw)
	return nil
}

// Len returns how many rows were written.
func (f *FakeWriter) Len() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.Events)
}

// FakeRow is one row of FakeStore.
type FakeRow struct {
	Row
	NextAttemptAt time.Time
	DeliveredAt   *time.Time
	LastError     string
}

// FakeStore is an in-memory dispatcher Store with FOR UPDATE SKIP LOCKED
// semantics: a row claimed by an open transaction is invisible to another.
type FakeStore struct {
	mu     sync.Mutex
	Rows   []*FakeRow
	locked map[string]bool
	Now    func() time.Time
	// FailClaim / FailMark inject database errors.
	FailClaim error
	FailMark  error
	Commits   int
}

// NewFakeStore returns an empty FakeStore using clock now (nil = time.Now).
func NewFakeStore(now func() time.Time) *FakeStore {
	if now == nil {
		now = time.Now
	}
	return &FakeStore{locked: map[string]bool{}, Now: now}
}

// Add queues a pending row due at due.
func (f *FakeStore) Add(r Row, due time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Rows = append(f.Rows, &FakeRow{Row: r, NextAttemptAt: due})
}

// Get returns a copy of the row with this id (nil when absent).
func (f *FakeStore) Get(id string) *FakeRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.Rows {
		if r.ID == id {
			cp := *r
			return &cp
		}
	}
	return nil
}

// Begin opens a claim transaction.
func (f *FakeStore) Begin(context.Context) (ClaimTx, error) {
	return &fakeClaimTx{f: f, held: map[string]bool{}}, nil
}

type pendingWrite struct {
	id        string
	delivered bool
	delay     time.Duration
	lastErr   string
}

type fakeClaimTx struct {
	f      *FakeStore
	held   map[string]bool
	writes []pendingWrite
	done   bool
}

func (t *fakeClaimTx) Due(_ context.Context, limit int) ([]Row, error) {
	f := t.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailClaim != nil {
		return nil, f.FailClaim
	}
	now := f.Now()
	var out []Row
	for _, r := range f.Rows {
		if len(out) >= limit {
			break
		}
		if r.DeliveredAt != nil || r.NextAttemptAt.After(now) || f.locked[r.ID] {
			continue
		}
		f.locked[r.ID] = true
		t.held[r.ID] = true
		out = append(out, r.Row)
	}
	return out, nil
}

func (t *fakeClaimTx) MarkDelivered(_ context.Context, ids []string) error {
	if t.f.FailMark != nil {
		return t.f.FailMark
	}
	for _, id := range ids {
		t.writes = append(t.writes, pendingWrite{id: id, delivered: true})
	}
	return nil
}

func (t *fakeClaimTx) MarkRetry(_ context.Context, id string, delay time.Duration, lastErr string) error {
	if t.f.FailMark != nil {
		return t.f.FailMark
	}
	t.writes = append(t.writes, pendingWrite{id: id, delay: delay, lastErr: lastErr})
	return nil
}

func (t *fakeClaimTx) release() {
	for id := range t.held {
		delete(t.f.locked, id)
	}
	t.done = true
}

func (t *fakeClaimTx) Commit(context.Context) error {
	f := t.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.done {
		return errors.New("tx closed")
	}
	now := f.Now()
	for _, w := range t.writes {
		for _, r := range f.Rows {
			if r.ID != w.id {
				continue
			}
			if w.delivered {
				at := now
				r.DeliveredAt = &at
			} else {
				r.Attempts++
				r.NextAttemptAt = now.Add(w.delay)
				r.LastError = w.lastErr
			}
		}
	}
	f.Commits++
	t.release()
	return nil
}

func (t *fakeClaimTx) Rollback(context.Context) error {
	f := t.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if !t.done {
		t.release()
	}
	return nil
}
