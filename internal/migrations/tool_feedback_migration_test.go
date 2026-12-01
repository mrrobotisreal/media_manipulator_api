package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MM164: the add_tool_feedback migration is written, never run on the server
// by the agent, so these assertions keep its contract (design
// TOOL_FEEDBACK.md §4) honest.
func TestToolFeedbackMigration(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up := read("20261201001_add_tool_feedback.up.sql")
	down := read("20261201001_add_tool_feedback.down.sql")
	for _, want := range []string{
		"BEGIN;", "COMMIT;",
		"CREATE TABLE IF NOT EXISTS mm_tool_feedback",
		"kind              text NOT NULL CHECK (kind IN ('result', 'general'))",
		"verdict IN ('up', 'down', 'failed')",
		"general_kind IN ('idea', 'problem', 'other')",
		"reasons           text[] NOT NULL DEFAULT '{}'",
		"char_length(body) <= 1200",
		"char_length(reply_email) <= 254",
		"input_size_bucket IN ('<10MB', '10-100MB', '100MB-1GB', '>1GB')",
		"char_length(page_path) <= 200",
		"surface IN ('result', 'studio_export', 'photo_export', 'vector_export', 'failed', 'footer', 'account')",
		"user_id           uuid REFERENCES mm_users(id) ON DELETE SET NULL",
		"tier IN ('anonymous', 'free', 'premium', 'pro')",
		"status            text NOT NULL DEFAULT 'new' CHECK (status IN ('new', 'read', 'actioned', 'archived'))",
		"has_link          boolean NOT NULL DEFAULT false",
		"CREATE UNIQUE INDEX IF NOT EXISTS mm_tool_feedback_one_per_viewer",
		"ON mm_tool_feedback (job_id, (COALESCE(user_id::text, session_id))) WHERE kind = 'result'",
		"ON mm_tool_feedback (tool, created_at DESC)",
		"ON mm_tool_feedback (status, created_at DESC)",
		"ON mm_tool_feedback (kind, created_at DESC)",
		"'review_submitted', 'tool_feedback_received'));",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("up migration is missing %q", want)
		}
	}
	// Feedback is not a retained object: the purger nulls text, nothing is ledgered.
	if strings.Contains(strings.SplitN(up, "BEGIN;", 2)[1], "mm_retained_objects") {
		t.Error("tool feedback must not be registered in mm_retained_objects")
	}
	del := strings.Index(down, "DELETE FROM mm_notify_outbox WHERE type = 'tool_feedback_received'")
	add := strings.Index(down, "ADD CONSTRAINT mm_notify_outbox_type_check")
	if del < 0 || add < 0 || del > add {
		t.Error("down must delete tool_feedback_received rows before narrowing the CHECK")
	}
	if !strings.Contains(down[add:], "'review_submitted'));") || strings.Contains(down[add:], "tool_feedback_received") {
		t.Error("down must restore the MM149 outbox type list exactly")
	}
	if !strings.Contains(down, "DROP TABLE IF EXISTS mm_tool_feedback") {
		t.Error("down must drop the table")
	}
}
