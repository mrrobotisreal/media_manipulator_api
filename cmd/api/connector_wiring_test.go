package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/assistant"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/connector"
	"github.com/mrrobotisreal/media_manipulator_api/internal/limits"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

type connectorVerifier map[string]*middleware.Principal

func (v connectorVerifier) Verify(_ context.Context, tok string) (*middleware.Principal, error) {
	if p, ok := v[tok]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, errors.New("bad token")
}

var connectorUsers = connectorVerifier{
	"op":   {UID: "u-op", Email: "op@example.com", EmailVerified: true},
	"free": {UID: "u-free", Email: "free@example.com", EmailVerified: true},
}

// wiringAccounts: every site sign-in has an account row; nobody is counted.
type wiringAccounts struct{}

func (wiringAccounts) UserByID(context.Context, string) (*models.User, error) { return nil, nil }
func (wiringAccounts) UserByFirebaseUID(_ context.Context, uid string) (*models.User, error) {
	return &models.User{ID: "33333333-3333-4333-8333-333333333333", FirebaseUID: uid}, nil
}
func (wiringAccounts) IncrementUsage(context.Context, models.UsageSubjectKind, string, string, time.Time) (int64, error) {
	return 0, nil
}
func (wiringAccounts) DecrementUsage(context.Context, models.UsageSubjectKind, string, string, time.Time) (int64, error) {
	return 0, nil
}

// connectorRouter is the real router (setupRouter) with the connector built
// from cfg (memory store) and a fake Firebase verifier.
func connectorRouter(t *testing.T, cfg *config.Config, on bool) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prev := connectorServer
	t.Cleanup(func() { connectorServer = prev })
	reg := tiers.New(cfg)
	connectorServer = nil
	if on {
		s, err := connector.New(connector.Deps{Cfg: cfg.Connector, PublicAPIBaseURL: cfg.PublicAPIBaseURL, Store: connector.NewMemoryStore(),
			Accounts: wiringAccounts{}, Tiers: reg, Ops: assistant.NewOpsValidator(), Log: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		connectorServer = s
	}
	return setupRouter(
		cfg, nil, nil, nil, nil, nil, nil, nil, reg, nil, connectorUsers, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, limits.New(nil, cfg, nil, nil), metrics.New(), nil,
	)
}

func connectorServe(r *gin.Engine, method, path, bearer, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

var connectorRoutes = []struct{ m, p string }{
	{"GET", "/.well-known/oauth-protected-resource"}, {"GET", "/.well-known/oauth-protected-resource/mcp"},
	{"GET", "/.well-known/oauth-authorization-server"}, {"GET", "/connect/authorize"}, {"POST", "/connect/token"},
	{"POST", "/mcp"}, {"GET", "/api/connector/grants"}, {"GET", "/api/connector/consent"}, {"GET", "/api/connector/status"},
	// The spike's routes are gone for good.
	{"GET", "/api/mcp-spike/status"}, {"POST", "/api/mcp-spike/mcp/" + strings.Repeat("A", 43)},
}

// MM208 decision 10: with MCP_ENABLED unset nothing mounts on the real router,
// not even for an operator.
func TestConnectorRoutesOffByDefault(t *testing.T) {
	cfg := config.Load()
	cfg.Connector.Enabled = false
	cfg.OperatorEmails = []string{"op@example.com"}
	r := connectorRouter(t, cfg, false)
	for _, rt := range connectorRoutes {
		if w := connectorServe(r, rt.m, rt.p, "op", ""); w.Code != http.StatusNotFound || w.Body.String() != "404 page not found" {
			t.Errorf("%s %s with the connector off = %d %q", rt.m, rt.p, w.Code, w.Body.String())
		}
	}
}

// Switched on: discovery is public, /mcp asks for a sign-in, the account API
// is the router's 404 for everyone but operators (MCP_PUBLIC unset), and the
// site's CORS list is not applied to the connector's own paths.
func TestConnectorOnRealRouter(t *testing.T) {
	cfg := config.Load()
	cfg.Connector.Enabled = true
	cfg.Connector.Public = false
	cfg.OperatorEmails = []string{"op@example.com"}
	cfg.PublicAPIBaseURL = "https://api.example.test"
	r := connectorRouter(t, cfg, true)
	if w := connectorServe(r, "GET", "/.well-known/oauth-protected-resource/mcp", "", "https://claude.ai"); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"resource":"https://api.example.test/mcp"`) || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("protected resource metadata = %d %s (CORS %q)", w.Code, w.Body.String(), w.Header().Get("Access-Control-Allow-Origin"))
	}
	if w := connectorServe(r, "GET", "/.well-known/oauth-authorization-server", "", ""); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"issuer":"https://api.example.test"`) {
		t.Fatalf("authorization server metadata = %d %s", w.Code, w.Body.String())
	}
	w := connectorServe(r, "POST", "/mcp", "", "https://claude.ai")
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("/mcp without a token = %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	// A site sign-in token is not a connector token.
	if w := connectorServe(r, "POST", "/mcp", "op", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("/mcp with a site token = %d", w.Code)
	}
	if w := connectorServe(r, "POST", "/mcp", "", "https://evil.example"); w.Code != http.StatusForbidden {
		t.Fatalf("unknown Origin = %d", w.Code)
	}
	for _, who := range []string{"", "free"} {
		if w := connectorServe(r, "GET", "/api/connector/grants", who, ""); w.Code != http.StatusNotFound || w.Body.String() != "404 page not found" {
			t.Errorf("%q grants = %d %q", who, w.Code, w.Body.String())
		}
	}
	if w := connectorServe(r, "GET", "/api/connector/grants", "op", "https://www.media-manipulator.com"); w.Code != http.StatusOK ||
		w.Header().Get("Access-Control-Allow-Origin") != "https://www.media-manipulator.com" {
		t.Fatalf("operator grants = %d %s (CORS %q)", w.Code, w.Body.String(), w.Header().Get("Access-Control-Allow-Origin"))
	}
}
