package connector

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// ErrNotFound is what a Store returns for a missing row.
var ErrNotFound = errors.New("connector: not found")

// SessionRow is one sign-in in progress (mm_connector_sessions). IDHash is the
// SHA-256 of the session id; Data is the library's session as JSON.
type SessionRow struct {
	IDHash    string
	ClientID  string
	Data      []byte
	ExpiresAt time.Time
}

// GrantRow is one approval (mm_connector_grants). Secrets are only ever held
// as hashes: AuthCodeHash and RefreshHash are SHA-256 hex or empty.
type GrantRow struct {
	ID               string
	UserID           string
	ClientID         string
	ClientName       string
	App              string
	RedirectHost     string
	Scopes           string
	AuthCodeHash     string
	RefreshHash      string
	RefreshExpiresAt *time.Time
	Data             []byte
	CreatedAt        time.Time
	ConnectedAt      *time.Time
	LastUsedAt       *time.Time
	RevokedAt        *time.Time
}

// TokenRow is one opaque access token (mm_connector_tokens), keyed by hash.
type TokenRow struct {
	Hash      string
	GrantID   string
	Data      []byte
	ExpiresAt time.Time
}

// CallRow is one line of the call record (mm_connector_calls): never content.
type CallRow struct {
	UserID     string
	GrantID    string
	App        string
	Tool       string
	Outcome    string
	OpsCount   int
	DurationMs int
}

// Store is the connector's persistence. Postgres in production (PGStore),
// memory in tests (MemoryStore). Every method is keyed by hashes; the raw
// secrets never reach it.
type Store interface {
	SaveSession(ctx context.Context, row SessionRow) error
	SessionByHash(ctx context.Context, idHash string) (SessionRow, error)
	DeleteSession(ctx context.Context, idHash string) error

	// UpsertGrant writes the row. A grant that is already revoked stays
	// revoked (RevokedAt is never cleared) with no secret hash; an empty hash
	// keeps the stored one; ConnectedAt keeps its first value.
	UpsertGrant(ctx context.Context, row GrantRow) error
	GrantByID(ctx context.Context, id string) (GrantRow, error)
	GrantByCodeHash(ctx context.Context, hash string) (GrantRow, error)
	GrantByRefreshHash(ctx context.Context, hash string) (GrantRow, error)
	// ListGrants lists a user's grants that are not revoked, newest first.
	ListGrants(ctx context.Context, userID string) ([]GrantRow, error)
	// RevokeGrant revokes one of userID's grants and deletes its tokens.
	// false when there was no such live grant.
	RevokeGrant(ctx context.Context, userID, grantID string) (bool, error)
	TouchGrant(ctx context.Context, grantID string, at time.Time) error

	SaveToken(ctx context.Context, row TokenRow) error
	TokenByHash(ctx context.Context, hash string) (TokenRow, error)

	RecordCall(ctx context.Context, row CallRow) error
}

// MemoryStore is a Store in process memory, for tests and local runs without a
// database. It behaves like PGStore on every rule the tests pin.
type MemoryStore struct {
	mu       sync.Mutex
	sessions map[string]SessionRow
	grants   map[string]GrantRow
	tokens   map[string]TokenRow
	calls    []CallRow
	now      func() time.Time
}

// NewMemoryStore builds an empty one.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{sessions: map[string]SessionRow{}, grants: map[string]GrantRow{}, tokens: map[string]TokenRow{}, now: time.Now}
}

func (m *MemoryStore) SaveSession(_ context.Context, row SessionRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row.Data = append([]byte(nil), row.Data...)
	m.sessions[row.IDHash] = row
	return nil
}

func (m *MemoryStore) SessionByHash(_ context.Context, idHash string) (SessionRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.sessions[idHash]
	if !ok || !m.now().Before(row.ExpiresAt) {
		return SessionRow{}, ErrNotFound
	}
	return row, nil
}

func (m *MemoryStore) DeleteSession(_ context.Context, idHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, idHash)
	return nil
}

