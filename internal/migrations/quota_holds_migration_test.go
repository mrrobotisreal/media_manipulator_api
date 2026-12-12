package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MM237: the add_quota_holds migration is written, never run on the server by
// the agent, so these assertions keep its contract honest.
func TestQuotaHoldsMigration(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up := read("20261211001_add_quota_holds.up.sql")
	down := read("20261211001_add_quota_holds.down.sql")
	for _, want := range []string{
		"BEGIN;", "COMMIT;",
		"CREATE TABLE IF NOT EXISTS mm_quota_holds",
		"job_id       text NOT NULL",
		"subject_kind text NOT NULL CHECK (subject_kind IN ('user', 'session', 'ip'))",
		"units        integer NOT NULL CHECK (units > 0)",
		"PRIMARY KEY (job_id, subject_kind, subject_key, metric, day)",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("up migration is missing %q", want)
		}
	}
	body := strings.SplitN(up, "BEGIN;", 2)[1]
	for _, bad := range []string{"ALTER TABLE mm_usage_counters", "ALTER TABLE mm_conversion_jobs", "REFERENCES"} {
		if strings.Contains(body, bad) {
			t.Errorf("up migration must stay additive and unlinked: found %q", bad)
		}
	}
	if !strings.Contains(down, "DROP TABLE IF EXISTS mm_quota_holds") {
		t.Error("down must drop the table")
	}
}
