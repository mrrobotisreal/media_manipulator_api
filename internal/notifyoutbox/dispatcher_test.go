package notifyoutbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// AA16 dispatcher tests. Every receiver is an httptest server: no real
// external service is ever called.

type dispMetrics struct {
	mu        sync.Mutex
	delivered map[string]int
	successes int
	interval  time.Duration
}

func newDispMetrics() *dispMetrics { return &dispMetrics{delivered: map[string]int{}} }

func (m *dispMetrics) NotifyOutboxWriteFailed(string) {}
func (m *dispMetrics) NotifyOutboxDelivered(o string, n int) {
	m.mu.Lock()
	m.delivered[o] += n
	m.mu.Unlock()
}
func (m *dispMetrics) WorkerSucceeded(string) { m.mu.Lock(); m.successes++; m.mu.Unlock() }
func (m *dispMetrics) SetWorkerInterval(_ string, d time.Duration) {
	m.mu.Lock()
	m.interval = d
	m.mu.Unlock()
}

type receiver struct {
	mu      sync.Mutex
	status  int
	bodies  [][]byte
	headers []http.Header
	delay   time.Duration
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	rc.mu.Lock()
	rc.bodies = append(rc.bodies, b)
	rc.headers = append(rc.headers, r.Header.Clone())
	status, delay := rc.status, rc.delay
	rc.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if r.URL.Path != EventsPath {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"accepted":1}`))
}

var dt0 = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

func row(id, typ string, attempts int) Row {
	return Row{ID: id, Type: typ, OccurredAt: dt0, Payload: json.RawMessage(`{"topic":"bug","reference":"ABCD2345EFGH"}`), Attempts: attempts}
}

func rig(t *testing.T, status int) (*Dispatcher, *FakeStore, *receiver, *dispMetrics, *bytes.Buffer, *time.Time) {
	t.Helper()
	rc := &receiver{status: status}
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)
	now := dt0
	st := NewFakeStore(func() time.Time { return now })
	m := newDispMetrics()
	var logs bytes.Buffer
	d, err := New(st, srv.URL+"/", "test-monitor-key", m, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	d.now = func() time.Time { return now }
	return d, st, rc, m, &logs, &now
}

func TestDispatcherDeliversBatch(t *testing.T) {
	d, st, rc, m, _, _ := rig(t, http.StatusOK)
	for i, id := range []string{"0b3d7c6e-0000-4000-8000-000000000001", "0b3d7c6e-0000-4000-8000-000000000002"} {
		r := row(id, TypeContactSubmitted, 0)
		r.TestMode = i == 1
		st.Add(r, dt0.Add(-time.Second))
	}
	st.Add(row("0b3d7c6e-0000-4000-8000-000000000003", TypeSignup, 0), dt0.Add(time.Hour)) // not due
	if err := d.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rc.bodies) != 1 {
		t.Fatalf("posts = %d", len(rc.bodies))
	}
	h := rc.headers[0]
	if h.Get(KeyHeader) != "test-monitor-key" || h.Get("Content-Type") != "application/json" || h.Get("User-Agent") != UserAgent {
		t.Fatalf("headers = %v", h)
	}
	var body struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(rc.bodies[0], &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Events) != 2 {
		t.Fatalf("body = %s", rc.bodies[0])
	}
	e := body.Events[0]
	if e["id"] != "0b3d7c6e-0000-4000-8000-000000000001" || e["type"] != TypeContactSubmitted ||
		e["occurred_at"] != "2026-11-22T12:00:00Z" || e["test_mode"] != false || body.Events[1]["test_mode"] != true {
		t.Fatalf("event = %v", e)
	}
	if p := e["payload"].(map[string]any); p["topic"] != "bug" || p["reference"] != "ABCD2345EFGH" {
		t.Fatalf("payload = %v", p)
	}
	t.Logf("example request body: %s", rc.bodies[0])
	for _, id := range []string{"0b3d7c6e-0000-4000-8000-000000000001", "0b3d7c6e-0000-4000-8000-000000000002"} {
		if r := st.Get(id); r.DeliveredAt == nil {
			t.Fatalf("%s not delivered", id)
		}
	}
	if st.Get("0b3d7c6e-0000-4000-8000-000000000003").DeliveredAt != nil {
		t.Fatal("a row not yet due was sent")
	}
	if m.delivered[OutcomeDelivered] != 2 || m.successes != 1 {
		t.Fatalf("metrics = %+v", m)
	}
	// An empty pass counts as a success and posts nothing.
	st.Rows = st.Rows[2:]
	st.Rows[0].NextAttemptAt = dt0.Add(time.Hour)
	if err := d.Pass(context.Background()); err != nil || len(rc.bodies) != 1 || m.successes != 2 {
		t.Fatalf("empty pass: err %v posts %d successes %d", err, len(rc.bodies), m.successes)
	}
}

func TestDispatcherBatchCap(t *testing.T) {
	d, st, rc, _, _, _ := rig(t, http.StatusOK)
	for i := 0; i < 25; i++ {
		st.Add(row(strings.Replace("0b3d7c6e-0000-4000-8000-0000000000XX", "XX", string(rune('a'+i/10))+string(rune('0'+i%10)), 1), TypeSignup, 0), dt0)
	}
	_ = d.Pass(context.Background())
	var body struct{ Events []json.RawMessage }
	_ = json.Unmarshal(rc.bodies[0], &body)
	if len(body.Events) != DefaultBatch {
		t.Fatalf("batch = %d, want %d", len(body.Events), DefaultBatch)
	}
}

func TestDispatcherNeverDrops(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized, http.StatusNotFound, http.StatusTooManyRequests} {
		d, st, _, m, logs, now := rig(t, status)
		id := "0b3d7c6e-0000-4000-8000-0000000000aa"
		st.Add(row(id, TypePaymentFailed, 0), dt0)
		// Many failing passes: the row is retried on the backoff schedule for ever.
		for i := 1; i <= 8; i++ {
			r := st.Get(id)
			*now = r.NextAttemptAt
			if err := d.Pass(context.Background()); err == nil {
				t.Fatalf("status %d: pass %d reported success", status, i)
			}
			r = st.Get(id)
			if r == nil || r.DeliveredAt != nil || r.Attempts != i {
				t.Fatalf("status %d pass %d: row = %+v", status, i, r)
			}
			if want := now.Add(Backoff(i)); !r.NextAttemptAt.Equal(want) {
				t.Fatalf("status %d pass %d: next %v want %v", status, i, r.NextAttemptAt, want)
			}
			if r.LastError != "http_"+itoa(status) {
				t.Fatalf("last_error = %q", r.LastError)
			}
			if i == 4 {
				// Passes 1-4 fall inside 10 minutes (0, 10 s, 40 s, 2 m 40 s): one log line.
				if n := strings.Count(logs.String(), "notify outbox:"); n != 1 {
					t.Fatalf("status %d: %d log lines in the first 10 minutes", status, n)
				}
			}
		}
		if len(st.Rows) != 1 || m.successes != 0 || m.delivered[OutcomeRetry] != 8 {
			t.Fatalf("status %d: rows %d successes %d metrics %v", status, len(st.Rows), m.successes, m.delivered)
		}
		// Logs are throttled (at most one per 10 minutes) and never carry the key.
		out := logs.String()
		if strings.Count(out, "notify outbox:") > 5 || strings.Contains(out, "test-monitor-key") {
			t.Fatalf("status %d logs = %s", status, out)
		}
		wantLevel := "level=WARN"
		if status == http.StatusUnauthorized || status == http.StatusNotFound {
			wantLevel = "level=ERROR"
		}
		if !strings.Contains(out, wantLevel) {
			t.Fatalf("status %d: want %s in %s", status, wantLevel, out)
		}
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestDispatcherReceiverAbsent(t *testing.T) {
	// Nothing listening (AA17 not deployed): network class, retried, not dropped.
	st := NewFakeStore(func() time.Time { return dt0 })
	st.Add(row("0b3d7c6e-0000-4000-8000-0000000000bb", TypeSignup, 0), dt0)
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	d, _ := New(st, url, "k", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := d.Pass(context.Background()); err == nil {
		t.Fatal("expected a delivery error")
	}
	if r := st.Get("0b3d7c6e-0000-4000-8000-0000000000bb"); r.Attempts != 1 || r.LastError != "network" || r.DeliveredAt != nil {
		t.Fatalf("row = %+v", r)
	}
	// Timeout class.
	d2, st2, rc, _, _, _ := rig(t, http.StatusOK)
	rc.delay = 300 * time.Millisecond
	d2.Client = &http.Client{Timeout: 50 * time.Millisecond}
	st2.Add(row("0b3d7c6e-0000-4000-8000-0000000000cc", TypeSignup, 0), dt0)
	_ = d2.Pass(context.Background())
	if r := st2.Get("0b3d7c6e-0000-4000-8000-0000000000cc"); r.LastError != "timeout" || r.DeliveredAt != nil {
		t.Fatalf("row = %+v", r)
	}
}

func TestDispatcherDBErrorKeepsRows(t *testing.T) {
	d, st, rc, m, _, _ := rig(t, http.StatusOK)
	st.Add(row("0b3d7c6e-0000-4000-8000-0000000000dd", TypeSignup, 0), dt0)
	st.FailClaim = errors.New("db down")
	if err := d.Pass(context.Background()); err == nil || len(rc.bodies) != 0 || m.successes != 0 {
		t.Fatalf("claim failure: err %v posts %d", err, len(rc.bodies))
	}
	// Delivered but the mark fails: rolled back, the row is re-sent next pass.
	st.FailClaim, st.FailMark = nil, errors.New("db down")
	if err := d.Pass(context.Background()); err == nil {
		t.Fatal("mark failure must surface")
	}
	if r := st.Get("0b3d7c6e-0000-4000-8000-0000000000dd"); r.DeliveredAt != nil {
		t.Fatal("must not be marked")
	}
	st.FailMark = nil
	if err := d.Pass(context.Background()); err != nil || len(rc.bodies) != 2 {
		t.Fatalf("re-send: %v posts %d", err, len(rc.bodies))
	}
}

func TestDispatcherSkipLocked(t *testing.T) {
	for _, want := range []string{"WHERE delivered_at IS NULL AND next_attempt_at <= now()",
		"ORDER BY next_attempt_at, created_at", "LIMIT $1", "FOR UPDATE SKIP LOCKED"} {
		if !strings.Contains(claimSQL, want) {
			t.Errorf("claim SQL missing %q", want)
		}
	}
	if strings.Contains(strings.ToUpper(claimSQL+markDeliveredSQL+markRetrySQL), "DELETE") {
		t.Error("the dispatcher must never delete a row")
	}
	if !strings.Contains(markRetrySQL, "attempts = attempts + 1") || !strings.Contains(markDeliveredSQL, "delivered_at = now()") {
		t.Error("state SQL changed")
	}
	// Two overlapping passes never claim the same row (fake SKIP LOCKED).
	st := NewFakeStore(func() time.Time { return dt0 })
	st.Add(row("0b3d7c6e-0000-4000-8000-0000000000ee", TypeSignup, 0), dt0)
	tx1, _ := st.Begin(context.Background())
	tx2, _ := st.Begin(context.Background())
	a, _ := tx1.Due(context.Background(), 20)
	b, _ := tx2.Due(context.Background(), 20)
	if len(a) != 1 || len(b) != 0 {
		t.Fatalf("claims %d / %d", len(a), len(b))
	}
	_ = tx1.Rollback(context.Background())
	tx3, _ := st.Begin(context.Background())
	if c, _ := tx3.Due(context.Background(), 20); len(c) != 1 {
		t.Fatal("a released row must be claimable again")
	}
}

func TestDispatcherDisabledWithoutKey(t *testing.T) {
	st := NewFakeStore(nil)
	if d, err := New(st, "http://127.0.0.1:1", "  ", nil, nil); d != nil || !errors.Is(err, ErrNoKey) {
		t.Fatalf("New without key = %v, %v", d, err)
	}
	if _, err := New(nil, "http://127.0.0.1:1", "k", nil, nil); !errors.Is(err, ErrNoDB) {
		t.Fatalf("New without store = %v", err)
	}
	d := &Dispatcher{Store: st}
	if err := d.Pass(context.Background()); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Pass without key = %v", err)
	}
}

func TestDispatcherRunStopsAndSetsInterval(t *testing.T) {
	d, _, _, m, _, _ := rig(t, http.StatusOK)
	d.Interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	time.Sleep(35 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.interval != 10*time.Millisecond || m.successes < 2 {
		t.Fatalf("interval %v successes %d", m.interval, m.successes)
	}
	if New := DefaultInterval; New != 5*time.Second || DefaultBatch != 20 || DefaultTimeout != 5*time.Second {
		t.Fatal("dispatcher defaults changed")
	}
}
