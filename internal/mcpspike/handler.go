package mcpspike

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mrrobotisreal/media_manipulator_api/internal/assistant"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// Paths under /api.
const (
	groupPath = "/mcp-spike"
	// MCPPathPrefix is the full path of the MCP endpoint up to the token; the
	// access log and the gin logger never see what follows it.
	MCPPathPrefix = "/api/mcp-spike/mcp/"
	redactedPath  = MCPPathPrefix + "redacted"
)

// notFoundBody is gin's own body for an unmatched route: a refused caller gets
// exactly what a missing route gives (the Lab gate's rule, internal/lab/gate.go).
const notFoundBody = "404 page not found"

const (
	maxResultBody   = 64 << 10
	maxMCPBody      = 64 << 10
	maxResultErrors = 8
	maxErrorChars   = 500
	maxLinksPerUser = 8
	pingEvery       = 15 * time.Second
)

var projectIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// AIAppOrigins are the browser origins the MCP endpoint accepts when a client
// sends an Origin header at all (server-to-server calls send none). Anything
// else is 403, the MCP transport's DNS-rebinding rule.
var AIAppOrigins = []string{"https://claude.ai", "https://claude.com", "https://chatgpt.com", "https://chat.openai.com"}

// Handler serves /api/mcp-spike/*.
type Handler struct {
	reg       *Registry
	ops       *assistant.OpsValidator
	tiers     *tiers.Registry
	publicAPI string
	origins   map[string]struct{}
	mcp       *mcp.StreamableHTTPHandler
	schemas   *mcp.SchemaCache
	log       *slog.Logger
}

// New builds the handler. extraOrigins (MCP_SPIKE_EXTRA_ORIGINS) are added to
// AIAppOrigins.
func New(cfg config.MCPSpikeConfig, publicAPIBaseURL string, reg *tiers.Registry, ops *assistant.OpsValidator, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	h := &Handler{
		reg:       NewRegistry(cfg.CallsPerMinute, time.Duration(cfg.ResultTimeoutSeconds)*time.Second),
		ops:       ops,
		tiers:     reg,
		publicAPI: strings.TrimRight(publicAPIBaseURL, "/"),
		origins:   map[string]struct{}{},
		schemas:   mcp.NewSchemaCache(),
		log:       log,
	}
	for _, o := range append(append([]string{}, AIAppOrigins...), cfg.ExtraOrigins...) {
		if o = strings.TrimRight(strings.ToLower(strings.TrimSpace(o)), "/"); o != "" {
			h.origins[o] = struct{}{}
		}
	}
	// Stateless Streamable HTTP (design doc §2): every POST stands alone, so a
	// 2026-07-28 client and a legacy `initialize` client are both served and no
	// session pins a client to this process. JSON responses: no tool streams
	// progress. The SDK's localhost DNS-rebinding guard is off because every
	// request reaches the API through the reverse proxy on 127.0.0.1 with the
	// public Host header; the token and the Origin check below stand in for it.
	h.mcp = mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		owner, ok := r.Context().Value(ownerKey{}).(Owner)
		if !ok {
			return nil
		}
		return h.newServer(owner)
	}, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		JSONResponse:               true,
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        maxMCPBody,
	})
	return h
}

// Registry exposes the in-memory state (tests).
func (h *Handler) Registry() *Registry { return h.reg }

type ownerKey struct{}

func contextWithOwner(c *gin.Context, o Owner) context.Context {
	return context.WithValue(c.Request.Context(), ownerKey{}, o)
}

// Register mounts the routes. nil mounts nothing.
func Register(api gin.IRouter, h *Handler) {
	if h == nil {
		return
	}
	g := api.Group(groupPath)
	g.GET("/status", h.requireOperator, h.Status)
	g.POST("/token", h.requireOperator, h.MintToken)
	g.DELETE("/token", h.requireOperator, h.RevokeToken)
	g.GET("/link", h.requireOperator, h.Link)
	g.POST("/result", h.requireOperator, h.Result)
	// GET and DELETE reach the SDK too, which answers 405 with Allow: POST
	// (2026-07-28: no standalone stream, no sessions).
	for _, m := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		g.Handle(m, "/mcp/:token", h.MCP)
	}
}

