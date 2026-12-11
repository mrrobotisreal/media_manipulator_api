package telemetry

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// MM227: the hourly derive-orphan rule's reads. A Darkroom AI derive creates
// its audio asset before the job runs; before MM227 a failed job left that row
// behind for ever (no proxy, "Building preview…" after a reload). Such a row is
// recognisable from the schema alone: an audio asset with no proxy and an empty
// probe (DeriveAsset writes '{}'; an upload stores ffprobe's report), whose
// name ends in one of the derive suffixes, older than any job could run. A
// voiceover (also '{}') is created only after its proxy exists, so it never
// matches. Deletion goes through the handlers' removeStudioAsset, never here.

// deriveOrphanWhere is the selection; $1 is the age cutoff. The name pattern
// list is built from models.StudioDeriveNameSuffixes.
func deriveOrphanWhere() string {
	return `media_kind = 'audio'
  AND s3_key_proxy IS NULL
  AND probe_json = '{}'::jsonb
  AND created_at < $1
  AND original_file_name LIKE ANY (ARRAY[` + deriveOrphanNamePatterns() + `])`
}

// deriveOrphanNamePatterns renders the suffixes as LIKE patterns ('%' + suffix).
// The suffixes are package constants (an em dash and a word), never input.
func deriveOrphanNamePatterns() string {
	var pats []string
	for _, suffix := range models.StudioDeriveNameSuffixes {
		pats = append(pats, "'%"+strings.ReplaceAll(suffix, "'", "''")+"'")
	}
	sort.Strings(pats)
	return strings.Join(pats, ", ")
}

func deriveOrphanCountSQL() string {
	return `SELECT count(*) FROM studio_assets WHERE ` + deriveOrphanWhere()
}

func deriveOrphanIDsSQL() string {
	return `SELECT id::text FROM studio_assets WHERE ` + deriveOrphanWhere() + `
ORDER BY created_at LIMIT $2`
}

// CountDeriveOrphanAssets counts the derived assets a failed run left behind
// (the rule's dry run).
func (s *Store) CountDeriveOrphanAssets(ctx context.Context, cutoff time.Time) (int64, error) {
	if !s.Enabled() {
		return 0, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var n int64
	err := s.Pool.QueryRow(ctx, deriveOrphanCountSQL(), cutoff).Scan(&n)
	return n, err
}

// DeriveOrphanAssetIDs lists up to limit of them, oldest first.
func (s *Store) DeriveOrphanAssetIDs(ctx context.Context, cutoff time.Time, limit int) ([]string, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	rows, err := s.Pool.Query(ctx, deriveOrphanIDsSQL(), cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
