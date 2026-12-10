package config

// MCPSpikeConfig is the Darkroom agent spike's configuration (MM184,
// docs/design/DARKROOM_AGENT_MCP.md, ADR-0024 draft). With MCP_SPIKE_ENABLED
// unset (the default) no /api/mcp-spike route mounts: every path answers the
// router's own 404. When on, only operators reach it (internal/mcpspike).
type MCPSpikeConfig struct {
	Enabled bool
	// CallsPerMinute bounds MCP tool calls per token owner
	// (MCP_SPIKE_CALLS_PER_MINUTE, default 20).
	CallsPerMinute int
	// ResultTimeoutSeconds is how long a tool call waits for the linked tab's
	// answer (MCP_SPIKE_RESULT_TIMEOUT_SECONDS, default 15).
	ResultTimeoutSeconds int
	// ExtraOrigins are browser origins the MCP endpoint accepts on top of the
	// built-in AI app list (MCP_SPIKE_EXTRA_ORIGINS, CSV, default empty).
	ExtraOrigins []string
}

func loadMCPSpikeConfig() MCPSpikeConfig {
	return MCPSpikeConfig{
		Enabled:              getEnvBool("MCP_SPIKE_ENABLED", false),
		CallsPerMinute:       getEnvInt("MCP_SPIKE_CALLS_PER_MINUTE", 20),
		ResultTimeoutSeconds: getEnvInt("MCP_SPIKE_RESULT_TIMEOUT_SECONDS", 15),
		ExtraOrigins:         splitCSVLower(getEnv("MCP_SPIKE_EXTRA_ORIGINS", "")),
	}
}
