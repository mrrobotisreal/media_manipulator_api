// Package connector is the AI app connector (MM208, docs/design/
// DARKROOM_AGENT_MCP.md §7): a remote MCP server for Darkroom that Claude and
// ChatGPT reach with a real OAuth 2.1 sign-in.
//
// Pieces:
//   - the authorization server: github.com/luikyv/go-oidc (an OpenID-certified
//     Go provider) under /connect/* with PKCE S256 required, the RFC 9207 iss
//     parameter, RFC 8707 resource indicators required, opaque access tokens
//     (15 min), refresh tokens replaced on every use (30 days), and clients
//     only from client ID metadata documents on allowed hosts (clients.go);
//   - discovery: RFC 9728 protected resource metadata and RFC 8414
//     authorization server metadata (this file);
//   - the consent step: the library's sign-in waits while the site's consent
//     page (signed in with the site's own sign-in) approves or denies it
//     (consent.go);
//   - the MCP endpoint /mcp: a bearer access token only (never a site sign-in
//     token), per-grant rate limit, the daily connectorCallsPerDay allowance,
//     a 30-day call record (mcp.go);
//   - the link to the open Darkroom tab, moved from the MM184 spike (link.go,
//     registry.go).
//
// Everything is mounted only when MCP_ENABLED; with MCP_PUBLIC false only
// operators can approve, link a tab or call a tool (everyone else gets 404).
package connector

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/luikyv/go-oidc/pkg/goidc"
	"github.com/luikyv/go-oidc/pkg/provider"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mrrobotisreal/media_manipulator_api/internal/assistant"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// Paths outside /api (the site's sign-in middleware never runs on them).
const (
	// EndpointPrefix is where the authorization server's endpoints live.
	EndpointPrefix = "/connect"
	// MCPPath is the MCP endpoint; the connector's address is the public API
	// base URL + MCPPath.
	MCPPath = "/mcp"

	wellKnownPRM = "/.well-known/oauth-protected-resource"
	wellKnownAS  = "/.well-known/oauth-authorization-server"

	// authorizeCallbackPrefix is the library's "continue the sign-in" path; it
	// carries the session id, so the access log only ever sees it redacted.
	authorizeCallbackPrefix = EndpointPrefix + "/authorize/"
	redactedCallbackPath    = authorizeCallbackPrefix + "redacted"
)

// Accounts is what the connector reads and counts in the account tables
// (internal/telemetry.Store in production).
type Accounts interface {
	UserByID(ctx context.Context, id string) (*models.User, error)
	UserByFirebaseUID(ctx context.Context, firebaseUID string) (*models.User, error)
	IncrementUsage(ctx context.Context, kind models.UsageSubjectKind, key, metric string, day time.Time) (int64, error)
	DecrementUsage(ctx context.Context, kind models.UsageSubjectKind, key, metric string, day time.Time) (int64, error)
}

// WindowLimiter is a fixed-window counter (internal/limits.Limiter in
// production, Redis-backed; a memory one when nil).
type WindowLimiter interface {
	AllowWindow(ctx context.Context, key string, limit int, window time.Duration) (bool, int)
}

// Deps is everything New needs.
type Deps struct {
	Cfg              config.ConnectorConfig
	PublicAPIBaseURL string
	Store            Store
	Accounts         Accounts
	Tiers            *tiers.Registry
	Ops              *assistant.OpsValidator
	Limiter          WindowLimiter
	Log              *slog.Logger
	// Clients overrides the client metadata resolver (tests).
	Clients *ClientResolver
}

// Server is the connector.
type Server struct {
	cfg      config.ConnectorConfig
	issuer   string
	resource string
	store    Store
	ostore   *oidcStore
	op       *provider.Provider
	opMux    http.Handler
	accounts Accounts
	tiers    *tiers.Registry
	ops      *assistant.OpsValidator
	limiter  WindowLimiter
	log      *slog.Logger
	reg      *Registry
	origins  map[string]struct{}
	mcp      *mcp.StreamableHTTPHandler
	schemas  *mcp.SchemaCache
	// toolDefs is tools/list (MM209), editSpecs the generated edit tools by name.
	toolDefs  []*mcp.Tool
	editSpecs map[string]toolSpec
	now       func() time.Time
}

