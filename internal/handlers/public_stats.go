package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/singleflight"
)

// Public stats (MM145 decision 7). GET /api/stats/public is public,
// unauthenticated and never quota-charged; it feeds the site's live "N jobs
// completed" counter (the /sign-up page and the footer). It exposes one
// aggregate number and nothing per tool, user or day.

const (
	publicStatsCacheTTL     = 30 * time.Second
	publicStatsQueryTimeout = 3 * time.Second
	publicStatsCacheControl = "public, max-age=30"
	publicStatsUnavailable  = "stats_unavailable"
)

// PublicStatsSource is the store slice the handler reads; *telemetry.Store
// satisfies it, and unit tests use a fake.
type PublicStatsSource interface {
	Enabled() bool
	PublicJobsCompleted(ctx context.Context) (int64, error)
}

// PublicStatsResponse is the exact JSON the UI counter consumes.
type PublicStatsResponse struct {
	JobsCompleted int64  `json:"jobsCompleted"`
	AsOf          string `json:"asOf"`
}

// PublicStatsHandler serves GET /api/stats/public with a 30 s in-process
// cache. Concurrent misses share one query (single-flight); on a query error
// the last good value is served (its asOf stays the time it was read), and
// with none yet the answer is 503.
type PublicStatsHandler struct {
	src PublicStatsSource
	now func() time.Time
	log *slog.Logger

	group singleflight.Group

	mu       sync.Mutex
	cached   *PublicStatsResponse
	cachedAt time.Time
}

// NewPublicStatsHandler builds the handler. A nil src (or a disabled store)
// answers 503.
func NewPublicStatsHandler(src PublicStatsSource, log *slog.Logger) *PublicStatsHandler {
	if log == nil {
		log = slog.Default()
	}
	return &PublicStatsHandler{src: src, now: time.Now, log: log}
}

// Register mounts the route on r.
func (h *PublicStatsHandler) Register(r gin.IRoutes) { r.GET("/stats/public", h.Get) }

// Get answers 200 with the (possibly cached or stale) count, else 503.
func (h *PublicStatsHandler) Get(c *gin.Context) {
	if h.src == nil || !h.src.Enabled() {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": publicStatsUnavailable})
		return
	}
	resp, ok := h.snapshot()
	if !ok {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": publicStatsUnavailable})
		return
	}
	c.Header("Cache-Control", publicStatsCacheControl)
	c.JSON(http.StatusOK, resp)
}

func (h *PublicStatsHandler) fresh() (PublicStatsResponse, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cached != nil && h.now().Sub(h.cachedAt) < publicStatsCacheTTL {
		return *h.cached, true
	}
	return PublicStatsResponse{}, false
}

func (h *PublicStatsHandler) snapshot() (PublicStatsResponse, bool) {
	if resp, ok := h.fresh(); ok {
		return resp, true
	}
	v, _, _ := h.group.Do("jobsCompleted", func() (any, error) {
		// Re-check: a flight that finished just before this one started has
		// already refreshed the cache.
		if resp, ok := h.fresh(); ok {
			return resp, nil
		}
		// Detached from the request: a client that hangs up must not fail the
		// refresh for everyone waiting on this flight.
		ctx, cancel := context.WithTimeout(context.Background(), publicStatsQueryTimeout)
		defer cancel()
		n, err := h.src.PublicJobsCompleted(ctx)

		h.mu.Lock()
		defer h.mu.Unlock()
		if err != nil {
			h.log.Warn("public stats query failed", "error", err.Error(), "stale", h.cached != nil)
			if h.cached != nil {
				return *h.cached, nil
			}
			return nil, err
		}
		now := h.now()
		resp := PublicStatsResponse{JobsCompleted: n, AsOf: now.UTC().Format(time.RFC3339)}
		h.cached, h.cachedAt = &resp, now
		return resp, nil
	})
	resp, ok := v.(PublicStatsResponse)
	return resp, ok
}
