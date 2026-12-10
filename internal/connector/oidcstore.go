package connector

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/luikyv/go-oidc/pkg/goidc"
)

// HashSecret is the one-way form every secret is stored and looked up by:
// SHA-256, hex. Codes, refresh tokens, access tokens and session ids are long
// random strings, so a plain hash is enough (no salt, no slow KDF): nothing to
// guess, and a lookup must be one indexed equality.
func HashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// randomSecret returns n random bytes, base64url.
func randomSecret(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on a supported platform
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Keys in a session's and a grant's Store map (the consent decision travels
// from the consent API to the authentication policy through the session).
const (
	storeDecision   = "mm_decision" // "approve" | "deny"
	storeUserID     = "mm_user_id"
	storeClientName = "mm_client_name"
	storeEmail      = "mm_email"
)

// oidcStore adapts Store to go-oidc's manager interfaces. Every secret is
// hashed on the way in and the raw value is put back only from the caller's
// own argument on the way out, so the database never holds one.
type oidcStore struct {
	s       Store
	clients *ClientResolver
	now     func() time.Time
}

// ── AuthManager ──────────────────────────────────────────────────────────────

func (o *oidcStore) SaveSession(ctx context.Context, as *goidc.AuthnSession) error {
	h := HashSecret(as.ID)
	// A finished sign-in is deleted at once: its address cannot be replayed to
	// mint a second code.
	if as.Status == goidc.StatusSuccess || as.Status == goidc.StatusFailure {
		return o.s.DeleteSession(ctx, h)
	}
	cp := *as
	cp.ID = ""
	data, err := json.Marshal(&cp)
	if err != nil {
		return err
	}
	return o.s.SaveSession(ctx, SessionRow{IDHash: h, ClientID: as.ClientID, Data: data, ExpiresAt: time.Unix(int64(as.ExpiresAt), 0)})
}

func (o *oidcStore) Session(ctx context.Context, id string) (*goidc.AuthnSession, error) {
	if id == "" || len(id) > 200 {
		return nil, goidc.ErrNotFound
	}
	row, err := o.s.SessionByHash(ctx, HashSecret(id))
	if errors.Is(err, ErrNotFound) {
		return nil, goidc.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var as goidc.AuthnSession
	if err := json.Unmarshal(row.Data, &as); err != nil {
		return nil, err
	}
	as.ID = id
	return &as, nil
}

func (o *oidcStore) GrantByAuthCode(ctx context.Context, code string) (*goidc.Grant, error) {
	if code == "" || len(code) > 200 {
		return nil, goidc.ErrNotFound
	}
	row, err := o.s.GrantByCodeHash(ctx, HashSecret(code))
	if err != nil {
		return nil, oidcNotFound(err)
	}
	g, err := grantFromRow(row)
	if err != nil {
		return nil, err
	}
	g.AuthCode = code
	// The refresh token minted with the grant at the consent step was never
	// kept (only its hash), so the code exchange hands out a fresh one: the
	// library returns grant.RefreshToken and saves the grant (its hash) right
	// after. A failed or replayed exchange revokes the grant, which drops it.
	if g.RefreshTokenExpiresAt != 0 && g.AuthCodeConsumedAt == 0 {
		g.RefreshToken = randomSecret(48)
	}
	return g, nil
}

// ── GrantManager / RefreshTokenManager ───────────────────────────────────────

func (o *oidcStore) SaveGrant(ctx context.Context, g *goidc.Grant) error {
	row, err := o.rowFromGrant(ctx, g)
	if err != nil {
		return err
	}
	return o.s.UpsertGrant(ctx, row)
}

func (o *oidcStore) Grant(ctx context.Context, id string) (*goidc.Grant, error) {
	row, err := o.s.GrantByID(ctx, id)
	if err != nil {
		return nil, oidcNotFound(err)
	}
	return grantFromRow(row)
}

func (o *oidcStore) GrantByRefreshToken(ctx context.Context, tkn string) (*goidc.Grant, error) {
	if tkn == "" || len(tkn) > 300 {
		return nil, goidc.ErrNotFound
	}
	row, err := o.s.GrantByRefreshHash(ctx, HashSecret(tkn))
	if err != nil {
		return nil, oidcNotFound(err)
	}
	g, err := grantFromRow(row)
	if err != nil {
		return nil, err
	}
	g.RefreshToken = tkn
	return g, nil
}

// ── OpaqueTokenManager ───────────────────────────────────────────────────────

func (o *oidcStore) SaveToken(ctx context.Context, t *goidc.Token) error {
	cp := *t
	cp.ID = ""
	data, err := json.Marshal(&cp)
	if err != nil {
		return err
	}
	return o.s.SaveToken(ctx, TokenRow{Hash: HashSecret(t.ID), GrantID: t.GrantID, Data: data, ExpiresAt: time.Unix(int64(t.ExpiresAt), 0)})
}

func (o *oidcStore) Token(ctx context.Context, id string) (*goidc.Token, error) {
	if id == "" || len(id) > 300 {
		return nil, goidc.ErrNotFound
	}
	row, err := o.s.TokenByHash(ctx, HashSecret(id))
	if err != nil {
		return nil, oidcNotFound(err)
	}
	var t goidc.Token
	if err := json.Unmarshal(row.Data, &t); err != nil {
		return nil, err
	}
	t.ID = id
	return &t, nil
}

// ── DCRManager: client ID metadata documents only ────────────────────────────

// Client resolves a client_id. Only client ID metadata documents on the
// allowed hosts are known; there is no registration endpoint (dynamic
// registration is deprecated in the MCP specification of 2026-07-28 and both
// Claude and ChatGPT use metadata documents when the server offers them).
func (o *oidcStore) Client(ctx context.Context, id string) (*goidc.Client, error) {
	c, err := o.clients.Resolve(ctx, id)
	if err != nil {
		return nil, goidc.ErrNotFound
	}
	return c, nil
}

func (o *oidcStore) SaveClient(context.Context, *goidc.Client) error {
	return errors.New("connector: client registration is not offered")
}

func (o *oidcStore) DeleteClient(context.Context, string) error {
	return errors.New("connector: client registration is not offered")
}

// ── conversions ──────────────────────────────────────────────────────────────

func oidcNotFound(err error) error {
	if errors.Is(err, ErrNotFound) {
		return goidc.ErrNotFound
	}
	return err
}

func grantFromRow(row GrantRow) (*goidc.Grant, error) {
	var g goidc.Grant
	if err := json.Unmarshal(row.Data, &g); err != nil {
		return nil, fmt.Errorf("connector: grant data: %w", err)
	}
	g.ID = row.ID
	if row.RevokedAt != nil && g.RevokedAt == 0 {
		g.RevokedAt = int(row.RevokedAt.Unix())
	}
	return &g, nil
}

func (o *oidcStore) rowFromGrant(ctx context.Context, g *goidc.Grant) (GrantRow, error) {
	if !isUUID(g.ID) {
		return GrantRow{}, errors.New("connector: grant id is not a uuid")
	}
	userID, _ := g.Store[storeUserID].(string)
	if userID == "" {
		userID = g.Subject
	}
	if !isUUID(userID) {
		return GrantRow{}, errors.New("connector: grant has no user")
	}
	cp := *g
	cp.AuthCode, cp.RefreshToken = "", ""
	data, err := json.Marshal(&cp)
	if err != nil {
		return GrantRow{}, err
	}
	name, _ := g.Store[storeClientName].(string)
	row := GrantRow{
		ID: g.ID, UserID: userID, ClientID: g.ClientID, ClientName: clip(name, 120),
		App: AppFor(g.ClientID), RedirectHost: redirectHost(g.AuthParams.RedirectURI),
		Scopes: clip(g.Scopes, 200), Data: data,
	}
	if g.AuthCode != "" && g.RevokedAt == 0 && g.AuthCodeConsumedAt == 0 {
		row.AuthCodeHash = HashSecret(g.AuthCode)
	}
	if g.RefreshToken != "" && g.RevokedAt == 0 {
		row.RefreshHash = HashSecret(g.RefreshToken)
	}
	if g.RefreshTokenExpiresAt != 0 {
		t := time.Unix(int64(g.RefreshTokenExpiresAt), 0)
		row.RefreshExpiresAt = &t
	}
	if g.AuthCodeConsumedAt != 0 && g.RevokedAt == 0 {
		t := time.Unix(int64(g.AuthCodeConsumedAt), 0)
		row.ConnectedAt = &t
	}
	if g.RevokedAt != 0 {
		// A revoked grant (a failed or replayed code exchange, a refresh
		// token reused after it rotated) is revoked in the database too.
		if _, err := o.s.RevokeGrant(ctx, userID, g.ID); err != nil {
			return GrantRow{}, err
		}
	}
	return row, nil
}

// AppFor names the AI app behind a client_id (the analytics `app` prop and
// the account screen's icon): claude | chatgpt | other.
func AppFor(clientID string) string {
	u, err := url.Parse(clientID)
	if err != nil {
		return "other"
	}
	switch h := strings.ToLower(u.Hostname()); {
	case h == "claude.ai" || h == "claude.com" || strings.HasSuffix(h, ".claude.ai") || strings.HasSuffix(h, ".claude.com"):
		return "claude"
	case h == "chatgpt.com" || h == "chat.openai.com" || strings.HasSuffix(h, ".chatgpt.com"):
		return "chatgpt"
	}
	return "other"
}

func redirectHost(redirectURI string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return ""
	}
	return clip(strings.ToLower(u.Hostname()), 253)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