// SkipLog tells gin's stdout logger to skip the MCP endpoint: its path
// carries the token.
func SkipLog(c *gin.Context) bool { return IsMCPPath(c.Request.URL.Path) }

// IsMCPPath reports whether a request targets the MCP endpoint (the site's
// CORS middleware leaves it to the handler's own Origin rule).
func IsMCPPath(path string) bool { return strings.HasPrefix(path, MCPPathPrefix) }

// RedactPath is installed at engine level right after the access log: once
// the handler has read the token, it rewrites the request path so
// mm_api_requests never stores it. It runs whether or not the spike is on,
// so a stale address probed after a restart leaves no token either.
func RedactPath() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !IsMCPPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		c.Next()
		c.Request.URL.Path, c.Request.URL.RawPath = redactedPath, ""
	}
}

func notFound(c *gin.Context) {
	c.Data(http.StatusNotFound, "text/plain", []byte(notFoundBody))
	c.Abort()
}

// operator reports whether the request carries a verified operator identity:
// a verified Firebase token whose email_verified claim is true and whose email
// is on OPERATOR_EMAILS (ADR-0005, the derivation tiers.ResolveFor uses).
func (h *Handler) operator(c *gin.Context) (Owner, bool) {
	p, signedIn := middleware.PrincipalFrom(c)
	if !signedIn || p == nil || !p.EmailVerified || p.UID == "" {
		return Owner{}, false
	}
	if !h.tiers.IsOperator(p.Email, p.EmailVerified) {
		return Owner{}, false
	}
	return Owner{UID: p.UID, Email: strings.ToLower(strings.TrimSpace(p.Email))}, true
}

func (h *Handler) requireOperator(c *gin.Context) {
	o, ok := h.operator(c)
	if !ok {
		notFound(c)
		return
	}
	c.Set("mcp_spike_owner", o)
	c.Next()
}

func ownerOf(c *gin.Context) Owner {
	v, _ := c.Get("mcp_spike_owner")
	o, _ := v.(Owner)
	return o
}

// ownerStillOperator re-checks a token's owner on every MCP call.
func (h *Handler) ownerStillOperator(o Owner) bool { return h.tiers.IsOperator(o.Email, true) }

// Status handles GET /status.
func (h *Handler) Status(c *gin.Context) {
	o := ownerOf(c)
	c.Header("Cache-Control", "private, no-store")
	body := gin.H{"enabled": true, "hasToken": false, "links": h.reg.Links(o.UID)}
	if at, ok := h.reg.TokenCreatedAt(o.UID); ok {
		body["hasToken"], body["tokenCreatedAt"] = true, at.Format(time.RFC3339)
	}
	c.JSON(http.StatusOK, body)
}

// MintToken handles POST /token: a new connector address, shown once.
func (h *Handler) MintToken(c *gin.Context) {
	o := ownerOf(c)
	token, at := h.reg.MintToken(o)
	h.log.Info("mcp spike: connector token minted (earlier one revoked)")
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, gin.H{"url": h.publicAPI + MCPPathPrefix + token, "createdAt": at.Format(time.RFC3339)})
}

// RevokeToken handles DELETE /token.
func (h *Handler) RevokeToken(c *gin.Context) {
	revoked := h.reg.RevokeToken(ownerOf(c).UID)
	if revoked {
		h.log.Info("mcp spike: connector token revoked")
	}
	c.JSON(http.StatusOK, gin.H{"revoked": revoked})
}

// linkedEvent opens the tab's link; replacedEvent ends it when a newer tab
// linked the same project.
type linkedEvent struct {
	Type      string `json:"type"` // "linked"
	LinkID    string `json:"linkId"`
	ProjectID string `json:"projectId"`
}

type replacedEvent struct {
	Type string `json:"type"` // "replaced"
}

func writeData(w gin.ResponseWriter, ev any) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
		return err
	}
	w.Flush()
	return nil
}

