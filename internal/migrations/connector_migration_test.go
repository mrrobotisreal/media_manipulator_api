package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MM208: the add_connector migration is written, never run on the server by
// the agent, so these assertions keep its contract (ticket decisions 4, 6, 7,
// 8) honest: hashes only, the mm_users cascade, the new metric, and a down
// that restores the MM104 metric list exactly.
func TestConnectorMigration(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up := read("20261210001_add_connector.up.sql")
	down := read("20261210001_add_connector.down.sql")
	for _, want := range []string{
		"BEGIN;", "COMMIT;",
		"CREATE TABLE IF NOT EXISTS mm_connector_sessions",
		"id_hash     text PRIMARY KEY CHECK (char_length(id_hash) = 64)",
		"CREATE TABLE IF NOT EXISTS mm_connector_grants",
		"user_id             uuid NOT NULL REFERENCES mm_users(id) ON DELETE CASCADE",
		"auth_code_hash      text UNIQUE CHECK (auth_code_hash IS NULL OR char_length(auth_code_hash) = 64)",
		"refresh_token_hash  text UNIQUE CHECK (refresh_token_hash IS NULL OR char_length(refresh_token_hash) = 64)",
		"app                 text NOT NULL CHECK (app IN ('claude', 'chatgpt', 'other'))",
		"revoked_at          timestamptz",
		"CREATE TABLE IF NOT EXISTS mm_connector_tokens",
		"token_hash  text PRIMARY KEY CHECK (char_length(token_hash) = 64)",
		"grant_id    uuid NOT NULL REFERENCES mm_connector_grants(id) ON DELETE CASCADE",
		"CREATE TABLE IF NOT EXISTS mm_connector_calls",
		"user_id      uuid NOT NULL REFERENCES mm_users(id) ON DELETE CASCADE",
		"outcome      text NOT NULL CHECK (outcome IN ('ok', 'refused', 'error'))",
		"'assistant_turns', 'connector_calls'",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("up migration is missing %q", want)
		}
	}
	// Hashes only: no column may hold a raw secret.
	for _, banned := range []string{"refresh_token ", "access_token", "auth_code ", "client_secret"} {
		if strings.Contains(up, banned) {
			t.Errorf("up migration has a raw secret column %q", banned)
		}
	}
	for _, want := range []string{
		"BEGIN;", "COMMIT;",
		"DELETE FROM mm_usage_counters WHERE metric = 'connector_calls';",
		"CHECK (metric IN ('ops', 'ai_ops', 'bytes_in', 'export', 'vector_export', 'assistant_turns'));",
		"DROP TABLE IF EXISTS mm_connector_calls;",
		"DROP TABLE IF EXISTS mm_connector_tokens;",
		"DROP TABLE IF EXISTS mm_connector_grants;",
		"DROP TABLE IF EXISTS mm_connector_sessions;",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("down migration is missing %q", want)
		}
	}
	// Calls and tokens go before the grants they reference.
	if strings.Index(down, "DROP TABLE IF EXISTS mm_connector_calls;") > strings.Index(down, "DROP TABLE IF EXISTS mm_connector_grants;") ||
		strings.Index(down, "DROP TABLE IF EXISTS mm_connector_tokens;") > strings.Index(down, "DROP TABLE IF EXISTS mm_connector_grants;") {
		t.Error("down must drop calls and tokens before grants")
	}
}
