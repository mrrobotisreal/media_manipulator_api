package connector

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// The consent step (ticket decision 3): the AI app sends the browser to
// /connect/authorize; the library checks the request (client, redirect URI,
// PKCE, resource) and calls authenticate, which sends the browser on to the
// site's consent page with the sign-in's id. The page, signed in with the
// site's own sign-in, reads what is asked (GET /api/connector/consent) and
// answers (POST), then sends the browser back to /connect/authorize/<id>,
// where authenticate finishes it: a code to the app, or access_denied.
//
// Consent phishing (someone starts a sign-in in their own AI app and sends
// the consent link to a victim): the finish needs two things from the same
// browser: the cookie the API set on the browser that STARTED the sign-in, and
// the one-time approval token that only the browser that APPROVED it received
// (in the consent POST's answer). The starter lacks the token, the victim
// lacks the cookie, and a failed finish ends the sign-in for both.

const (
	storeApproval   = "mm_approval"
	storeBinding    = "mm_binding"
	bindingCookie   = "mm_connect_"
	decisionApprove = "approve"
	decisionDeny    = "deny"
	consentMaxBody  = 4 << 10
)

// authenticate is the library's authentication policy.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request, as *goidc.AuthnSession, c *goidc.Client) (goidc.Status, error) {
	if as.Store == nil {
		as.Store = map[string]any{}
	}
	decision, _ := as.Store[storeDecision].(string)
	if decision == "" {
		// First pass: bind the sign-in to this browser (once; a second visit
		// to the address cannot move it) and go to the consent page.
		if _, bound := as.Store[storeBinding].(string); !bound {
			nonce := randomSecret(24)
			as.Store[storeBinding] = HashSecret(nonce)
			as.Store[storeClientName] = c.Name
			http.SetCookie(w, &http.Cookie{
				Name: bindingCookie + HashSecret(as.ID)[:16], Value: nonce, Path: authorizeCallbackPrefix,
				MaxAge: 1800, HttpOnly: true, Secure: strings.HasPrefix(s.issuer, "https://"), SameSite: http.SameSiteLaxMode,
			})
		}
		http.Redirect(w, r, s.consentURL(as.ID), http.StatusFound)
		return goidc.StatusPending, nil
	}

	want, _ := as.Store[storeBinding].(string)
	ck, err := r.Cookie(bindingCookie + HashSecret(as.ID)[:16])
	wantApproval, _ := as.Store[storeApproval].(string)
	approval := r.URL.Query().Get("approval")
	if err != nil || want == "" || subtle.ConstantTimeCompare([]byte(HashSecret(ck.Value)), []byte(want)) != 1 ||
		wantApproval == "" || subtle.ConstantTimeCompare([]byte(HashSecret(approval)), []byte(wantApproval)) != 1 {
		return goidc.StatusFailure, goidc.NewError(goidc.ErrorCodeAccessDenied, "the sign-in was not started and approved in the same browser")
	}
	http.SetCookie(w, &http.Cookie{Name: ck.Name, Value: "", Path: authorizeCallbackPrefix, MaxAge: -1, HttpOnly: true,
		Secure: strings.HasPrefix(s.issuer, "https://"), SameSite: http.SameSiteLaxMode})
	if decision != decisionApprove {
		return goidc.StatusFailure, goidc.NewError(goidc.ErrorCodeAccessDenied, "the user did not allow the connection")
	}
	userID, _ := as.Store[storeUserID].(string)
	u, err := s.accounts.UserByID(r.Context(), userID)
	if err != nil || u == nil || !s.allowed(u.Email, u.EmailVerified) {
		return goidc.StatusFailure, goidc.NewError(goidc.ErrorCodeAccessDenied, "the account cannot connect apps")
	}
	as.Subject = u.ID
	return goidc.StatusSuccess, nil
}

func (s *Server) consentURL(sessionID string) string {
	u, err := url.Parse(s.cfg.ConsentURL)
	if err != nil {
		return s.cfg.ConsentURL
	}
	q := u.Query()
	q.Set("session", sessionID)
	u.RawQuery = q.Encode()
	return u.String()
}

// allowed is the MCP_PUBLIC gate: while false, only operators.
func (s *Server) allowed(email string, verified bool) bool {
	return s.cfg.Public || s.tiers.IsOperator(email, verified)
}

const ctxUser = "mm_connector_user"

// requireUser admits a signed-in site user with an account row who passes the
// MCP_PUBLIC gate. A connector access token is not a site sign-in: it fails
// Firebase verification upstream, so it never gets here.
func (s *Server) requireUser(c *gin.Context) {
	p, signedIn := middleware.PrincipalFrom(c)
	if !signedIn || p == nil || p.UID == "" {
		if !s.cfg.Public {
			notFound(c)
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "sign_in_required"})
		return
	}
	if !s.allowed(p.Email, p.EmailVerified) {
		notFound(c)
		return
	}
	u, err := s.accounts.UserByFirebaseUID(c.Request.Context(), p.UID)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "accounts_unavailable"})
		return
	}
	if u == nil {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "account_not_ready"})
		return
	}
	c.Set(ctxUser, u)
	c.Header("Cache-Control", "private, no-store")
	c.Next()
}

func userOf(c *gin.Context) *models.User {
	v, _ := c.Get(ctxUser)
	u, _ := v.(*models.User)
	return u
}

// notFoundBody is gin's own body for an unmatched route: a refused caller gets
// exactly what a missing route gives (the Lab gate's rule).
const notFoundBody = "404 page not found"