func (m *MemoryStore) UpsertGrant(_ context.Context, row GrantRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.grants[row.ID]; ok {
		if old.UserID != row.UserID {
			return nil
		}
		if row.AuthCodeHash == "" {
			row.AuthCodeHash = old.AuthCodeHash
		}
		if row.RefreshHash == "" {
			row.RefreshHash = old.RefreshHash
		}
		if old.RevokedAt != nil {
			row.RevokedAt, row.AuthCodeHash, row.RefreshHash = old.RevokedAt, "", ""
		}
		if old.ConnectedAt != nil {
			row.ConnectedAt = old.ConnectedAt
		}
		if old.LastUsedAt != nil && row.LastUsedAt == nil {
			row.LastUsedAt = old.LastUsedAt
		}
		row.CreatedAt = old.CreatedAt
	} else if row.CreatedAt.IsZero() {
		row.CreatedAt = m.now()
	}
	for id, g := range m.grants {
		if id == row.ID {
			continue
		}
		if row.AuthCodeHash != "" && g.AuthCodeHash == row.AuthCodeHash || row.RefreshHash != "" && g.RefreshHash == row.RefreshHash {
			return errors.New("connector: duplicate secret hash")
		}
	}
	row.Data = append([]byte(nil), row.Data...)
	m.grants[row.ID] = row
	return nil
}

func (m *MemoryStore) GrantByID(_ context.Context, id string) (GrantRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.grants[id]
	if !ok {
		return GrantRow{}, ErrNotFound
	}
	return g, nil
}

func (m *MemoryStore) grantBy(match func(GrantRow) bool) (GrantRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range m.grants {
		if match(g) {
			return g, nil
		}
	}
	return GrantRow{}, ErrNotFound
}

func (m *MemoryStore) GrantByCodeHash(_ context.Context, hash string) (GrantRow, error) {
	if hash == "" {
		return GrantRow{}, ErrNotFound
	}
	return m.grantBy(func(g GrantRow) bool { return g.AuthCodeHash == hash })
}

func (m *MemoryStore) GrantByRefreshHash(_ context.Context, hash string) (GrantRow, error) {
	if hash == "" {
		return GrantRow{}, ErrNotFound
	}
	return m.grantBy(func(g GrantRow) bool { return g.RefreshHash == hash })
}

func (m *MemoryStore) ListGrants(_ context.Context, userID string) ([]GrantRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []GrantRow
	for _, g := range m.grants {
		if g.UserID == userID && g.RevokedAt == nil && g.ConnectedAt != nil {
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) RevokeGrant(_ context.Context, userID, grantID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.grants[grantID]
	if !ok || g.UserID != userID || g.RevokedAt != nil {
		return false, nil
	}
	now := m.now()
	g.RevokedAt, g.AuthCodeHash, g.RefreshHash = &now, "", ""
	m.grants[grantID] = g
	for h, t := range m.tokens {
		if t.GrantID == grantID {
			delete(m.tokens, h)
		}
	}
	return true, nil
}

func (m *MemoryStore) TouchGrant(_ context.Context, grantID string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g, ok := m.grants[grantID]; ok {
		g.LastUsedAt = &at
		m.grants[grantID] = g
	}
	return nil
}

func (m *MemoryStore) SaveToken(_ context.Context, row TokenRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g, ok := m.grants[row.GrantID]; !ok || g.RevokedAt != nil {
		return errors.New("connector: token for an unknown or revoked grant")
	}
	row.Data = append([]byte(nil), row.Data...)
	m.tokens[row.Hash] = row
	return nil
}

func (m *MemoryStore) TokenByHash(_ context.Context, hash string) (TokenRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[hash]
	if !ok {
		return TokenRow{}, ErrNotFound
	}
	return t, nil
}

func (m *MemoryStore) RecordCall(_ context.Context, row CallRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, row)
	return nil
}

// Calls returns the call record (tests).
func (m *MemoryStore) Calls() []CallRow {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]CallRow(nil), m.calls...)
}

// DeleteUser drops everything of one user, as the mm_users cascade does (tests).
func (m *MemoryStore) DeleteUser(userID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, g := range m.grants {
		if g.UserID == userID {
			delete(m.grants, id)
			for h, t := range m.tokens {
				if t.GrantID == id {
					delete(m.tokens, h)
				}
			}
		}
	}
}

// rawSecretIn reports whether any stored value contains s (tests: hashes only).
func (m *MemoryStore) rawSecretIn(s string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	contains := func(b []byte) bool { return len(s) > 0 && bytesContains(b, s) }
	for k, r := range m.sessions {
		if k == s || contains(r.Data) {
			return true
		}
	}
	for _, g := range m.grants {
		if g.AuthCodeHash == s || g.RefreshHash == s || contains(g.Data) {
			return true
		}
	}
	for k, t := range m.tokens {
		if k == s || contains(t.Data) {
			return true
		}
	}
	return false
}
