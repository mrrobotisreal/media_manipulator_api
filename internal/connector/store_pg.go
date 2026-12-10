package connector

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore is the Postgres Store (migration 20261210001_add_connector).
type PGStore struct {
	Pool    *pgxpool.Pool
	Timeout time.Duration
}

func (s *PGStore) ctx(parent context.Context) (context.Context, context.CancelFunc) {
	t := s.Timeout
	if t <= 0 {
		t = 5 * time.Second
	}
	return context.WithTimeout(parent, t)
}

const (
	pgSaveSessionSQL = `INSERT INTO mm_connector_sessions (id_hash, client_id, data, expires_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (id_hash) DO UPDATE SET client_id = EXCLUDED.client_id, data = EXCLUDED.data, expires_at = EXCLUDED.expires_at`
	pgSessionSQL       = `SELECT id_hash, client_id, data, expires_at FROM mm_connector_sessions WHERE id_hash = $1 AND expires_at > now()`
	pgDeleteSessionSQL = `DELETE FROM mm_connector_sessions WHERE id_hash = $1`

	// A revoked grant stays revoked and keeps no secret hash; an empty hash
	// keeps the stored one (a grant loaded by id carries no raw secret);
	// connected_at keeps its first value; last_used_at only moves forward.
	pgUpsertGrantSQL = `INSERT INTO mm_connector_grants (id, user_id, client_id, client_name, app, redirect_host, scopes,
	auth_code_hash, refresh_token_hash, refresh_expires_at, data, connected_at, last_used_at)
VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, NULLIF($8, ''), NULLIF($9, ''), $10, $11, $12, $13)
ON CONFLICT (id) DO UPDATE SET
	scopes = EXCLUDED.scopes,
	auth_code_hash = CASE WHEN mm_connector_grants.revoked_at IS NULL
		THEN COALESCE(EXCLUDED.auth_code_hash, mm_connector_grants.auth_code_hash) END,
	refresh_token_hash = CASE WHEN mm_connector_grants.revoked_at IS NULL
		THEN COALESCE(EXCLUDED.refresh_token_hash, mm_connector_grants.refresh_token_hash) END,
	refresh_expires_at = EXCLUDED.refresh_expires_at,
	data = EXCLUDED.data,
	connected_at = COALESCE(mm_connector_grants.connected_at, EXCLUDED.connected_at),
	last_used_at = GREATEST(mm_connector_grants.last_used_at, EXCLUDED.last_used_at)
WHERE mm_connector_grants.user_id = EXCLUDED.user_id`

	pgGrantColumns = `id::text, user_id::text, client_id, client_name, app, redirect_host, scopes,
	coalesce(auth_code_hash, ''), coalesce(refresh_token_hash, ''), refresh_expires_at, data, created_at,
	connected_at, last_used_at, revoked_at`
	pgGrantByIDSQL      = `SELECT ` + pgGrantColumns + ` FROM mm_connector_grants WHERE id = $1::uuid`
	pgGrantByCodeSQL    = `SELECT ` + pgGrantColumns + ` FROM mm_connector_grants WHERE auth_code_hash = $1`
	pgGrantByRefreshSQL = `SELECT ` + pgGrantColumns + ` FROM mm_connector_grants WHERE refresh_token_hash = $1`
	pgListGrantsSQL     = `SELECT ` + pgGrantColumns + ` FROM mm_connector_grants
WHERE user_id = $1::uuid AND revoked_at IS NULL AND connected_at IS NOT NULL ORDER BY created_at DESC LIMIT 100`
	pgRevokeGrantSQL = `UPDATE mm_connector_grants SET revoked_at = now(), auth_code_hash = NULL, refresh_token_hash = NULL
WHERE id = $1::uuid AND user_id = $2::uuid AND revoked_at IS NULL`
	pgDeleteGrantTokensSQL = `DELETE FROM mm_connector_tokens WHERE grant_id = $1::uuid`
	pgTouchGrantSQL        = `UPDATE mm_connector_grants SET last_used_at = $2 WHERE id = $1::uuid AND (last_used_at IS NULL OR last_used_at < $2)`

	// A token is written only while its grant is live.
	pgSaveTokenSQL = `INSERT INTO mm_connector_tokens (token_hash, grant_id, data, expires_at)
SELECT $1, $2::uuid, $3, $4 WHERE EXISTS (SELECT 1 FROM mm_connector_grants WHERE id = $2::uuid AND revoked_at IS NULL)`
	pgTokenSQL = `SELECT token_hash, grant_id::text, data, expires_at FROM mm_connector_tokens WHERE token_hash = $1`

	pgRecordCallSQL = `INSERT INTO mm_connector_calls (user_id, grant_id, app, tool, outcome, ops_count, duration_ms)
VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4, $5, $6, $7)`

	// Account deletion (internal/telemetry calls this through DeleteUserGrants).
	pgDeleteUserGrantsSQL = `DELETE FROM mm_connector_grants WHERE user_id = $1::uuid`
	pgDeleteUserCallsSQL  = `DELETE FROM mm_connector_calls WHERE user_id = $1::uuid`
)

