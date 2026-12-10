package telemetry

import (
	"context"
	"time"
)

// MM208: the AI app connector's rows (internal/connector owns them; migration
// 20261210001_add_connector). Account deletion and the data export reach them
// from here, so this package does not import the connector.

const (
	connectorTablesExistSQL = `SELECT to_regclass('public.mm_connector_grants') IS NOT NULL AND to_regclass('public.mm_connector_calls') IS NOT NULL`
	// Tokens cascade from their grant; calls carry user_id of their own.
	connectorDeleteUserGrantsSQL = `DELETE FROM mm_connector_grants WHERE user_id = $1::uuid`
	connectorDeleteUserCallsSQL  = `DELETE FROM mm_connector_calls WHERE user_id = $1::uuid`
	connectorExportSQL           = `SELECT app, client_name, client_id, redirect_host, scopes, connected_at, last_used_at, revoked_at
FROM mm_connector_grants WHERE user_id = $1::uuid AND connected_at IS NOT NULL ORDER BY created_at DESC LIMIT 500`
)

// deleteUserConnector removes a user's connected apps (their tokens cascade)
// and call record inside the account-delete transaction. The tables are probed
// first so a binary deployed before the migration keeps deleting accounts.
func deleteUserConnector(ctx context.Context, tx reviewDeleteTx, userID string) (int64, error) {
	var exists bool
	if err := tx.QueryRow(ctx, connectorTablesExistSQL).Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, connectorDeleteUserGrantsSQL, userID)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, connectorDeleteUserCallsSQL, userID); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ConnectedAppExport is one connected app in the data export: which app,
// what it may do, when. Never a token or a hash.
type ConnectedAppExport struct {
	App          string     `json:"app"`
	AppName      string     `json:"appName"`
	ClientID     string     `json:"clientId"`
	RedirectHost string     `json:"redirectHost"`
	Permissions  string     `json:"permissions"`
	ConnectedAt  *time.Time `json:"connectedAt"`
	LastUsedAt   *time.Time `json:"lastUsedAt"`
	RevokedAt    *time.Time `json:"disconnectedAt"`
}

// ExportConnectedApps lists a user's connected apps, disconnected ones
// included until the purger removes them (MM208 decision 6).
func (s *Store) ExportConnectedApps(ctx context.Context, userID string) ([]ConnectedAppExport, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var exists bool
	if err := s.Pool.QueryRow(ctx, connectorTablesExistSQL).Scan(&exists); err != nil || !exists {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, connectorExportSQL, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConnectedAppExport{}
	for rows.Next() {
		var e ConnectedAppExport
		if err := rows.Scan(&e.App, &e.AppName, &e.ClientID, &e.RedirectHost, &e.Permissions, &e.ConnectedAt, &e.LastUsedAt, &e.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
