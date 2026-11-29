package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// fakePublicStats is the store fake: n is returned (or err), calls counts hits,
// gate (when set) blocks each call until closed.
type fakePublicStats struct {
	enabled bool
	mu      sync.Mutex
	n       int64
	err     error
	calls   atomic.Int32
	gate    chan struct{}
}

func (f *fakePublicStats) Enabled() bool { return f.enabled }

func (f *fakePublicStats) PublicJobsCompleted(context.Context) (int64, error) {
	f.calls.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n, f.err
}

func (f *fakePublicStats) set(n int64, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n, f.err = n, err
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newTestPublicStats(src PublicStatsSource) (*PublicStatsHandler, *fakeClock, *gin.Engine) {
	gin.SetMode(gin.TestMode)
	clk := &fakeClock{t: time.Date(2026, 11, 28, 12, 0, 0, 0, time.FixedZone("MST", -7*3600))}
	h := NewPublicStatsHandler(src, nil)
	h.now = clk.now
	r := gin.New()
	h.Register(r.Group("/api"))
	return h, clk, r
}

func statsGet(t *testing.T, r *gin.Engine) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/stats/public", nil))
	return w
}

func TestPublicStats_ReturnsStoreSumWithHeader(t *testing.T) {
	src := &fakePublicStats{enabled: true, n: 649 + 12}
	_, _, r := newTestPublicStats(src)
	w := statsGet(t, r)
	if w.Code != http.StatusOK {
		t.Fatalf("code %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "public, max-age=30" {
		t.Fatalf("Cache-Control = %q", got)
	}
	want := `{"jobsCompleted":661,"asOf":"2026-11-28T19:00:00Z"}`
	if w.Body.String() != want {
		t.Fatalf("body %s, want %s", w.Body.String(), want)
	}
}

func TestPublicStats_CachesWithinTTL(t *testing.T) {
	src := &fakePublicStats{enabled: true, n: 10}
	_, clk, r := newTestPublicStats(src)
	statsGet(t, r)
	src.set(11, nil)
	clk.t = clk.t.Add(29 * time.Second)
	w := statsGet(t, r)
	if src.calls.Load() != 1 {
		t.Fatalf("second call within TTL hit the store (%d calls)", src.calls.Load())
	}
	var body PublicStatsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.JobsCompleted != 10 {
		t.Fatalf("cached value %d, want 10", body.JobsCompleted)
	}
	clk.t = clk.t.Add(2 * time.Second) // 31 s after the first read
	w = statsGet(t, r)
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if src.calls.Load() != 2 || body.JobsCompleted != 11 {
		t.Fatalf("after TTL: calls %d value %d, want 2 / 11", src.calls.Load(), body.JobsCompleted)
	}
}

func TestPublicStats_SingleFlight(t *testing.T) {
	src := &fakePublicStats{enabled: true, n: 5, gate: make(chan struct{})}
	_, _, r := newTestPublicStats(src)
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = statsGet(t, r).Code
		}(i)
	}
	// Let the goroutines pile onto the one flight, then release it.
	deadline := time.Now().Add(2 * time.Second)
	for src.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(src.gate)
	wg.Wait()
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("concurrent misses made %d store calls, want 1", n)
	}
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("request %d: code %d", i, c)
		}
	}
}

func TestPublicStats_StaleOnError(t *testing.T) {
	src := &fakePublicStats{enabled: true, n: 42}
	_, clk, r := newTestPublicStats(src)
	first := statsGet(t, r).Body.String()
	src.set(0, errors.New("db down"))
	clk.t = clk.t.Add(time.Minute)
	w := statsGet(t, r)
	if w.Code != http.StatusOK || w.Body.String() != first {
		t.Fatalf("stale-on-error: %d %s, want 200 %s", w.Code, w.Body.String(), first)
	}
	if w.Header().Get("Cache-Control") != "public, max-age=30" {
		t.Fatal("stale answer lost its Cache-Control")
	}
	// The DB recovers: the next read refreshes.
	src.set(43, nil)
	w = statsGet(t, r)
	var body PublicStatsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.JobsCompleted != 43 {
		t.Fatalf("after recovery %d, want 43", body.JobsCompleted)
	}
}

func TestPublicStats_ErrorWithNoValueIs503(t *testing.T) {
	src := &fakePublicStats{enabled: true, err: errors.New("dial tcp 10.0.0.1:5432: secret")}
	_, _, r := newTestPublicStats(src)
	w := statsGet(t, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code %d", w.Code)
	}
	if w.Body.String() != `{"error":"stats_unavailable"}` {
		t.Fatalf("body leaks or changed: %s", w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("a 503 must not be cached publicly")
	}
}

func TestPublicStats_DisabledStoreIs503(t *testing.T) {
	for name, src := range map[string]PublicStatsSource{
		"disabled": &fakePublicStats{enabled: false, n: 7},
		"nil":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, r := newTestPublicStats(src)
			w := statsGet(t, r)
			if w.Code != http.StatusServiceUnavailable || w.Body.String() != `{"error":"stats_unavailable"}` {
				t.Fatalf("got %d %s", w.Code, w.Body.String())
			}
		})
	}
}
