package config

// ConnectorConfig is the AI app connector's configuration (MM208,
// docs/design/DARKROOM_AGENT_MCP.md §7, internal/connector). With MCP_ENABLED
// unset (the default) nothing mounts: the MCP endpoint, the OAuth endpoints,
// the discovery documents and /api/connector/* are all the router's 404.
// MCP_PUBLIC=false (the default) keeps it to operators: a non-operator gets
// 404 from the consent page's API, the tab link and the MCP endpoint.
type ConnectorConfig struct {
	// Enabled is MCP_ENABLED (default false).
	Enabled bool
	// Public is MCP_PUBLIC (default false): false = operators only.
	Public bool
	// CallsPerMinute bounds tool calls per connected app (per grant), in Redis
	// (MCP_CALLS_PER_MINUTE, default 20).
	CallsPerMinute int
	// ResultTimeoutSeconds is how long a tool call waits for the linked tab's
	// answer (MCP_RESULT_TIMEOUT_SECONDS, default 15).
	ResultTimeoutSeconds int
	// ExtraOrigins are browser origins the MCP endpoint accepts on top of the
	// built-in AI app list (MCP_EXTRA_ORIGINS, CSV, default empty).
	ExtraOrigins []string
	// ClientHosts are the hosts whose client ID metadata documents the
	// authorization server will fetch (MCP_CLIENT_HOSTS, CSV, default
	// claude.ai,claude.com,chatgpt.com). Any other client_id is refused, so the
	// server never fetches an address an outsider chose.
	ClientHosts []string
	// AccessTokenSeconds is the access token lifetime (MCP_ACCESS_TOKEN_SECONDS,
	// default 900).
	AccessTokenSeconds int
	// RefreshTokenDays is the refresh token lifetime; each use replaces it
	// (MCP_REFRESH_TOKEN_DAYS, default 30).
	RefreshTokenDays int
	// ConsentURL is the site's consent page (MCP_CONSENT_URL, default
	// https://media-manipulator.com/connect/authorize). The sign-in in
	// progress is added as ?session=.
	ConsentURL string

	// Daily calls per tier (ticket decision 7; Mitch confirmed 0/20/200/600 on
	// 2026-12-09). TIER_<T>_CONNECTOR_CALLS_PER_DAY; -1 unlimited. Guests are
	// always 0 (a connector needs an account), whatever the env says.
	TierFreeCalls, TierPremiumCalls, TierProCalls int
}

// DefaultConnectorClientHosts are the AI apps whose client metadata the
// server fetches by default (Claude and ChatGPT, read 2026-12-09).
var DefaultConnectorClientHosts = []string{"claude.ai", "claude.com", "chatgpt.com"}

func loadConnectorConfig() ConnectorConfig {
	hosts := splitCSVLower(getEnv("MCP_CLIENT_HOSTS", ""))
	if len(hosts) == 0 {
		hosts = append([]string{}, DefaultConnectorClientHosts...)
	}
	return ConnectorConfig{
		Enabled:              getEnvBool("MCP_ENABLED", false),
		Public:               getEnvBool("MCP_PUBLIC", false),
		CallsPerMinute:       getEnvInt("MCP_CALLS_PER_MINUTE", 20),
		ResultTimeoutSeconds: getEnvInt("MCP_RESULT_TIMEOUT_SECONDS", 15),
		ExtraOrigins:         splitCSVLower(getEnv("MCP_EXTRA_ORIGINS", "")),
		ClientHosts:          hosts,
		AccessTokenSeconds:   getEnvInt("MCP_ACCESS_TOKEN_SECONDS", 900),
		RefreshTokenDays:     getEnvInt("MCP_REFRESH_TOKEN_DAYS", 30),
		ConsentURL:           getEnv("MCP_CONSENT_URL", "https://media-manipulator.com/connect/authorize"),
		TierFreeCalls:        getEnvIntDefault("TIER_FREE_CONNECTOR_CALLS_PER_DAY", 20),
		TierPremiumCalls:     getEnvIntDefault("TIER_PREMIUM_CONNECTOR_CALLS_PER_DAY", 200),
		TierProCalls:         getEnvIntDefault("TIER_PRO_CONNECTOR_CALLS_PER_DAY", 600),
	}
}
