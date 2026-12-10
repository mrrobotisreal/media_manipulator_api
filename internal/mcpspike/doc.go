// Package mcpspike is the Darkroom agent SPIKE (MM184,
// docs/design/DARKROOM_AGENT_MCP.md, ADR-0024 draft): an outside AI app
// (Claude, ChatGPT) reads and edits the Darkroom project open in an operator's
// browser tab through a remote MCP server.
//
//	AI app ──POST /api/mcp-spike/mcp/<token>──▶ MCP server (official Go SDK, stateless)
//	                                             │ get_project / add_text
//	                                             ▼
//	                                  Registry (operator → newest linked tab)
//	                                             │ SSE: read | edits
//	                                             ▼
//	Darkroom tab ◀── GET /api/mcp-spike/link ── applies one undo step,
//	             ──▶ POST /api/mcp-spike/result {linkId, callId, applied, errors?, digest?}
//
// Everything here is dark and throwaway by design:
//   - nothing mounts unless MCP_SPIKE_ENABLED=true (config.MCPSpikeConfig);
//   - every route but the MCP endpoint answers gin's own 404 to anyone who is
//     not a verified operator (ADR-0005), the Lab gate pattern;
//   - the MCP endpoint is reached only through a random token an operator
//     minted; only its SHA-256 is kept, in memory, and the owner must still be
//     an operator on every call;
//   - the link carries only `read` and one `edits` list (at most 24 ops,
//     validated with Medi's studio op schema), so no GPU job, export or
//     suggested action can start from here.
//
// State lives in this process: tokens, links and pending calls are lost on a
// restart and are not shared between API processes (design doc §5).
//
// Removal (design doc §8): delete this package, cmd/api/mcp_spike_wiring.go
// and its test, config/mcp_spike.go and the MCPSpike field, the gin logger
// skip in setupRouter, and the go-sdk requirement in go.mod.
package mcpspike
