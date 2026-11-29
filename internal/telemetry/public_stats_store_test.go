package telemetry

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// No DB in tests: pin what the public counter counts (MM145 decision 7).
func TestPublicJobsCompletedSQLCountsBothSourcesOnce(t *testing.T) {
	q := publicJobsCompletedSQL
	for _, want := range []string{
		"SELECT count(*) FROM mm_conversion_jobs WHERE status = 'completed'",
		"SELECT count(*) FROM vector_exports",
		"+",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("query lost %q", want)
		}
	}
	// studio_exports renders are already jobs (tool='studio_export').
	if strings.Contains(q, "studio_exports") {
		t.Error("studio_exports would double count studio renders")
	}
}

func TestPublicJobsCompletedDisabledStore(t *testing.T) {
	var s *Store
	if _, err := s.PublicJobsCompleted(context.Background()); !errors.Is(err, ErrNoStore) {
		t.Fatalf("want ErrNoStore, got %v", err)
	}
}
