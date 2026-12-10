package connector

import "strings"

// The three permissions (ticket decision 5). The consent page shows each in
// plain words with the app's name; the MCP endpoint checks them per tool.
const (
	// ScopeRead: read your Darkroom projects (get_project).
	ScopeRead = "darkroom:read"
	// ScopeEdit: edit the project you have open (add_text and every later edit tool).
	ScopeEdit = "darkroom:edit"
	// ScopeTools: run tools and spend your daily allowance (MM199's converter
	// tools; no tool needs it yet).
	ScopeTools = "tools:run"
)

// ScopeIDs lists the permissions in the order the consent page shows them.
func ScopeIDs() []string { return []string{ScopeRead, ScopeEdit, ScopeTools} }

func knownScope(s string) bool {
	for _, k := range ScopeIDs() {
		if s == k {
			return true
		}
	}
	return false
}

// grantedScopes is what an approval grants for a request: the known scopes
// it asked for, in canonical order, or all three when it asked for none
// (PRM scopes_supported lists all three, which is what the apps request).
func grantedScopes(requested string) []string {
	asked := map[string]bool{}
	for _, s := range strings.Fields(requested) {
		if knownScope(s) {
			asked[s] = true
		}
	}
	var out []string
	for _, s := range ScopeIDs() {
		if len(asked) == 0 || asked[s] {
			out = append(out, s)
		}
	}
	return out
}

// hasScope reports whether a space-separated scope list holds s.
func hasScope(scopes, s string) bool {
	for _, f := range strings.Fields(scopes) {
		if f == s {
			return true
		}
	}
	return false
}