// New builds the connector. It fails only on a configuration the library
// refuses.
func New(d Deps) (*Server, error) {
	base := strings.TrimRight(d.PublicAPIBaseURL, "/")
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("connector: PUBLIC_API_BASE_URL %q is not an absolute URL", d.PublicAPIBaseURL)
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	clients := d.Clients
	if clients == nil {
		clients = NewClientResolver(d.Cfg.ClientHosts)
	}
	// The shared Redis count, with a per-process memory floor for when Redis
	// is off or fails open (the account export's pattern).
	var limiter WindowLimiter = newMemoryLimiter()
	if d.Limiter != nil {
		limiter = bothLimiters{a: d.Limiter, b: limiter}
	}
	s := &Server{
		cfg: d.Cfg, issuer: base, resource: base + MCPPath, store: d.Store, accounts: d.Accounts, tiers: d.Tiers,
		ops: d.Ops, limiter: limiter, log: log,
		reg: NewRegistry(time.Duration(d.Cfg.ResultTimeoutSeconds) * time.Second), origins: map[string]struct{}{},
		schemas: mcp.NewSchemaCache(), now: time.Now,
	}
	s.ostore = &oidcStore{s: d.Store, clients: clients, now: s.now}
	// The tool list is generated from the studio op schema (MM209 decision 1).
	built, _, err := buildEditTools(d.Ops.Schema(assistant.SurfaceStudio))
	if err != nil {
		return nil, fmt.Errorf("connector: %w", err)
	}
	s.toolDefs = connectorToolDefs(built)
	s.editSpecs = map[string]toolSpec{}
	for _, b := range built {
		s.editSpecs[b.spec.Name] = b.spec
	}
	for _, o := range append(append([]string{}, AIAppOrigins...), d.Cfg.ExtraOrigins...) {
		if o = strings.TrimRight(strings.ToLower(strings.TrimSpace(o)), "/"); o != "" {
			s.origins[o] = struct{}{}
		}
	}

	// The provider signs nothing we hand out (access tokens are opaque and no
	// client may ask for openid), but the library requires a key set: a
	// per-process P-256 key satisfies it.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	jwk := goidc.JSONWebKey{Key: key, KeyID: "mm-connector", Algorithm: string(goidc.SigAlgES256), Use: string(goidc.KeyUsageSignature)}
	accessSecs := max(d.Cfg.AccessTokenSeconds, 60)
	refreshSecs := max(d.Cfg.RefreshTokenDays, 1) * 24 * 3600
	scopes := make([]goidc.Scope, 0, 3)
	for _, id := range ScopeIDs() {
		scopes = append(scopes, goidc.NewScope(id))
	}
	op, err := provider.New(provider.Config{
		Issuer:  s.issuer,
		Manager: s.ostore,
		JWKS: func(context.Context) (goidc.JSONWebKeySet, error) {
			return goidc.JSONWebKeySet{Keys: []goidc.JSONWebKey{jwk}}, nil
		},
		IDTokenAlgs: []goidc.SignatureAlgorithm{goidc.SigAlgES256},
	},
		provider.WithPathPrefix(EndpointPrefix),
		provider.WithScopes(scopes...),
		provider.WithNoneAuthn(),
		provider.WithAuthCodeGrant(provider.AuthCodeGrantConfig{Manager: s.ostore, ResponseTypes: []goidc.ResponseType{goidc.ResponseTypeCode}},
			provider.WithPKCE([]goidc.CodeChallengeMethod{goidc.CodeChallengeMethodSHA256}, provider.WithPKCERequired()),
			provider.WithIssuerResponseParameter(),
			provider.WithAuthPolicies(goidc.NewPolicy("mm-consent", func(*http.Request, *goidc.AuthnSession, *goidc.Client) bool { return true }, s.authenticate)),
		),
		provider.WithAuthnSessionIDFunc(func(context.Context) string { return randomSecret(32) }),
		provider.WithAuthSessionLifetime(1800),
		provider.WithRefreshTokenGrant(s.ostore, provider.WithRefreshTokenRotation(), provider.WithRefreshTokenLifetime(refreshSecs),
			provider.WithRefreshTokenFunc(func(context.Context) string { return randomSecret(48) })),
		provider.WithTokenOptions(func(context.Context, *goidc.Grant, *goidc.Client) goidc.TokenOptions {
			return goidc.NewOpaqueTokenOptions(accessSecs)
		}, provider.WithOpaqueTokens(s.ostore), provider.WithOpaqueTokenFunc(func(context.Context, *goidc.Grant) string { return randomSecret(32) })),
		provider.WithResourceIndicators([]goidc.ResourceIndicator{s.resource}, provider.WithResourceIndicatorsRequired()),
		provider.WithTokenRevocation(func(context.Context, *goidc.Client) bool { return true }),
		// The DCR manager is the only client lookup the library offers besides
		// a static list; ours resolves metadata documents and refuses to
		// register (no registration endpoint is advertised or routed).
		provider.WithDCR(s.ostore),
		provider.WithJTIConsumer(func(context.Context, string) error { return nil }),
		provider.WithErrorHandler(func(_ context.Context, err error) {
			log.Info("connector: oauth error", slog.String("error", clipErr(err)))
		}),
	)
	if err != nil {
		return nil, err
	}
	s.op = op
	s.opMux = op.Handler()
	s.mcp = s.newMCPHandler()
	return s, nil
}

