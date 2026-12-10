package middleware

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// Drain makes restarts quick and says what held them.
//
// http.Server.Shutdown waits for every request in flight and does not cancel
// their contexts. An event stream (a job's progress, a Darkroom tab's connector
// link, Medi's reply, the DR feedback feed) only ends when its client goes away,
// so each open one held every restart for the full shutdown deadline. Drain
// cancels the context of every GET event-stream request (EventSource and the
// fetch-based links) the moment the app context is cancelled (SIGTERM), while
// every other request (uploads, downloads, JSON, and POST streams such as Medi's
// reply, which end on their own and handle shutdown themselves) keeps its normal
// graceful drain. A browser's EventSource reconnects on its own; the UI's other
// GET streams retry or fall back to polling.
//
// It also keeps the list of requests in flight, so shutdown can log which
// routes are still open instead of only "context deadline exceeded".
type Drain struct {
	app context.Context

	mu   sync.Mutex
	next uint64
	open map[uint64]openRequest
	now  func() time.Time
}

type openRequest struct {
	route  string
	stream bool
	start  time.Time
}

// NewDrain ties streams to app: when app is cancelled, every open stream ends.
func NewDrain(app context.Context) *Drain {
	return &Drain{app: app, open: map[uint64]openRequest{}, now: time.Now}
}

// IsEventStream reports whether the client asked for server-sent events.
func IsEventStream(accept string) bool {
	return strings.Contains(strings.ToLower(accept), "text/event-stream")
}

// Middleware tracks the request and, for a GET event stream, ends it on
// shutdown. The route is gin's pattern (FullPath), never the raw path, so a
// token in a path segment is never recorded. A nil Drain passes through.
func (d *Drain) Middleware() gin.HandlerFunc {
	if d == nil {
		return func(c *gin.Context) { c.Next() }
	}
	return func(c *gin.Context) {
		stream := c.Request.Method == "GET" && IsEventStream(c.GetHeader("Accept"))
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		id := d.add(openRequest{route: c.Request.Method + " " + route, stream: stream, start: d.now()})
		defer d.remove(id)

		if stream && d.app != nil {
			ctx, cancel := context.WithCancel(c.Request.Context())
			stop := context.AfterFunc(d.app, cancel)
			defer stop()
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
		}
		c.Next()
	}
}

func (d *Drain) add(r openRequest) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.next++
	d.open[d.next] = r
	return d.next
}

func (d *Drain) remove(id uint64) {
	d.mu.Lock()
	delete(d.open, id)
	d.mu.Unlock()
}

// Open lists the requests still in flight, oldest first, as
// "METHOD /route (stream, 12s)". Empty when nothing is open (or d is nil).
func (d *Drain) Open() []string {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	rs := make([]openRequest, 0, len(d.open))
	for _, r := range d.open {
		rs = append(rs, r)
	}
	d.mu.Unlock()
	sort.Slice(rs, func(i, j int) bool { return rs[i].start.Before(rs[j].start) })
	now := d.now()
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		kind := "request"
		if r.stream {
			kind = "stream"
		}
		out = append(out, fmt.Sprintf("%s (%s, %s)", r.route, kind, now.Sub(r.start).Round(time.Second)))
	}
	return out
}
