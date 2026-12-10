package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MM180: the add_app_waitlist migration is written, never run on the server by
// the agent, so these assertions keep its contract honest.
func TestAppWaitlistMigration(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up := read("20261210002_add_app_waitlist.up.sql")
	down := read("20261210002_add_app_waitlist.down.sql")
	for _, want := range []string{
		"BEGIN;", "COMMIT;",
		"CREATE TABLE IF NOT EXISTS mm_app_waitlist",
		"email = lower(email)",
		"android                boolean NOT NULL DEFAULT false",
		"ios                    boolean NOT NULL DEFAULT false",
		"source                 text NOT NULL CHECK (source IN ('home', 'footer'))",
		"consent_version        text NOT NULL",
		"confirmed_at           timestamptz,",
		"confirm_token_hash     text NOT NULL CHECK (char_length(confirm_token_hash) = 64)",
		"unsubscribe_token_hash text NOT NULL CHECK (char_length(unsubscribe_token_hash) = 64)",
		"CHECK (android OR ios)",
		"CREATE UNIQUE INDEX IF NOT EXISTS mm_app_waitlist_email_key",
		"ON mm_app_waitlist (confirm_sent_at) WHERE confirmed_at IS NULL",
		"ON mm_app_waitlist (created_at)",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("up migration is missing %q", want)
		}
	}
	body := strings.SplitN(up, "BEGIN;", 2)[1]
	for _, bad := range []string{"mm_retained_objects", "user_id", "REFERENCES mm_users", "token text"} {
		if strings.Contains(body, bad) {
			t.Errorf("up migration must not contain %q (an address list, not an account table; only token hashes)", bad)
		}
	}
	if !strings.Contains(down, "DROP TABLE IF EXISTS mm_app_waitlist") {
		t.Error("down must drop the table")
	}
}