// Resource is the connector's address (the MCP endpoint), which is what a
// user pastes into the AI app.
func (s *Server) Resource() string { return s.resource }

// Registry exposes the tab links (tests).
func (s *Server) Registry() *Registry { return s.reg }

// Register mounts every route. nil mounts nothing.
func Register(engine *gin.Engine, api gin.IRouter, s *Server) {
	if s == nil {
		return
	}
	engine.GET(wellKnownPRM, s.protectedResourceMetadata)
	engine.GET(wellKnownPRM+MCPPath, s.protectedResourceMetadata)
	engine.GET(wellKnownAS, s.authorizationServerMetadata)
	// Only the endpoints the metadata names are routed to the library; its
	// OpenID discovery, JWKS and registration endpoints stay unrouted.
	for _, p := range []string{"/authorize", "/authorize/:session"} {
		engine.GET(EndpointPrefix+p, s.oauth)
		engine.POST(EndpointPrefix+p, s.oauth)
	}
	engine.POST(EndpointPrefix+"/token", s.oauth)
	engine.POST(EndpointPrefix+"/revoke", s.oauth)
	for _, m := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		engine.Handle(m, MCPPath, s.MCP)
	}

	g := api.Group("/connector")
	g.GET("/consent", s.requireUser, s.ConsentInfo)
	g.POST("/consent", s.requireUser, s.ConsentDecision)
	g.GET("/grants", s.requireUser, s.ListGrants)
	g.DELETE("/grants/:id", s.requireUser, s.RevokeGrant)
	g.GET("/status", s.requireUser, s.Status)
	g.GET("/link", s.requireUser, s.Link)
	g.POST("/result", s.requireUser, s.Result)
	g.POST("/stop", s.requireUser, s.Stop)
}

func (s *Server) oauth(c *gin.Context) {
	c.Header("Referrer-Policy", "no-referrer")
	s.opMux.ServeHTTP(c.Writer, c.Request)
}

// IsConnectorPath reports whether a request is for the connector's OAuth,
// discovery or MCP endpoints (the site's browser CORS allowlist is not
// applied to them: they have their own rules).
func IsConnectorPath(path string) bool {
	return path == MCPPath || strings.HasPrefix(path, EndpointPrefix+"/") || strings.HasPrefix(path, "/.well-known/oauth-")
}

// SkipLog tells gin's stdout logger to skip the sign-in continuation path,
// which carries the session id.
func SkipLog(c *gin.Context) bool {
	return strings.HasPrefix(c.Request.URL.Path, authorizeCallbackPrefix)
}

// RedactPath is installed at engine level right after the access log: once
// the handler has run, the sign-in continuation path loses its session id so
// mm_api_requests never stores it (moved from the MM184 spike, design §8).
func RedactPath() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		if strings.HasPrefix(c.Request.URL.Path, authorizeCallbackPrefix) {
			c.Request.URL.Path, c.Request.URL.RawPath = redactedCallbackPath, ""
		}
	}
}

// protectedResourceMetadata is RFC 9728 (the MCP specification's MUST).
// offline_access is not listed (the specification's rule), so Claude asks for
// exactly the three permissions.
func (s *Server) protectedResourceMetadata(c *gin.Context) {
	c.Header("Cache-Control", "public, max-age=300")
	c.JSON(http.StatusOK, gin.H{
		"resource":                 s.resource,
		"authorization_servers":    []string{s.issuer},
		"scopes_supported":         ScopeIDs(),
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Media Manipulator Darkroom",
	})
}

// authorizationServerMetadata is RFC 8414. client_id_metadata_document_supported
// with "none" as the only token endpoint method is what makes Claude and
// ChatGPT use their metadata documents; there is no registration_endpoint.
func (s *Server) authorizationServerMetadata(c *gin.Context) {
	c.Header("Cache-Control", "public, max-age=300")
	c.JSON(http.StatusOK, gin.H{
		"issuer":                                         s.issuer,
		"authorization_endpoint":                         s.issuer + EndpointPrefix + "/authorize",
		"token_endpoint":                                 s.issuer + EndpointPrefix + "/token",
		"revocation_endpoint":                            s.issuer + EndpointPrefix + "/revoke",
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"scopes_supported":                               ScopeIDs(),
		"client_id_metadata_document_supported":          true,
		"authorization_response_iss_parameter_supported": true,
	})
}

func clipErr(err error) string {
	if err == nil {
		return ""
	}
	return clip(err.Error(), 300)
}
