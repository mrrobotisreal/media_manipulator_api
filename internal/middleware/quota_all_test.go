package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// allOrNothingStore is a real counter per (subject, metric), so the all-or-nothing
// spender's increments and refunds can be read back.
type allOrNothingStore struct {
	mu      sync.Mutex
	counts  map[string]int64
	failAt  int // the Nth IncrementUsage call fails (1-based); 0 = never
	calls   int
	refunds int
}

func (s *allOrNothingStore) Enabled() bool { return true }
func (s *allOrNothingStore) UserByFirebaseUID(context.Context, string) (*models.User, error) {
	return nil, nil
}
func (s *allOrNothingStore) IncrementUsage(_ context.Context, _ models.UsageSubjectKind, key, metric string, _ time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.failAt > 0 && s.calls == s.failAt {
		return 0, errors.New("db down")
	}
	if s.counts == nil {
		s.counts = map[string]int64{}
	}
	s.counts[key+"|"+metric]++
	return s.counts[key+"|"+metric], nil
}
func (s *allOrNothingStore) DecrementUsage(_ context.Context, _ models.UsageSubjectKind, key, metric string, _ time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refunds++
	if s.counts[key+"|"+metric] > 0 {
		s.counts[key+"|"+metric]--
	}
	return s.counts[key+"|"+metric], nil
}
func (s *allOrNothingStore) used(session string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[session+"|"+models.MetricAIOps]
}

// allRouter: DeferQuota, then a handler that spends n AI jobs all or nothing
// and answers with `status`.
func allRouter(store QuotaStore, n, status int) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	cfg := QuotaConfig{Store: store, Registry: tiers.New(config.Load()), Enabled: true, IPHashSecret: []byte("s")}
	r.Use(TierContext(TierConfig{Store: store, Registry: cfg.Registry}, true))
	r.POST("/x", DeferQuota(cfg), func(c *gin.Context) {
		if !SpendDeferredQuotaAll(c, models.MetricAIOps, n) {
			return
		}
		c.JSON(status, gin.H{"charged": len(QuotaChargesOf(c))})
	})
	return r
}

func postAll(r *gin.Engine, session string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.Header.Set("X-MM-Session-ID", session)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// Anonymous has 3 AI jobs a day by default (config.Load): a 2-unit run fits,
// a second 2-unit run does not, and it leaves the count where it was.
func TestSpendDeferredQuotaAllIsAllOrNothing(t *testing.T) {
	store := &allOrNothingStore{}
	r := allRouter(store, 2, http.StatusAccepted)

	if w := postAll(r, "s1"); w.Code != http.StatusAccepted {
		t.Fatalf("first run: %d %s", w.Code, w.Body.String())
	}
	if got := store.used("s1"); got != 2 {
		t.Fatalf("after the first run used = %d, want 2", got)
	}

	w := postAll(r, "s1")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("second run: %d, want 429", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["error"] != "quota_exceeded" || body["needed"] != float64(2) || body["used"] != float64(2) || body["limit"] != float64(3) {
		t.Fatalf("429 body = %v", body)
	}
	if got := store.used("s1"); got != 2 {
		t.Fatalf("a refused run left used = %d, want 2 (nothing kept)", got)
	}
	if w.Header().Get(HeaderQuotaRemaining) != "1" {
		t.Fatalf("remaining header = %q, want 1", w.Header().Get(HeaderQuotaRemaining))
	}
}

// A refusal after the spend (any 4xx/5xx) gives every unit back.
func TestSpendDeferredQuotaAllRefundsOnRejection(t *testing.T) {
	store := &allOrNothingStore{}
	r := allRouter(store, 3, http.StatusBadRequest)
	if w := postAll(r, "s2"); w.Code != http.StatusBadRequest {
		t.Fatalf("got %d", w.Code)
	}
	if got := store.used("s2"); got != 0 {
		t.Fatalf("used after a 400 = %d, want 0", got)
	}
}

// A store error fails open, as RequireQuota does.
func TestSpendDeferredQuotaAllFailsOpen(t *testing.T) {
	store := &allOrNothingStore{failAt: 2}
	r := allRouter(store, 3, http.StatusAccepted)
	if w := postAll(r, "s3"); w.Code != http.StatusAccepted {
		t.Fatalf("got %d, want the request to proceed", w.Code)
	}
}

// Without DeferQuota (quota off, test routers) it is a no-op.
func TestSpendDeferredQuotaAllWithoutSpender(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	if !SpendDeferredQuotaAll(c, models.MetricAIOps, 5) || QuotaChargesOf(c) != nil {
		t.Fatal("expected a no-op that proceeds")
	}
}

// QuotaCharges.Refund gives each unit back once.
func TestQuotaChargesRefundOnce(t *testing.T) {
	store := &refundStore{}
	qs := QuotaCharges{{store: store, Day: time.Now()}, {store: store, Day: time.Now()}}
	if !qs.Refund("x") || qs.Refund("x") {
		t.Fatal("first refund should report true, the second false")
	}
	if store.decs != 2 {
		t.Fatalf("decrements = %d, want 2", store.decs)
	}
}
