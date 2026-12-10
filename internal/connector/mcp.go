package connector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// AIAppOrigins are the browser origins the MCP endpoint accepts when a client
// sends an Origin header at all (server-to-server calls send none). Anything
// else is 403, the MCP transport's DNS-rebinding rule.
var AIAppOrigins = []string{"https://claude.ai", "https://claude.com", "https://chatgpt.com", "https://chat.openai.com"}

const maxMCPBody = 64 << 10

// Errors a tool call can end with besides the tab's own. Their text goes to
// the AI app, so each says what the user can do.
var (
	ErrDailyLimit   = errors.New("This account has used today's AI app calls. The allowance resets at midnight UTC; a higher plan has more")
	ErrNoPermission = errors.New("This app was not given permission for that. Disconnect it in Account, Connected apps, and connect it again to change its permissions")
)

type ownerKey struct{}

// MCP handles /mcp. Only a connector access token gets in: a missing,
// unknown, expired or revoked one (or a site sign-in token, which is never a
// connector token) is 401 with the discovery pointer that starts the app's
// sign-in. While MCP_PUBLIC is false a token whose user is not an operator is
// the router's 404.
func (s *Server) MCP(c *gin.Context) {
	if origin := c.GetHeader("Origin"); !s.originAllowed(origin) {
		s.log.Warn("connector: refused an MCP request from an unknown Origin", slog.String("origin", clip(origin, 200)))
		c.Data(http.StatusForbidden, "application/json", []byte(`{"jsonrpc":"2.0","error":{"code":-32600,"message":"Origin not allowed"}}`))
		c.Abort()
		return
	}
	owner, user, status := s.authenticateBearer(c.Request.Context(), c.GetHeader("Authorization"))
	switch status {
	case http.StatusUnauthorized:
		c.Header("WWW-Authenticate", s.challenge("invalid_token"))
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_token", "error_description": "Sign in to Media Manipulator from the AI app to connect it."})
		c.Abort()
		return
	case http.StatusNotFound:
		notFound(c)
		return
	case http.StatusServiceUnavailable:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "temporarily_unavailable"})
		c.Abort()
		return
	}
	_ = user
	c.Header("Cache-Control", "no-store")
	req := c.Request.WithContext(context.WithValue(c.Request.Context(), ownerKey{}, owner))
	s.mcp.ServeHTTP(c.Writer, req)
}

// challenge is the 401's WWW-Authenticate (RFC 9728 §5.1, RFC 6750 §3).
func (s *Server) challenge(errCode string) string {
	return fmt.Sprintf(`Bearer error=%q, resource_metadata=%q, scope=%q`, errCode, s.issuer+wellKnownPRM+MCPPath, strings.Join(ScopeIDs(), " "))
}

func (s *Server) originAllowed(origin string) bool {
	if origin == "" {
		return true
	}
	_, ok := s.origins[strings.TrimRight(strings.ToLower(strings.TrimSpace(origin)), "/")]
	return ok
}

// authenticateBearer checks an access token by its hash: it must exist, be
// unexpired, belong to a live grant, and be issued for this resource (the
// audience check). Refresh tokens are not access tokens here.
func (s *Server) authenticateBearer(ctx context.Context, header string) (Owner, *models.User, int) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(header), "Bearer ")
	raw = strings.TrimSpace(raw)
	if !ok || raw == "" || len(raw) > 300 {
		return Owner{}, nil, http.StatusUnauthorized
	}
	t, err := s.ostore.Token(ctx, raw)
	if err != nil {
		if errors.Is(err, ErrNotFound) || strings.Contains(err.Error(), "not found") {
			return Owner{}, nil, http.StatusUnauthorized
		}
		s.log.Warn("connector: token lookup failed", slog.String("error", clipErr(err)))
		return Owner{}, nil, http.StatusServiceUnavailable
	}
	if t.RevokedAt != 0 || s.now().Unix() >= int64(t.ExpiresAt) || !containsString(t.Resources, s.resource) {
		return Owner{}, nil, http.StatusUnauthorized
	}
	g, err := s.store.GrantByID(ctx, t.GrantID)
	if err != nil || g.RevokedAt != nil {
		return Owner{}, nil, http.StatusUnauthorized
	}
	u, err := s.accounts.UserByID(ctx, g.UserID)
	if err != nil {
		return Owner{}, nil, http.StatusServiceUnavailable
	}
	if u == nil {
		return Owner{}, nil, http.StatusUnauthorized
	}
	if !s.allowed(u.Email, u.EmailVerified) {
		return Owner{}, nil, http.StatusNotFound
	}
	now := s.now()
	if g.LastUsedAt == nil || now.Sub(*g.LastUsedAt) > time.Minute {
		_ = s.store.TouchGrant(ctx, g.ID, now)
	}
	return Owner{UserID: u.ID, GrantID: g.ID, App: g.App, Scopes: t.Scopes, user: u}, u, http.StatusOK
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (s *Server) newMCPHandler() *mcp.StreamableHTTPHandler {
	// Stateless Streamable HTTP (design doc §2): every POST stands alone, so a
	// 2026-07-28 client and a legacy `initialize` client are both served and no
	// session pins a client to this process. JSON responses: no tool streams
	// progress. The SDK's localhost DNS-rebinding guard is off because every
	// request reaches the API through the reverse proxy on 127.0.0.1 with the
	// public Host header; the bearer token and the Origin check stand in for it.
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		owner, ok := r.Context().Value(ownerKey{}).(Owner)
		if !ok {
			return nil
		}
		return s.newServer(owner)
	}, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		JSONResponse:               true,
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        maxMCPBody,
	})
}

