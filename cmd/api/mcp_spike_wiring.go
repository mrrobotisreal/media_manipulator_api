package main

import (
	"log/slog"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/assistant"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/mcpspike"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// mcpSpikeHandler is the MM184 Darkroom agent spike (internal/mcpspike); main
// builds it, setupRouter mounts it. nil (the default, and tests) mounts
// nothing. A package variable like feedbackHandler, so setupRouter's
// signature stays as every test spells it.
var mcpSpikeHandler *mcpspike.Handler

// requestDrain ends GET event streams when shutdown starts and lists what is
// still open (internal/middleware/drain.go). A package variable for the same
// reason as mcpSpikeHandler; nil (tests) passes every request through.
var requestDrain *middleware.Drain

// newMCPSpikeWiring builds the spike only when MCP_SPIKE_ENABLED=true; off, it
// returns nil and no /api/mcp-spike route exists.
func newMCPSpikeWiring(cfg *config.Config, reg *tiers.Registry, logging *slog.Logger) *mcpspike.Handler {
	if !cfg.MCPSpike.Enabled {
		logging.Info("mcp spike: disabled (MCP_SPIKE_ENABLED unset)")
		return nil
	}
	logging.Warn("mcp spike: ENABLED for operator accounts (MM184; in-memory tokens, one API process)")
	return mcpspike.New(cfg.MCPSpike, cfg.PublicAPIBaseURL, reg, assistant.NewOpsValidator(), logging)
}

// mountMCPSpike registers /api/mcp-spike/* when the spike is built.
func mountMCPSpike(api gin.IRouter) {
	if mcpSpikeHandler != nil {
		mcpspike.Register(api, mcpSpikeHandler)
	}
}

// exceptMCPPath runs h on every request except the spike's MCP endpoint, which
// applies the MCP transport's own Origin rule (internal/mcpspike) instead of
// the site's browser CORS allowlist.
func exceptMCPPath(h gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if mcpspike.IsMCPPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		h(c)
	}
}
