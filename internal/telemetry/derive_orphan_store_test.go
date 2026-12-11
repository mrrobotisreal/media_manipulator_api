package telemetry

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// MM227: the derive-orphan selection is pinned. Loosening any condition could
// select a real upload (it has a probe) or a voiceover (it has a proxy).
func TestDeriveOrphanPredicateIsPinned(t *testing.T) {
	where := deriveOrphanWhere()
	for _, cond := range []string{
		"media_kind = 'audio'",
		"s3_key_proxy IS NULL",
		"probe_json = '{}'::jsonb",
		"created_at < $1",
		"original_file_name LIKE ANY (ARRAY[",
	} {
		if !strings.Contains(where, cond) {
			t.Errorf("selection lost %q:\n%s", cond, where)
		}
	}
	for op, suffix := range models.StudioDeriveNameSuffixes {
		if !strings.Contains(where, "'%"+suffix+"'") {
			t.Errorf("suffix for %q (%q) missing", op, suffix)
		}
	}
	if !strings.HasPrefix(deriveOrphanCountSQL(), "SELECT count(*) FROM studio_assets WHERE ") {
		t.Error("dry run must be a read-only count")
	}
	ids := deriveOrphanIDsSQL()
	if !strings.HasPrefix(ids, "SELECT id::text FROM studio_assets WHERE ") || !strings.Contains(ids, "LIMIT $2") ||
		strings.Contains(strings.ToUpper(ids), "DELETE") {
		t.Errorf("id listing must be a capped read: %s", ids)
	}
	if deriveOrphanNamePatterns() != deriveOrphanNamePatterns() {
		t.Error("patterns must render deterministically")
	}
}

func TestDeriveOrphanStoreNoPool(t *testing.T) {
	s := &Store{}
	if _, err := s.CountDeriveOrphanAssets(context.Background(), time.Now()); err != ErrNoStore {
		t.Errorf("count: %v", err)
	}
	if _, err := s.DeriveOrphanAssetIDs(context.Background(), time.Now(), 10); err != ErrNoStore {
		t.Errorf("ids: %v", err)
	}
}
