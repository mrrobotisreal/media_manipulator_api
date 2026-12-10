package main

import (
	"log/slog"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrrobotisreal/media_manipulator_api/internal/assistant"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/connector"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// connectorServer is the MM208 AI app connector (internal/connector); main
// builds it, setupRouter mounts it. nil (MCP_ENABLED unset, or no database)
// mounts nothing: every connector path is the router's own 404.
var connectorServer *connector.Server

// requestDrain ends GET event streams when shutdown starts and lists what is
// still open (internal/middleware/drain.go). A package variable like
// connectorServer, so setupRouter's signature stays as every test spells it;
// nil (tests) passes every request through.
var requestDrain *middleware.Drain

// newConnectorWiring builds the connector only when MCP_ENABLED=true and the
// accounts database is up (grants live in Postgres; without it the connector
// stays off rather than half-working).
func newConnectorWiring(cfg *config.Config, pool *pgxpool.Pool, store *telemetry.Store, reg *tiers.Registry, limiter connector.WindowLimiter, logging *slog.Logger) *connector.Server {
	if !cfg.Connector.Enabled {
		logging.Info("connector: disabled (MCP_ENABLED unset)")
		return nil
	}
	if pool == nil || !store.Enabled() {
		logging.Warn("connector: MCP_ENABLED is set but there is no database; the connector stays off")
		return nil
	}
	s, err := connector.New(connector.Deps{
		Cfg: cfg.Connector, PublicAPIBaseURL: cfg.PublicAPIBaseURL,
		Store: &connector.PGStore{Pool: pool}, Accounts: store, Tiers: reg,
		Ops: assistant.NewOpsValidator(), Limiter: limiter, Log: logging,
	})
	if err != nil {
		logging.Error("connector: could not start; the connector stays off", slog.String("error", err.Error()))
		return nil
	}
	logging.Info("connector: ENABLED", slog.String("address", s.Resource()), slog.Bool("public", cfg.Connector.Public))
	return s
}

// mountConnector registers the connector's routes when it is built: the
// discovery documents, /connect/* and /mcp at the root, /api/connector/* on
// the api group.
func mountConnector(engine *gin.Engine, api gin.IRouter) {
	if connectorServer != nil {
		connector.Register(engine, api, connectorServer)
	}
}

// exceptConnectorPaths runs h on every request except the connector's OAuth,
// discovery and MCP endpoints, which an AI app calls server-to-server (or from
// its own origin) under their own rules, not the site's browser CORS list.
func exceptConnectorPaths(h gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if connector.IsConnectorPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		h(c)
	}
}
