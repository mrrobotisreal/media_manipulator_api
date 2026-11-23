package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// AA16: the notify outbox table exactly as designed (API_OUTBOX_AND_METRICS.md
// §2); the migration is written, never run by the agent, so these assertions
// keep its contract honest (up/down).
func TestNotifyOutboxMigration(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up := read("20261122001_add_notify_outbox.up.sql")
	down := read("20261122001_add_notify_outbox.down.sql")
	for _, want := range []string{
		"BEGIN;", "COMMIT;",
		"CREATE TABLE IF NOT EXISTS mm_notify_outbox",
		"id              uuid PRIMARY KEY",
		"type            text NOT NULL CHECK (type IN ('signup', 'subscription_created', 'plan_changed',",
		"'subscription_cancelled', 'payment_failed', 'billing_webhook_failed', 'contact_submitted'))",
		"occurred_at     timestamptz NOT NULL",
		"test_mode       boolean NOT NULL DEFAULT false",
		"payload         jsonb NOT NULL",
		"created_at      timestamptz NOT NULL DEFAULT now()",
		"attempts        integer NOT NULL DEFAULT 0",
		"next_attempt_at timestamptz NOT NULL DEFAULT now()",
		"delivered_at    timestamptz",
		"last_error      text",
		"ON mm_notify_outbox (next_attempt_at) WHERE delivered_at IS NULL",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("up migration missing %q", want)
		}
	}
	// No identifying column, ever (ADR AA-0013).
	for _, banned := range []string{"user_id", "email", "customer", "subscription_id"} {
		if strings.Contains(strings.SplitN(up, "BEGIN;", 2)[1], banned) {
			t.Errorf("up migration must not carry %q", banned)
		}
	}
	for _, want := range []string{"BEGIN;", "COMMIT;", "DROP INDEX IF EXISTS mm_notify_outbox_due_idx", "DROP TABLE IF EXISTS mm_notify_outbox"} {
		if !strings.Contains(down, want) {
			t.Errorf("down migration missing %q", want)
		}
	}
}