// callGate runs before every tool: the permission, the per-app rate limit and
// the daily allowance (in that order, so a refused call never spends a unit).
// It returns the function that ends the call: it refunds the unit when the
// call delivered nothing and writes the call record.
func (s *Server) callGate(ctx context.Context, owner Owner, tool, scope string) (func(outcome string, ops int, err error), error) {
	started := s.now()
	record := func(outcome string, ops int) {
		if err := s.store.RecordCall(context.WithoutCancel(ctx), CallRow{UserID: owner.UserID, GrantID: owner.GrantID, App: owner.App,
			Tool: tool, Outcome: outcome, OpsCount: ops, DurationMs: int(s.now().Sub(started) / time.Millisecond)}); err != nil {
			s.log.Warn("connector: call record failed", slog.String("error", clipErr(err)))
		}
		s.log.Info("connector: tool call", slog.String("tool", tool), slog.String("app", owner.App), slog.String("outcome", outcome))
	}
	if !hasScope(owner.Scopes, scope) {
		record("refused", 0)
		return nil, ErrNoPermission
	}
	if ok, _ := s.limiter.AllowWindow(ctx, "connector:grant:"+owner.GrantID, max(s.cfg.CallsPerMinute, 1), time.Minute); !ok {
		record("refused", 0)
		return nil, ErrRateLimited
	}
	limit := s.dailyLimit(owner)
	day := s.now().UTC()
	charged := false
	if limit != tiers.Unlimited {
		if limit <= 0 {
			record("refused", 0)
			return nil, ErrDailyLimit
		}
		n, err := s.accounts.IncrementUsage(ctx, models.UsageSubjectUser, owner.UserID, models.MetricConnectorCalls, day)
		if err != nil {
			// Fail closed: a connector call is never free when the ledger is down.
			record("error", 0)
			return nil, errors.New("Media Manipulator could not check today's allowance; try again in a moment")
		}
		charged = true
		if n > int64(limit) {
			_, _ = s.accounts.DecrementUsage(context.WithoutCancel(ctx), models.UsageSubjectUser, owner.UserID, models.MetricConnectorCalls, day)
			record("refused", 0)
			return nil, ErrDailyLimit
		}
	}
	return func(outcome string, ops int, err error) {
		if err != nil && charged {
			_, _ = s.accounts.DecrementUsage(context.WithoutCancel(ctx), models.UsageSubjectUser, owner.UserID, models.MetricConnectorCalls, day)
		}
		record(outcome, ops)
	}, nil
}

func (s *Server) dailyLimit(owner Owner) int {
	u := owner.user
	if u == nil {
		return 0
	}
	t := s.tiers.ResolveFor(true, u.Email, u.EmailVerified, u)
	return s.tiers.For(t).ConnectorCallsPerDay
}

// outcomeOf names a finished call for the record: ok, refused (the tab or the
// op schema said no) or error (no tab, timeout, anything else).
func outcomeOf(err error, res TabResult) string {
	switch {
	case err == nil && res.Applied:
		return "ok"
	case err == nil:
		return "refused"
	case errors.Is(err, ErrTooManyOps) || strings.Contains(err.Error(), "op schema"):
		return "refused"
	}
	return "error"
}
