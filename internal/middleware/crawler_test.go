package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/mrrobotisreal/media_manipulator_api/internal/analyticsemit"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// ledgerStore is an in-memory usage ledger: what RequireQuota increments.
type ledgerStore struct {
	mu    sync.Mutex
	usage map[string]int64
}

func (s *ledgerStore) Enabled() bool { return true }
func (s *ledgerStore) UserByFirebaseUID(context.Context, string) (*models.User, error) {
	return nil, nil
}
func (s *ledgerStore) IncrementUsage(_ context.Context, kind models.UsageSubjectKind, key, metric string, _ time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := string(kind) + "|" + key + "|" + metric
	s.usage[k]++
	return s.usage[k], nil
}
func (s *ledgerStore) DecrementUsage(_ context.Context, kind models.UsageSubjectKind, key, metric string, _ time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := string(kind) + "|" + key + "|" + metric
	if s.usage[k] > 0 {
		s.usage[k]--
	}
	return s.usage[k], nil
}

// TestCrawlerMarkLeavesQuotaAlone (MM232): the crawler's requests spend the
// same allowance, get the same quota headers and hit the same 429 as anyone
// else's. CrawlerMark only labels analytics events. The router is the
// production order for these two (CrawlerMark, then the quota gate), with a
// live emitter so the mark really runs.
func TestCrawlerMarkLeavesQuotaAlone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	defer sink.Close()
	emitter := analyticsemit.New(&config.Config{
		AnalyticsIngestURL: sink.URL, AnalyticsServerKey: "mms_test", AnalyticsEmitFlush: 10 * time.Millisecond,
	}, nil, nil)
	defer emitter.Close(time.Second)
	if !emitter.Enabled() {
		t.Fatal("the emitter must be live for this test")
	}

	registry := tiers.New(config.Load())
	anonLimit := limitFor(registry.For(tiers.TierAnonymous), models.MetricOps)
	if anonLimit <= 0 {
		t.Fatalf("anonymous ops limit %d; the test needs a counted tier", anonLimit)
	}

	run := func(t *testing.T, ua string, cookie bool) (codes []int, headers []http.Header, used int64) {
		t.Helper()
		store := &ledgerStore{usage: map[string]int64{}}
		r := gin.New()
		r.Use(CrawlerMark(emitter))
		r.POST("/api/upload", RequireQuota(QuotaConfig{Store: store, Registry: registry, Enabled: true}, models.MetricOps),
			func(c *gin.Context) { c.Status(http.StatusAccepted) })
		session, visitor := uuid.NewString(), uuid.NewString()
		for i := int64(0); i < anonLimit+1; i++ {
			req := httptest.NewRequest(http.MethodPost, "/api/upload", nil)
			req.Header.Set("User-Agent", ua)
			req.Header.Set("X-MM-Session-ID", session)
			req.Header.Set("X-MM-Visitor-ID", visitor)
			if cookie {
				req.AddCookie(&http.Cookie{Name: "mm_crawler", Value: "1"})
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			codes = append(codes, w.Code)
			h := w.Header().Clone()
			h.Del("Date")
			h.Del(HeaderQuotaReset) // wall-clock derived
			headers = append(headers, h)
		}
		return codes, headers, store.usage["session|"+session+"|"+models.MetricOps]
	}

	plainCodes, plainHeaders, plainUsed := run(t, "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Safari/537.36", false)
	for name, tc := range map[string]struct {
		ua     string
		cookie bool
	}{
		"MMCrawler UA":      {"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Safari/537.36 MMCrawler/1.0 (+https://www.media-manipulator.com)", false},
		"mm_crawler cookie": {"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Safari/537.36", true},
	} {
		codes, headers, used := run(t, tc.ua, tc.cookie)
		if used != plainUsed {
			t.Errorf("%s: ledger used %d, a person's identical requests used %d", name, used, plainUsed)
		}
		for i := range codes {
			if codes[i] != plainCodes[i] {
				t.Errorf("%s: request %d status %d, a person's got %d", name, i, codes[i], plainCodes[i])
			}
			for _, h := range []string{HeaderQuotaLimit, HeaderQuotaRemaining, HeaderTier, HeaderQuotaMetric} {
				if headers[i].Get(h) != plainHeaders[i].Get(h) {
					t.Errorf("%s: request %d %s=%q, a person's %q", name, i, h, headers[i].Get(h), plainHeaders[i].Get(h))
				}
			}
		}
	}
	if plainCodes[len(plainCodes)-1] != http.StatusTooManyRequests {
		t.Errorf("the request past the allowance must be a 429 for everyone, got %d", plainCodes[len(plainCodes)-1])
	}
}