func (s *PGStore) SaveSession(ctx context.Context, row SessionRow) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	_, err := s.Pool.Exec(ctx, pgSaveSessionSQL, row.IDHash, row.ClientID, row.Data, row.ExpiresAt)
	return err
}

func (s *PGStore) SessionByHash(ctx context.Context, idHash string) (SessionRow, error) {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var r SessionRow
	err := s.Pool.QueryRow(ctx, pgSessionSQL, idHash).Scan(&r.IDHash, &r.ClientID, &r.Data, &r.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionRow{}, ErrNotFound
	}
	return r, err
}

func (s *PGStore) DeleteSession(ctx context.Context, idHash string) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	_, err := s.Pool.Exec(ctx, pgDeleteSessionSQL, idHash)
	return err
}

func (s *PGStore) UpsertGrant(ctx context.Context, row GrantRow) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	_, err := s.Pool.Exec(ctx, pgUpsertGrantSQL, row.ID, row.UserID, row.ClientID, row.ClientName, row.App, row.RedirectHost,
		row.Scopes, row.AuthCodeHash, row.RefreshHash, row.RefreshExpiresAt, row.Data, row.ConnectedAt, row.LastUsedAt)
	return err
}

func scanGrant(row pgx.Row) (GrantRow, error) {
	var g GrantRow
	err := row.Scan(&g.ID, &g.UserID, &g.ClientID, &g.ClientName, &g.App, &g.RedirectHost, &g.Scopes,
		&g.AuthCodeHash, &g.RefreshHash, &g.RefreshExpiresAt, &g.Data, &g.CreatedAt, &g.ConnectedAt, &g.LastUsedAt, &g.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return GrantRow{}, ErrNotFound
	}
	return g, err
}

func (s *PGStore) grantBy(ctx context.Context, q, arg string) (GrantRow, error) {
	if arg == "" {
		return GrantRow{}, ErrNotFound
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	return scanGrant(s.Pool.QueryRow(ctx, q, arg))
}

func (s *PGStore) GrantByID(ctx context.Context, id string) (GrantRow, error) {
	if !isUUID(id) {
		return GrantRow{}, ErrNotFound
	}
	return s.grantBy(ctx, pgGrantByIDSQL, id)
}

func (s *PGStore) GrantByCodeHash(ctx context.Context, hash string) (GrantRow, error) {
	return s.grantBy(ctx, pgGrantByCodeSQL, hash)
}

func (s *PGStore) GrantByRefreshHash(ctx context.Context, hash string) (GrantRow, error) {
	return s.grantBy(ctx, pgGrantByRefreshSQL, hash)
}

func (s *PGStore) ListGrants(ctx context.Context, userID string) ([]GrantRow, error) {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	rows, err := s.Pool.Query(ctx, pgListGrantsSQL, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GrantRow
	for rows.Next() {
		g, err := scanGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *PGStore) RevokeGrant(ctx context.Context, userID, grantID string) (bool, error) {
	if !isUUID(grantID) {
		return false, nil
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, pgRevokeGrantSQL, grantID, userID)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx, pgDeleteGrantTokensSQL, grantID); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func (s *PGStore) TouchGrant(ctx context.Context, grantID string, at time.Time) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	_, err := s.Pool.Exec(ctx, pgTouchGrantSQL, grantID, at)
	return err
}

func (s *PGStore) SaveToken(ctx context.Context, row TokenRow) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tag, err := s.Pool.Exec(ctx, pgSaveTokenSQL, row.Hash, row.GrantID, row.Data, row.ExpiresAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("connector: token for an unknown or revoked grant")
	}
	return nil
}

func (s *PGStore) TokenByHash(ctx context.Context, hash string) (TokenRow, error) {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var t TokenRow
	err := s.Pool.QueryRow(ctx, pgTokenSQL, hash).Scan(&t.Hash, &t.GrantID, &t.Data, &t.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return TokenRow{}, ErrNotFound
	}
	return t, err
}

func (s *PGStore) RecordCall(ctx context.Context, row CallRow) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	_, err := s.Pool.Exec(ctx, pgRecordCallSQL, row.UserID, row.GrantID, row.App, row.Tool, row.Outcome, row.OpsCount, row.DurationMs)
	return err
}

// DeleteUserData removes every grant (tokens cascade) and call row of a user.
// Account deletion calls it before the mm_users row goes; the cascade is the
// backstop. Returns the number of grants removed.
func DeleteUserData(ctx context.Context, tx pgx.Tx, userID string) (int64, error) {
	tag, err := tx.Exec(ctx, pgDeleteUserGrantsSQL, userID)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, pgDeleteUserCallsSQL, userID); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func bytesContains(b []byte, s string) bool { return bytes.Contains(b, []byte(s)) }

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
				return false
			}
		}
	}
	return true
}
