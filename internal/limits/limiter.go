// Package limits implements Redis-backed rate limiting.
//
// We use two strategies:
//
//  1. Token bucket per IP RPS (sliding 1-second window approximation, via
//     INCR + EXPIRE).
//  2. Fixed-window counters per (session|ip, route, hour) for the
//     session/IP-per-hour upload/transcode/analysis limits.
//
// Keys never contain the raw IP — we hash IPs first so a Redis dump doesn't
// leak end-user addresses. Raw IPs are still recorded in Postgres
// `mm_rate_limit_events.ip` for blocked requests (subject to standard audit
// retention), so abuse triage retains the data it needs.
package limits

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/mrrobotisreal/media_manipulator_api/internal/analyticsemit"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/geo"
	"github.com/mrrobotisreal/media_manipulator_api/internal/logger"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

const keyPrefix = "media-manipulator:api:ratelimit:v1:"

// Limiter applies rate limits backed by Redis.
type Limiter struct {
	Redis        *redis.Client
	Cfg          *config.Config
	Store        *telemetry.Store
	Metrics      *metrics.Registry
	AuditAllowed bool
	// Analytics receives a `server_rate_limited` event on every BLOCKED decision.
	// An exported field rather than a New() parameter so existing callers and
	// tests are unaffected; nil is a fully supported configuration.
	Analytics  *analyticsemit.Emitter
	hashSecret []byte
	// RouteExempt, when set, lets Route skip its hourly buckets for one
	// request. cmd/api wires it to the tier resolver; nil (tests, tools) means
	// nobody is exempt. GlobalIPRPS never consults it.
	RouteExempt func(c *gin.Context) bool
	// UserSubject (MA08), when set, names the signed-in synced user behind a
	// request. Route then keys ONE hourly bucket on the hashed user id (limit =
	// the route's session limit, scope "user") instead of the IP + session
	// buckets, so carrier-grade NAT cannot exhaust a real account's allowance.
	// cmd/api wires it to a verified principal with an mm_users row. nil or
	// ok=false keeps the IP + session buckets.
	UserSubject func(c *gin.Context) (userID string, ok bool)
	// Authed (MA08), when set, marks a request as carrying a verified Firebase
	// principal; GlobalIPRPS then uses RateLimitPerIPBurstAuthed. The key stays
	// the IP: the burst guard is DoS protection.
	Authed func(c *gin.Context) bool
	// windowCounter replaces the Redis INCR in tests (no Redis in unit tests).
	windowCounter func(ctx context.Context, key string, limit int, window time.Duration) Decision
}

// SetWindowCounterForTest swaps the fixed-window counter for a fake and marks
// the limiter enabled. Tests only.
func (l *Limiter) SetWindowCounterForTest(f func(ctx context.Context, key string, limit int, window time.Duration) Decision) {
	l.windowCounter = f
}

// Decision describes the outcome of a single limiter check.
type Decision struct {
	Allowed           bool
	LimitCount        int
	Remaining         int
	RetryAfterSeconds int
	Scope             string
	KeyHash           string
}

// New constructs a Limiter. When rdb is nil all decisions Allow=true.
func New(rdb *redis.Client, cfg *config.Config, store *telemetry.Store, m *metrics.Registry) *Limiter {
	secret := sha256.Sum256([]byte("mm-api-limiter-key-salt"))
	return &Limiter{
		Redis:        rdb,
		Cfg:          cfg,
		Store:        store,
		Metrics:      m,
		AuditAllowed: cfg.RateLimitAuditAllowed,
		hashSecret:   secret[:],
	}
}

// Enabled reports whether the limiter has the Redis it needs to enforce.
func (l *Limiter) Enabled() bool {
	return l != nil && (l.Redis != nil || l.windowCounter != nil) && l.Cfg != nil && l.Cfg.RateLimitEnabled
}

// GlobalIPRPS limits all requests by client IP using a 1-second sliding
// window. Burst is enforced by allowing up to `burst` events per window
// before tripping.
func (l *Limiter) GlobalIPRPS() gin.HandlerFunc {
	if !l.Enabled() {
		return func(c *gin.Context) { c.Next() }
	}
	rps := l.Cfg.RateLimitPerIPRPS
	burst := l.Cfg.RateLimitPerIPBurst
	if rps <= 0 || burst <= 0 {
		return func(c *gin.Context) { c.Next() }
	}
	// We approximate "X rps with burst N" by capping events per 1-second
	// window at burst (which gives a peak of burst per second and a long-run
	// average bounded by burst).
	limit := burst
	authedLimit := l.Cfg.RateLimitPerIPBurstAuthed
	return func(c *gin.Context) {
		ip := geo.ExtractIP(c)
		if ip == "" {
			c.Next()
			return
		}
		ipHash := l.hash(ip)
		key := keyPrefix + "ip:" + ipHash + ":global"
		lim := limit
		if authedLimit > lim && l.Authed != nil && l.Authed(c) {
			lim = authedLimit
		}
		decision := l.fixedWindow(c.Request.Context(), key, lim, time.Second)
		decision.Scope = "ip"
		decision.KeyHash = ipHash
		if !decision.Allowed {
			l.deny(c, "ip", "global", "", ip, decision)
			return
		}
		c.Next()
	}
}

