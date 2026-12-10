package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/limits"
	"github.com/mrrobotisreal/media_manipulator_api/internal/mcpspike"
	"github.com/mrrobotisreal/media_manipulator_api/internal/metrics"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

type spikeVerifier map[string]*middleware.Principal

func (v spikeVerifier) Verify(_ context.Context, tok string) (*middleware.Principal, error) {
	if p, ok := v[tok]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, errors.New("bad token")
}

var spikeUsers = spikeVerifier{
	"op":   {UID: "u-op", Email: "op@example.com", EmailVerified: true},
	"free": {UID: "u-free", Email: "free@example.com", EmailVerified: true},
}

// spikeRouter is the real router (setupRouter) with the spike built from cfg
// and a fake Firebase verifier.
func spikeRouter(t *testing.T, cfg *config.Config) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prev := mcpSpikeHandler
	t.Cleanup(func() { mcpSpikeHandler = prev })
	reg := tiers.New(cfg)
	mcpSpikeHandler = newMCPSpikeWiring(cfg, reg, slog.New(slog.DiscardHandler))
	return setupRouter(
		cfg, nil, nil, nil, nil, nil, nil, nil, reg, nil, spikeUsers, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, limits.New(nil, cfg, nil, nil), metrics.New(), nil,
	)
}

func spikeServe(r *gin.Engine, method, path, bearer, origin, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

var spikeRoutes = []struct{ m, p string }{
	{"GET", "/api/mcp-spike/status"}, {"POST", "/api/mcp-spike/token"}, {"DELETE", "/api/mcp-spike/token"},
	{"GET", "/api/mcp-spike/link?projectId=p1"}, {"POST", "/api/mcp-spike/result"},
	{"POST", "/api/mcp-spike/mcp/" + strings.Repeat("A", 43)},
}

// MM184 acceptance 2: with MCP_SPIKE_ENABLED unset nothing mounts on the real
// router, not even for an operator.
func TestMCPSpikeRoutesDarkByDefault(t *testing.T) {
	cfg := config.Load()
	cfg.MCPSpike.Enabled = false
	cfg.OperatorEmails = []string{"op@example.com"}
	r := spikeRouter(t, cfg)
	if mcpSpikeHandler != nil {
		t.Fatal("the spike was built with the switch off")
	}
	for _, rt := range spikeRoutes {
		if w := spikeServe(r, rt.m, rt.p, "op", "", ""); w.Code != http.StatusNotFound || w.Body.String() != "404 page not found" {
			t.Errorf("%s %s with the spike off = %d %q", rt.m, rt.p, w.Code, w.Body.String())
		}
	}
}

// Switched on: the operator reaches the routes, everyone else gets the
// router's own 404; the MCP endpoint answers an AI app's browser Origin
// (claude.ai is not on the site's CORS list) and refuses an unknown Origin.
func TestMCPSpikeOnRealRouter(t *testing.T) {
	cfg := config.Load()
	cfg.MCPSpike.Enabled = true
	cfg.OperatorEmails = []string{"op@example.com"}
	cfg.PublicAPIBaseURL = "https://api.example.test"
	r := spikeRouter(t, cfg)
	for _, who := range []string{"", "free"} {
		for _, rt := range spikeRoutes {
			if w := spikeServe(r, rt.m, rt.p, who, "", ""); w.Code != http.StatusNotFound || w.Body.String() != "404 page not found" {
				t.Errorf("%q %s %s = %d %q", who, rt.m, rt.p, w.Code, w.Body.String())
			}
		}
	}
	if w := spikeServe(r, "GET", "/api/mcp-spike/status", "op", "https://www.media-manipulator.com", ""); w.Code != http.StatusOK ||
		w.Header().Get("Access-Control-Allow-Origin") != "https://www.media-manipulator.com" {
		t.Fatalf("operator status = %d (CORS %q)", w.Code, w.Header().Get("Access-Control-Allow-Origin"))
	}
	w := spikeServe(r, "POST", "/api/mcp-spike/token", "op", "", "")
	var minted struct{ URL string }
	_ = json.Unmarshal(w.Body.Bytes(), &minted)
	path := strings.TrimPrefix(minted.URL, "https://api.example.test")
	if w.Code != http.StatusOK || !strings.HasPrefix(path, mcpspike.MCPPathPrefix) {
		t.Fatalf("mint = %d %s", w.Code, w.Body.String())
	}
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	ok := spikeServe(r, "POST", path, "", "https://claude.ai", list)
	body, _ := io.ReadAll(ok.Body)
	if ok.Code != http.StatusOK || !strings.Contains(string(body), `"get_project"`) || !strings.Contains(string(body), `"add_text"`) {
		t.Fatalf("tools/list from claude.ai = %d %s", ok.Code, body)
	}
	if bad := spikeServe(r, "POST", path, "", "https://evil.example", list); bad.Code != http.StatusForbidden {
		t.Fatalf("unknown Origin = %d", bad.Code)
	}
}