// Link handles GET /link?projectId=: the tab's server-sent-event link (design
// doc §3). Medi's wire format: `data: {json}` records and `: ping` comments.
func (h *Handler) Link(c *gin.Context) {
	o := ownerOf(c)
	projectID := strings.TrimSpace(c.Query("projectId"))
	if !projectIDRe.MatchString(projectID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
		return
	}
	if links := h.reg.Links(o.UID); len(links) >= maxLinksPerUser && !linked(links, projectID) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too_many_links", "message": fmt.Sprintf("at most %d Darkroom tabs can be linked at once", maxLinksPerUser)})
		return
	}
	l := h.reg.LinkTab(o.UID, projectID)
	defer h.reg.Unlink(l)

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	if writeData(c.Writer, linkedEvent{Type: "linked", LinkID: l.ID, ProjectID: projectID}) != nil {
		return
	}
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	ctx := c.Request.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.Gone():
			if l.Replaced() {
				_ = writeData(c.Writer, replacedEvent{Type: "replaced"})
			}
			return
		case <-ping.C:
			if _, err := io.WriteString(c.Writer, ": ping\n\n"); err != nil {
				return
			}
			c.Writer.Flush()
		case ev := <-l.Events():
			if writeData(c.Writer, ev) != nil {
				return
			}
		}
	}
}

func linked(ls []LinkInfo, projectID string) bool {
	for _, l := range ls {
		if l.ProjectID == projectID {
			return true
		}
	}
	return false
}

// resultBody is POST /result.
type resultBody struct {
	LinkID  string   `json:"linkId"`
	CallID  string   `json:"callId"`
	Applied bool     `json:"applied"`
	Errors  []string `json:"errors"`
	Digest  string   `json:"digest"`
}

// Result handles POST /result: the tab's answer to one command.
func (h *Handler) Result(c *gin.Context) {
	o := ownerOf(c)
	var b resultBody
	if err := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxResultBody)).Decode(&b); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "body_too_large"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body"})
		return
	}
	if b.LinkID == "" || b.CallID == "" || len(b.CallID) > 64 || len(b.LinkID) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body", "message": "linkId and callId are required"})
		return
	}
	if len(b.Digest) > assistant.MaxDigestBytes || !utf8.ValidString(b.Digest) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "digest_too_large"})
		return
	}
	res := TabResult{Applied: b.Applied, Digest: b.Digest}
	for i, e := range b.Errors {
		if i == maxResultErrors {
			break
		}
		if utf8.RuneCountInString(e) > maxErrorChars {
			e = string([]rune(e)[:maxErrorChars])
		}
		res.Errors = append(res.Errors, e)
	}
	if err := h.reg.Deliver(o.UID, b.LinkID, b.CallID, res); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown_call"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// originAllowed applies the MCP transport's Origin rule: absent is fine
// (server-to-server), present must be a known AI app.
func (h *Handler) originAllowed(origin string) bool {
	if origin == "" {
		return true
	}
	_, ok := h.origins[strings.TrimRight(strings.ToLower(strings.TrimSpace(origin)), "/")]
	return ok
}

// MCP handles /mcp/:token. An unknown token, or one whose owner is no longer an
// operator, is the router's own 404. The token never reaches a log: RedactPath
// rewrites the path before the access log reads it, and SkipLog drops gin's line.
func (h *Handler) MCP(c *gin.Context) {
	owner, ok := h.reg.OwnerForToken(c.Param("token"))
	if !ok || !h.ownerStillOperator(owner) {
		notFound(c)
		return
	}
	if origin := c.GetHeader("Origin"); !h.originAllowed(origin) {
		h.log.Warn("mcp spike: refused an MCP request from an unknown Origin", slog.String("origin", clip(origin, 200)))
		c.Data(http.StatusForbidden, "application/json", []byte(`{"jsonrpc":"2.0","error":{"code":-32600,"message":"Origin not allowed"}}`))
		c.Abort()
		return
	}
	req := c.Request.WithContext(contextWithOwner(c, owner))
	h.mcp.ServeHTTP(c.Writer, req)
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