// Route applies session+ip per-hour bucket limits for a specific route or
// tool. routeKey appears in the Redis key and in Prometheus labels.
//
// When sessionLimit or ipLimit is zero, that bucket is skipped.
func (l *Limiter) Route(routeKey, tool string, sessionLimit, ipLimit int) gin.HandlerFunc {
	if !l.Enabled() {
		return func(c *gin.Context) { c.Next() }
	}
	if sessionLimit <= 0 && ipLimit <= 0 {
		return func(c *gin.Context) { c.Next() }
	}
	return func(c *gin.Context) {
		// The operator tier is exempt from the per-route hourly buckets so the
		// site's own people can test a tool fifty times in a row. The decision
		// comes from middleware.ResolveTier, i.e. from a verified Firebase
		// token — the same source the quota uses — so it cannot be spoofed by
		// a header. The global per-IP RPS guard above this still applies: that
		// is DoS protection, not a usage allowance, and nobody is exempt.
		if l.RouteExempt != nil && l.RouteExempt(c) {
			c.Next()
			return
		}
		// MA08: a signed-in synced user is counted per account, not per IP/session.
		if sessionLimit > 0 && l.UserSubject != nil {
			if uid, ok := l.UserSubject(c); ok && uid != "" {
				uHash := l.hash(uid)
				key := keyPrefix + "user:" + uHash + ":" + routeKey + ":hour"
				decision := l.fixedWindow(c.Request.Context(), key, sessionLimit, time.Hour)
				decision.Scope = "user"
				decision.KeyHash = uHash
				if !decision.Allowed {
					l.deny(c, "user", routeKey, tool, geo.ExtractIP(c), decision)
					return
				}
				l.allow(c, "user", routeKey, tool, geo.ExtractIP(c), decision)
				c.Next()
				return
			}
		}
		// IP per hour first — cheaper to evaluate and a stronger guard
		// against anonymous flooding.
		ip := geo.ExtractIP(c)
		if ipLimit > 0 && ip != "" {
			ipHash := l.hash(ip)
			key := keyPrefix + "ip:" + ipHash + ":" + routeKey + ":hour"
			decision := l.fixedWindow(c.Request.Context(), key, ipLimit, time.Hour)
			decision.Scope = "ip"
			decision.KeyHash = ipHash
			if !decision.Allowed {
				l.deny(c, "ip", routeKey, tool, ip, decision)
				return
			}
			l.allow(c, "ip", routeKey, tool, ip, decision)
		}
		if sessionLimit > 0 {
			fields := requestFields(c)
			if fields != nil && fields.SessionID != "" {
				sHash := l.hash(fields.SessionID)
				key := keyPrefix + "session:" + sHash + ":" + routeKey + ":hour"
				decision := l.fixedWindow(c.Request.Context(), key, sessionLimit, time.Hour)
				decision.Scope = "session"
				decision.KeyHash = sHash
				if !decision.Allowed {
					l.deny(c, "session", routeKey, tool, ip, decision)
					return
				}
				l.allow(c, "session", routeKey, tool, ip, decision)
			}
		}
		c.Next()
	}
}

// fixedWindow implements a fixed-window counter. INCR returns the new value;
// on the first hit we set the TTL with EXPIRE.
func (l *Limiter) fixedWindow(ctx context.Context, key string, limit int, window time.Duration) Decision {
	if l.windowCounter != nil {
		return l.windowCounter(ctx, key, limit, window)
	}
	if l.Redis == nil {
		return Decision{Allowed: true, LimitCount: limit, Remaining: limit, RetryAfterSeconds: 0}
	}
	count, err := l.Redis.Incr(ctx, key).Result()
	if err != nil {
		// Fail-open on Redis errors — never block real users because Redis
		// is down. Operator should set RATE_LIMIT_ENABLED=false and
		// investigate. The error is logged.
		logger.FromContext(ctx).Warn("rate limit redis error", "key", key, "error", err.Error())
		return Decision{Allowed: true, LimitCount: limit, Remaining: limit, RetryAfterSeconds: 0}
	}
	if count == 1 {
		_ = l.Redis.Expire(ctx, key, window).Err()
	}
	remaining := limit - int(count)
	if remaining < 0 {
		remaining = 0
	}
	allowed := int(count) <= limit
	ttl := time.Duration(0)
	if !allowed {
		ttlResult, terr := l.Redis.TTL(ctx, key).Result()
		if terr == nil && ttlResult > 0 {
			ttl = ttlResult
		} else {
			ttl = window
		}
	}
	return Decision{
		Allowed:           allowed,
		LimitCount:        limit,
		Remaining:         remaining,
		RetryAfterSeconds: int(ttl / time.Second),
	}
}