func notFound(c *gin.Context) {
	c.Data(http.StatusNotFound, "text/plain", []byte(notFoundBody))
	c.Abort()
}

// consentSession loads a sign-in that is waiting for this page.
func (s *Server) consentSession(ctx context.Context, id string) (*goidc.AuthnSession, *goidc.Client, error) {
	as, err := s.ostore.Session(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if as.Status != goidc.StatusPending || s.now().Unix() >= int64(as.ExpiresAt) {
		return nil, nil, goidc.ErrNotFound
	}
	if d, _ := as.Store[storeDecision].(string); d != "" {
		return nil, nil, goidc.ErrNotFound
	}
	cl, err := s.ostore.Client(ctx, as.ClientID)
	if err != nil {
		return nil, nil, err
	}
	return as, cl, nil
}

// ConsentInfo handles GET /api/connector/consent?session=: what the app asks.
func (s *Server) ConsentInfo(c *gin.Context) {
	as, cl, err := s.consentSession(c.Request.Context(), c.Query("session"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "sign_in_not_found"})
		return
	}
	host := redirectHost(as.RedirectURI)
	c.JSON(http.StatusOK, gin.H{
		"app":          AppFor(cl.ID),
		"appName":      cl.Name,
		"clientId":     cl.ID,
		"redirectHost": host,
		"loopback":     IsLoopbackRedirect(as.RedirectURI),
		"permissions":  grantedScopes(as.Scopes),
		"expiresAt":    time.Unix(int64(as.ExpiresAt), 0).UTC().Format(time.RFC3339),
	})
}

type consentBody struct {
	Session  string `json:"session"`
	Decision string `json:"decision"`
}

// ConsentDecision handles POST /api/connector/consent: approve or deny. The
// answer is where the browser goes next (the sign-in's finish, on the API).
func (s *Server) ConsentDecision(c *gin.Context) {
	var b consentBody
	if err := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, consentMaxBody)).Decode(&b); err != nil ||
		(b.Decision != decisionApprove && b.Decision != decisionDeny) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body"})
		return
	}
	as, _, err := s.consentSession(c.Request.Context(), b.Session)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "sign_in_not_found"})
		return
	}
	u := userOf(c)
	approval := randomSecret(24)
	as.Store[storeDecision] = b.Decision
	as.Store[storeApproval] = HashSecret(approval)
	if b.Decision == decisionApprove {
		as.Store[storeUserID] = u.ID
		as.Subject = u.ID
		as.GrantedScopes = strings.Join(grantedScopes(as.Scopes), " ")
		as.GrantedResources = as.Resources
	}
	if err := s.ostore.SaveSession(c.Request.Context(), as); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "store_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"redirect": s.issuer + authorizeCallbackPrefix + url.PathEscape(b.Session) + "?approval=" + url.QueryEscape(approval)})
}

// grantView is one connected app on the account screen.
type grantView struct {
	ID           string   `json:"id"`
	App          string   `json:"app"`
	AppName      string   `json:"appName"`
	RedirectHost string   `json:"redirectHost"`
	Permissions  []string `json:"permissions"`
	ConnectedAt  string   `json:"connectedAt"`
	LastUsedAt   *string  `json:"lastUsedAt"`
}

func viewOf(g GrantRow) grantView {
	v := grantView{ID: g.ID, App: g.App, AppName: g.ClientName, RedirectHost: g.RedirectHost, Permissions: strings.Fields(g.Scopes)}
	if v.Permissions == nil {
		v.Permissions = []string{}
	}
	if g.ConnectedAt != nil {
		v.ConnectedAt = g.ConnectedAt.UTC().Format(time.RFC3339)
	}
	if g.LastUsedAt != nil {
		t := g.LastUsedAt.UTC().Format(time.RFC3339)
		v.LastUsedAt = &t
	}
	return v
}

// ListGrants handles GET /api/connector/grants ("Connected apps").
func (s *Server) ListGrants(c *gin.Context) {
	rows, err := s.store.ListGrants(c.Request.Context(), userOf(c).ID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "store_unavailable"})
		return
	}
	out := make([]grantView, 0, len(rows))
	for _, g := range rows {
		if g.RefreshExpiresAt != nil && !g.RefreshExpiresAt.After(s.now()) {
			continue // a sign-in that ran out is not a connection any more
		}
		out = append(out, viewOf(g))
	}
	c.JSON(http.StatusOK, gin.H{"grants": out})
}

// RevokeGrant handles DELETE /api/connector/grants/:id ("Disconnect"): the
// grant is revoked and its access tokens deleted in one transaction, so the
// app's next call fails at once.
func (s *Server) RevokeGrant(c *gin.Context) {
	ok, err := s.store.RevokeGrant(c.Request.Context(), userOf(c).ID, c.Param("id"))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "store_unavailable"})
		return
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"revoked": true})
}

// ExportGrants lists a user's connected apps for the data export (ticket
// decision 6): app, permissions, dates. Never a token.
func ExportGrants(ctx context.Context, st Store, userID string) ([]map[string]any, error) {
	if st == nil {
		return nil, errors.New("connector: no store")
	}
	rows, err := st.ListGrants(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, g := range rows {
		v := viewOf(g)
		out = append(out, map[string]any{
			"app": v.App, "app_name": v.AppName, "client_id": g.ClientID, "redirect_host": v.RedirectHost,
			"permissions": v.Permissions, "connected_at": v.ConnectedAt, "last_used_at": v.LastUsedAt,
		})
	}
	return out, nil
}
