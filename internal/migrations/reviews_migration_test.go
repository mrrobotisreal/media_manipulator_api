package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MM149: the add_reviews migration is written, never run on the server by the
// agent, so these assertions keep its contract (design REVIEWS.md §5) honest.
func TestReviewsMigration(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up := read("20261129001_add_reviews.up.sql")
	down := read("20261129001_add_reviews.down.sql")
	for _, want := range []string{
		"BEGIN;", "COMMIT;",
		"CREATE TABLE IF NOT EXISTS mm_reviews",
		"user_id        uuid NOT NULL REFERENCES mm_users(id) ON DELETE CASCADE",
		"rating         smallint NOT NULL CHECK (rating BETWEEN 1 AND 5)",
		"body           text CHECK (body IS NULL OR char_length(body) <= 600)",
		"display_mode   text NOT NULL CHECK (display_mode IN ('name_initial', 'first_name', 'anonymous'))",
		"role           text CHECK (role IS NULL OR char_length(role) <= 40)",
		"tier_at_submit text NOT NULL CHECK (tier_at_submit IN ('free', 'premium', 'pro'))",
		"status         text NOT NULL CHECK (status IN ('pending', 'approved', 'rejected', 'private'))",
		"'spam', 'personal_info', 'off_topic', 'abusive', 'duplicate', 'other'",
		"featured       boolean NOT NULL DEFAULT false",
		"is_staff       boolean NOT NULL DEFAULT false",
		"has_link       boolean NOT NULL DEFAULT false",
		"source         text NOT NULL CHECK (source IN ('result', 'studio_export', 'photo_export', 'vector_export', 'account', 'link'))",
		"CHECK (NOT featured OR status = 'approved')",
		"ON mm_reviews (user_id) WHERE deleted_at IS NULL",
		"ON mm_reviews (status, created_at DESC)",
		"ON mm_reviews (featured, featured_rank) WHERE featured AND deleted_at IS NULL",
		"CREATE TABLE IF NOT EXISTS mm_review_prompt_state",
		"user_id          uuid PRIMARY KEY REFERENCES mm_users(id) ON DELETE CASCADE",
		"'shown', 'not_now', 'never', 'abandoned', 'submitted'",
		"opted_out        boolean NOT NULL DEFAULT false",
		"ADD CONSTRAINT mm_notify_outbox_type_check",
		"'contact_submitted',\n                    'review_submitted'));",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("up migration is missing %q", want)
		}
	}
	if strings.Contains(up, "UNIQUE INDEX IF NOT EXISTS mm_reviews_one_live_per_user") == false {
		t.Error("one live review per account needs the partial unique index")
	}
	// Reviews are outside the retention sweeper: never a ledger kind.
	if strings.Contains(strings.SplitN(up, "BEGIN;", 2)[1], "mm_retained_objects") {
		t.Error("reviews must not be registered in mm_retained_objects")
	}
	del := strings.Index(down, "DELETE FROM mm_notify_outbox WHERE type = 'review_submitted'")
	add := strings.Index(down, "ADD CONSTRAINT mm_notify_outbox_type_check")
	if del < 0 || add < 0 || del > add {
		t.Error("down must delete review_submitted rows before narrowing the CHECK")
	}
	// The down type list equals the AA16 original.
	if !strings.Contains(down, "'subscription_cancelled', 'payment_failed', 'billing_webhook_failed', 'contact_submitted'));") ||
		strings.Contains(down[add:], "'review_submitted'") {
		t.Error("down must restore the AA16 outbox type list exactly")
	}
	for _, want := range []string{"DROP TABLE IF EXISTS mm_review_prompt_state", "DROP TABLE IF EXISTS mm_reviews"} {
		if !strings.Contains(down, want) {
			t.Errorf("down migration is missing %q", want)
		}
	}
}
