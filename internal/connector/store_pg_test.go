package connector

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MM208: PGStore against a real database when MM_CONNECTOR_TEST_DSN points at
// a throwaway database migrated through 20261210001_add_connector (its name
// must contain _tmp or _it: the test inserts and deletes rows).
func TestPGStoreRoundTrip(t *testing.T) {
	dsn := os.Getenv("MM_CONNECTOR_TEST_DSN")
	if dsn == "" {
		t.Skip("MM_CONNECTOR_TEST_DSN not set; the real SQL is not exercised")
	}
	if !strings.Contains(dsn, "_tmp") && !strings.Contains(dsn, "_it") {
		t.Fatal("refusing a DSN that is not a throwaway (_tmp / _it) database")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := &PGStore{Pool: pool}
	user, other := uuid.NewString(), uuid.NewString()
	for _, u := range []string{user, other} {
		if _, err := pool.Exec(ctx, `INSERT INTO mm_users (id, firebase_uid, email, created_at) VALUES ($1::uuid, $2, $3, now())`, u, "fb-"+u, u+"@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM mm_users WHERE id = ANY($1::uuid[])`, []string{user, other})
	})

	// Sessions: hash-keyed, expired ones invisible, deletable.
	sh := HashSecret("session-" + user)
	if err := s.SaveSession(ctx, SessionRow{IDHash: sh, ClientID: "https://claude.ai/x", Data: []byte(`{"a":1}`), ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if r, err := s.SessionByHash(ctx, sh); err != nil || string(r.Data) != `{"a": 1}` && string(r.Data) != `{"a":1}` {
		t.Fatalf("session %+v %v", r, err)
	}
	expired := HashSecret("expired-" + user)
	_ = s.SaveSession(ctx, SessionRow{IDHash: expired, ClientID: "x", Data: []byte(`{}`), ExpiresAt: time.Now().Add(-time.Minute)})
	if _, err := s.SessionByHash(ctx, expired); err != ErrNotFound {
		t.Fatalf("expired session: %v", err)
	}
	_ = s.DeleteSession(ctx, sh)
	_ = s.DeleteSession(ctx, expired)
	if _, err := s.SessionByHash(ctx, sh); err != ErrNotFound {
		t.Fatalf("deleted session: %v", err)
	}

	// Grants: insert, find by code hash, connect (code consumed, refresh set),
	// an empty hash keeps the stored one, another user cannot overwrite it.
	gid := uuid.NewString()
	code, refresh := HashSecret("code-"+gid), HashSecret("refresh-"+gid)
	g := GrantRow{ID: gid, UserID: user, ClientID: "https://claude.ai/oauth/mcp-oauth-client-metadata", ClientName: "Claude", App: "claude",
		RedirectHost: "claude.ai", Scopes: "darkroom:read darkroom:edit", AuthCodeHash: code, Data: []byte(`{}`)}
	if err := s.UpsertGrant(ctx, g); err != nil {
		t.Fatal(err)
	}
	if r, err := s.GrantByCodeHash(ctx, code); err != nil || r.ID != gid || r.ConnectedAt != nil {
		t.Fatalf("by code %+v %v", r, err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	exp := now.Add(30 * 24 * time.Hour)
	g.AuthCodeHash, g.RefreshHash, g.ConnectedAt, g.RefreshExpiresAt = "", refresh, &now, &exp
	if err := s.UpsertGrant(ctx, g); err != nil {
		t.Fatal(err)
	}
	r, err := s.GrantByRefreshHash(ctx, refresh)
	if err != nil || r.ConnectedAt == nil || r.AuthCodeHash != code {
		t.Fatalf("by refresh %+v %v", r, err)
	}
	hijack := g
	hijack.UserID, hijack.Scopes = other, "tools:run"
	_ = s.UpsertGrant(ctx, hijack)
	if r, _ := s.GrantByID(ctx, gid); r.UserID != user || r.Scopes != "darkroom:read darkroom:edit" {
		t.Fatalf("another user's upsert changed the grant: %+v", r)
	}
	if list, err := s.ListGrants(ctx, user); err != nil || len(list) != 1 {
		t.Fatalf("list %+v %v", list, err)
	}

	// Tokens and touch.
	th := HashSecret("access-" + gid)
	if err := s.SaveToken(ctx, TokenRow{Hash: th, GrantID: gid, Data: []byte(`{}`), ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if tk, err := s.TokenByHash(ctx, th); err != nil || tk.GrantID != gid {
		t.Fatalf("token %+v %v", tk, err)
	}
	// Saving the same token again (go-oidc's RFC 7009 revocation) updates it.
	if err := s.SaveToken(ctx, TokenRow{Hash: th, GrantID: gid, Data: []byte(`{"revoked_at":1}`), ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatalf("re-save (revocation): %v", err)
	}
	if tk, err := s.TokenByHash(ctx, th); err != nil || string(tk.Data) != `{"revoked_at": 1}` && string(tk.Data) != `{"revoked_at":1}` {
		t.Fatalf("re-saved token = %+v %v", tk, err)
	}
	if err := s.TouchGrant(ctx, gid, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordCall(ctx, CallRow{UserID: user, GrantID: gid, App: "claude", Tool: "get_project", Outcome: "ok"}); err != nil {
		t.Fatal(err)
	}

	// Revoke: only the owner; tokens go; hashes go; a token cannot be added.
	if ok, _ := s.RevokeGrant(ctx, other, gid); ok {
		t.Fatal("another user revoked the grant")
	}
	if ok, err := s.RevokeGrant(ctx, user, gid); !ok || err != nil {
		t.Fatalf("revoke %v %v", ok, err)
	}
	if _, err := s.TokenByHash(ctx, th); err != ErrNotFound {
		t.Fatalf("token after revoke: %v", err)
	}
	if _, err := s.GrantByRefreshHash(ctx, refresh); err != ErrNotFound {
		t.Fatalf("refresh after revoke: %v", err)
	}
	if err := s.SaveToken(ctx, TokenRow{Hash: HashSecret("late"), GrantID: gid, Data: []byte(`{}`), ExpiresAt: time.Now().Add(time.Minute)}); err == nil {
		t.Fatal("a token was saved for a revoked grant")
	}
	g.RefreshHash = HashSecret("again")
	_ = s.UpsertGrant(ctx, g)
	if r, _ := s.GrantByID(ctx, gid); r.RevokedAt == nil || r.RefreshHash != "" {
		t.Fatalf("a revoked grant came back: %+v", r)
	}
	if list, _ := s.ListGrants(ctx, user); len(list) != 0 {
		t.Fatalf("revoked grant listed: %+v", list)
	}

	// Account deletion: the mm_users cascade removes grants, tokens and calls.
	g2 := GrantRow{ID: uuid.NewString(), UserID: user, ClientID: "c", App: "other", RedirectHost: "h", Data: []byte(`{}`), ConnectedAt: &now}
	_ = s.UpsertGrant(ctx, g2)
	_ = s.SaveToken(ctx, TokenRow{Hash: HashSecret("t2-" + g2.ID), GrantID: g2.ID, Data: []byte(`{}`), ExpiresAt: time.Now().Add(time.Minute)})
	if _, err := pool.Exec(ctx, `DELETE FROM mm_users WHERE id = $1::uuid`, user); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM mm_connector_grants WHERE user_id = $1::uuid) + (SELECT count(*) FROM mm_connector_calls WHERE user_id = $1::uuid) + (SELECT count(*) FROM mm_connector_tokens WHERE grant_id = $2::uuid)`, user, g2.ID).Scan(&n)
	if n != 0 {
		t.Fatalf("%d connector rows survived the account", n)
	}
}
