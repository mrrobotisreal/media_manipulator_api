package analyticsemit

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// Mitch's own monitoring crawler ("MMCrawler", MM232).
//
// The crawler's visits must stay out of every real-user number in the
// analytics service and show there as their own segment. The web SDK tags its
// own events; this file is the API's half: server-truth events (job outcomes,
// downloads, quota rejections, …) of a crawler request are marked
// `crawler: "mmcrawler"`, per event, so the analytics service stores them
// is_bot with bot_source = 'mmcrawler'. The analytics service also gives a
// server event the segment of its visitor's client events
// (internal/store/crawlerflag.go there), which covers a crawler this API
// cannot recognise (a real Chrome opened with ?mm_crawler=1 sends no marker
// and no cookie here: the API is cross-origin without credentials).
//
// WHAT THIS NEVER TOUCHES: rate limits, quotas, usage counters, job
// processing, the access log, or any response. Recognition only changes how
// analytics events are labelled.

// CrawlerMMCrawler is the one value of Event.Crawler, matching the analytics
// service's bot_source vocabulary.
const CrawlerMMCrawler = "mmcrawler"

// crawlerParam is the cookie and query parameter name the web SDK documents
// (`?mm_crawler=1`); "1" is the only value that counts.
const crawlerParam = "mm_crawler"

// IsMMCrawler reports whether a request comes from Mitch's monitoring crawler:
// its User-Agent contains "MMCrawler" (case-insensitive; the desktop and the
// iPhone variants both end in `MMCrawler/1.0 (+https://www.media-manipulator.com)`),
// or it carries `mm_crawler=1` as a cookie or a query parameter. Nil-safe.
func IsMMCrawler(r *http.Request) bool {
	if r == nil {
		return false
	}
	if IsMMCrawlerUserAgent(r.Header.Get("User-Agent")) {
		return true
	}
	if ck, err := r.Cookie(crawlerParam); err == nil && strings.TrimSpace(ck.Value) == "1" {
		return true
	}
	if r.URL != nil && strings.TrimSpace(r.URL.Query().Get(crawlerParam)) == "1" {
		return true
	}
	return false
}

// IsMMCrawlerUserAgent is the user-agent half of IsMMCrawler: the substring
// "mmcrawler", case-insensitive. The analytics service
// (ingest.IsMMCrawlerUserAgent) and the web SDK (lib/analytics/crawler.ts)
// apply the same rule.
func IsMMCrawlerUserAgent(ua string) bool {
	return strings.Contains(strings.ToLower(ua), CrawlerMMCrawler)
}

// crawlerMarkTTL is how long a visitor stays marked after its last crawler
// request: long enough for a job created during the visit to finish and emit
// its terminal event, short enough that nothing accumulates.
const crawlerMarkTTL = 24 * time.Hour

// crawlerMarkMax bounds the set. The crawler is one browser a run; a full set
// means something else is sending the marker, and new marks are then skipped
// (the analytics service's visitor inheritance still labels those events).
const crawlerMarkMax = 4096

// crawlerMarks remembers the visitor ids of recent crawler requests.
type crawlerMarks struct {
	mu  sync.Mutex
	m   map[string]time.Time // visitor id → expiry
	now func() time.Time
}

func newCrawlerMarks() *crawlerMarks {
	return &crawlerMarks{m: make(map[string]time.Time), now: time.Now}
}

func (c *crawlerMarks) mark(visitorID string) {
	if c == nil || !validUUID(visitorID) {
		return
	}
	key := strings.ToLower(strings.TrimSpace(visitorID))
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if _, ok := c.m[key]; !ok && len(c.m) >= crawlerMarkMax {
		for k, exp := range c.m {
			if !now.Before(exp) {
				delete(c.m, k)
			}
		}
		if len(c.m) >= crawlerMarkMax {
			return
		}
	}
	c.m[key] = now.Add(crawlerMarkTTL)
}

func (c *crawlerMarks) has(visitorID string) bool {
	if c == nil || visitorID == "" {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(visitorID))
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, ok := c.m[key]
	if !ok {
		return false
	}
	if !c.now().Before(exp) {
		delete(c.m, key)
		return false
	}
	return true
}

// MarkCrawlerRequest remembers the request's visitor when the request is the
// crawler's (IsMMCrawler), so every event Emit later sends for that visitor,
// from this request or a job it started, is marked. A request without a valid
// visitor id is ignored: its server events are never sent anyway
// (skipped_no_identity). Nil-safe; a no-op on a disabled emitter.
func (e *Emitter) MarkCrawlerRequest(r *http.Request, visitorID string) {
	if !e.Enabled() || e.crawlers == nil || !IsMMCrawler(r) {
		return
	}
	e.crawlers.mark(visitorID)
}

// crawlerVisitor reports whether visitorID made a crawler request in the last
// crawlerMarkTTL.
func (e *Emitter) crawlerVisitor(visitorID string) bool {
	return e != nil && e.crawlers.has(visitorID)
}
