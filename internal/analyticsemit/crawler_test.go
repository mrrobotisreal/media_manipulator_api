package analyticsemit

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
)

// MM232: Mitch's own monitoring crawler. The two user agents are the ones he
// gave (desktop Chrome and the iPhone variant, same suffix).
const (
	mmCrawlerDesktopUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Safari/537.36 MMCrawler/1.0 (+https://www.media-manipulator.com)"
	mmCrawlerIPhoneUA  = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1 MMCrawler/1.0 (+https://www.media-manipulator.com)"
	ordinaryChromeUA   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Safari/537.36"
)

func TestIsMMCrawler(t *testing.T) {
	req := func(ua, target string, cookie *http.Cookie) *http.Request {
		r := httptest.NewRequest(http.MethodPost, target, nil)
		if ua != "" {
			r.Header.Set("User-Agent", ua)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		return r
	}
	for name, tc := range map[string]struct {
		r    *http.Request
		want bool
	}{
		"desktop UA":            {req(mmCrawlerDesktopUA, "/api/upload", nil), true},
		"iphone UA":             {req(mmCrawlerIPhoneUA, "/api/upload", nil), true},
		"lower-case UA":         {req("mmcrawler/1.0", "/api/upload", nil), true},
		"ordinary chrome":       {req(ordinaryChromeUA, "/api/upload", nil), false},
		"empty UA":              {req("", "/api/upload", nil), false},
		"cookie mm_crawler=1":   {req(ordinaryChromeUA, "/api/upload", &http.Cookie{Name: "mm_crawler", Value: "1"}), true},
		"cookie mm_crawler=0":   {req(ordinaryChromeUA, "/api/upload", &http.Cookie{Name: "mm_crawler", Value: "0"}), false},
		"query mm_crawler=1":    {req(ordinaryChromeUA, "/api/upload?mm_crawler=1", nil), true},
		"query mm_crawler=true": {req(ordinaryChromeUA, "/api/upload?mm_crawler=true", nil), false},
	} {
		if got := IsMMCrawler(tc.r); got != tc.want {
			t.Errorf("%s: IsMMCrawler = %v, want %v", name, got, tc.want)
		}
	}
	if IsMMCrawler(nil) {
		t.Error("a nil request is not the crawler")
	}
}

// A visitor marked by a crawler request has every later event marked, from any
// call site (a job's terminal event is emitted after the request is over);
// another visitor's events are not.
func TestEmitMarksCrawlerVisitors(t *testing.T) {
	rec := &recorder{}
	e, _ := newTestEmitter(t, rec)

	crawler, person := uuid.NewString(), uuid.NewString()
	r := httptest.NewRequest(http.MethodPost, "/api/upload", nil)
	r.Header.Set("User-Agent", mmCrawlerIPhoneUA)
	e.MarkCrawlerRequest(r, crawler)
	// An ordinary request of another visitor marks nothing.
	plain := httptest.NewRequest(http.MethodPost, "/api/upload", nil)
	plain.Header.Set("User-Agent", ordinaryChromeUA)
	e.MarkCrawlerRequest(plain, person)

	e.Emit(Event{EventName: ServerJobCompleted, VisitorID: crawler, SessionID: uuid.NewString()})
	e.Emit(Event{EventName: ServerJobCompleted, VisitorID: person, SessionID: uuid.NewString()})
	waitFor(t, "two events", func() bool { return len(rec.events()) == 2 })

	for _, ev := range rec.events() {
		want := ""
		if ev.VisitorID == crawler {
			want = CrawlerMMCrawler
		}
		if ev.Crawler != want {
			t.Errorf("visitor %s: crawler=%q, want %q", ev.VisitorID, ev.Crawler, want)
		}
	}
}

func TestCrawlerMarksExpireAndAreBounded(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	m := newCrawlerMarks()
	m.now = func() time.Time { return now }
	v := uuid.NewString()
	m.mark(v)
	m.mark("not-a-uuid")
	if !m.has(v) || m.has("not-a-uuid") {
		t.Fatal("a valid visitor is marked, an invalid id never")
	}
	now = now.Add(crawlerMarkTTL)
	if m.has(v) {
		t.Error("a mark must expire after crawlerMarkTTL")
	}
	for i := 0; i < crawlerMarkMax+10; i++ {
		m.mark(uuid.NewString())
	}
	if len(m.m) > crawlerMarkMax {
		t.Errorf("the set grew to %d, cap %d", len(m.m), crawlerMarkMax)
	}
	var disabled *Emitter
	disabled.MarkCrawlerRequest(httptest.NewRequest(http.MethodGet, "/", nil), v) // nil-safe
}