func (l *Limiter) deny(c *gin.Context, scope, route, tool, ip string, d Decision) {
	retryAfter := d.RetryAfterSeconds
	if retryAfter <= 0 {
		retryAfter = 1
	}
	c.Writer.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
	l.recordEvent(c, scope, route, tool, ip, d, false)
	c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
		"error":             "Too many requests. Please slow down and try again shortly.",
		"retryAfterSeconds": retryAfter,
		"scope":             scope,
	})
}

func (l *Limiter) allow(c *gin.Context, scope, route, tool, ip string, d Decision) {
	if !l.AuditAllowed {
		if l.Metrics != nil {
			l.Metrics.RateLimitAllowed(scope, route)
		}
		return
	}
	l.recordEvent(c, scope, route, tool, ip, d, true)
}

func (l *Limiter) recordEvent(c *gin.Context, scope, route, tool, ip string, d Decision, allowed bool) {
	if l.Metrics != nil {
		if allowed {
			l.Metrics.RateLimitAllowed(scope, route)
		} else {
			l.Metrics.RateLimitBlocked(scope, route)
		}
	}
	// Server truth for a blocked request. Only blocks are emitted: an ALLOWED
	// decision is every ordinary request, which would be a per-request analytics
	// event and a self-inflicted flood. Emitted beside the mm_rate_limit_events
	// insert rather than instead of it — that row is the abuse-investigation record
	// and keeps the IP; this event is the product signal and never sees one.
	if !allowed {
		l.emitRateLimited(c, scope, route)
	}

	if l.Store == nil {
		return
	}
	fields := requestFields(c)
	rl := telemetry.RateLimitEvent{
		LimiterKeyHash:    d.KeyHash,
		LimiterScope:      scope,
		Route:             route,
		Tool:              tool,
		Allowed:           allowed,
		LimitCount:        d.LimitCount,
		Remaining:         d.Remaining,
		RetryAfterSeconds: d.RetryAfterSeconds,
		IP: func() string {
			if allowed && !l.AuditAllowed {
				return ""
			}
			return ip
		}(),
	}
	if fields != nil {
		rl.VisitorID = fields.VisitorID
		rl.SessionID = fields.SessionID
		rl.RequestID = fields.RequestID
	}
	go l.Store.InsertRateLimitEvent(context.Background(), rl)
}

// emitRateLimited sends one `server_rate_limited` event.
//
// `route_key` is the limiter's route label, not the request path: paths contain job
// ids and would make the dimension unbounded. Note there is no client twin for this
// event — a rate-limited request is often one the UI never got to react to, which is
// exactly why the server has to be the one reporting it.
func (l *Limiter) emitRateLimited(c *gin.Context, scope, route string) {
	if l == nil || !l.Analytics.Enabled() || c == nil {
		return
	}
	l.Analytics.Emit(analyticsemit.Event{
		EventName: analyticsemit.ServerRateLimited,
		EventTS:   time.Now().UTC(),
		VisitorID: strings.TrimSpace(c.GetHeader("X-MM-Visitor-ID")),
		SessionID: strings.TrimSpace(c.GetHeader("X-MM-Session-ID")),
		Properties: map[string]any{
			"scope":     scope,
			"route_key": route,
		},
	})
}

// hash returns a stable opaque key suitable for Redis. The salt is a fixed
// constant — the goal is non-reversibility within a snapshot, not cryptographic
// secrecy.
func (l *Limiter) hash(input string) string {
	h := sha256.New()
	h.Write(l.hashSecret)
	h.Write([]byte(input))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))[:24]
}

func requestFields(c *gin.Context) *logger.Fields {
	if c == nil {
		return nil
	}
	v, ok := c.Get(logger.GinKey)
	if !ok {
		return nil
	}
	f, _ := v.(*logger.Fields)
	return f
}

// ErrDisabled is returned by helpers that assume the limiter is on.
var ErrDisabled = errors.New("rate limiter disabled")

// HashSubject hashes any subject (a uid, a session id) into the opaque form
// the bucket keys use, for callers that build an AllowWindow key.
func (l *Limiter) HashSubject(subject string) string {
	if l == nil {
		return ""
	}
	return l.hash(strings.TrimSpace(subject))
}

// HashIP is exposed for tests.
func (l *Limiter) HashIP(ip string) string {
	if l == nil {
		return ""
	}
	return l.hash(strings.TrimSpace(ip))
}

// AllowWindow is a generic fixed-window check for callers outside the HTTP
// middleware chain (MM24 export: 3 per hour per user). key must not contain a
// raw IP. With Redis unavailable or the limiter disabled it allows, like every
// other bucket here; callers that need a hard cap layer their own.
func (l *Limiter) AllowWindow(ctx context.Context, key string, limit int, window time.Duration) (allowed bool, retryAfterSeconds int) {
	if !l.Enabled() || limit <= 0 {
		return true, 0
	}
	d := l.fixedWindow(ctx, keyPrefix+key, limit, window)
	return d.Allowed, d.RetryAfterSeconds
}
