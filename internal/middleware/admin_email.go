package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// adminNotFoundBody is gin's own body for an unmatched route, so a gated
// /api/admin route is byte-identical to a route that does not exist (the same
// posture as lab.Gate).
const adminNotFoundBody = "404 page not found"

// CtxAdminEmail is where RequireAdminEmail leaves the admin's lowercase email
// (moderated_by on a review).
const CtxAdminEmail = "mm_admin_email"

// CtxAdminUID is where the admin gate leaves the admitted caller's Firebase
// uid (the key of the group's own per-admin bucket in admin-project mode).
const CtxAdminUID = "mm_admin_uid"

// AdminEmails is the API_ADMIN_EMAILS allowlist (MM149, design REVIEWS.md §6):
// the first product-data admin surface on the main API.
type AdminEmails struct {
	set map[string]struct{}
}

// NewAdminEmails builds the allowlist (entries lowercased and trimmed; blanks
// dropped).
func NewAdminEmails(emails []string) *AdminEmails {
	a := &AdminEmails{set: map[string]struct{}{}}
	for _, e := range emails {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			a.set[e] = struct{}{}
		}
	}
	return a
}

// Count is how many addresses are allowlisted (for the start-up line; the
// addresses are never logged).
func (a *AdminEmails) Count() int {
	if a == nil {
		return 0
	}
	return len(a.set)
}

// Contains reports whether email (any case) is allowlisted. It says nothing
// about verification; use Passes for a request.
func (a *AdminEmails) Contains(email string) bool {
	if a == nil {
		return false
	}
	_, ok := a.set[strings.ToLower(strings.TrimSpace(email))]
	return ok
}

// Passes reports whether the request carries a verified Firebase session
// whose email_verified address is on the list. An empty list passes nobody.
func (a *AdminEmails) Passes(c *gin.Context) (string, bool) {
	if a.Count() == 0 || c == nil {
		return "", false
	}
	p, signedIn := PrincipalFrom(c)
	if !signedIn || p == nil || !p.EmailVerified || !a.Contains(p.Email) {
		return "", false
	}
	return strings.ToLower(strings.TrimSpace(p.Email)), true
}

// RequireAdminEmail is the middleware on every /api/admin route in the
// site-project fallback (API_ADMIN_FIREBASE_PROJECT_ID unset). Everyone who
// does not pass gets the router's own 404 (never 401/403, never a log line
// naming the route), so the surface is invisible to a probe.
func RequireAdminEmail(a *AdminEmails) gin.HandlerFunc {
	return func(c *gin.Context) {
		email, ok := a.Passes(c)
		if !ok {
			adminNotFound(c)
			return
		}
		p, _ := PrincipalFrom(c)
		c.Set(CtxAdminEmail, email)
		c.Set(CtxAdminUID, p.UID)
		c.Next()
	}
}

// PassesAdminProject reports whether the request's Bearer token verifies
// against the DEDICATED admin Firebase project (v, built for
// API_ADMIN_FIREBASE_PROJECT_ID) and carries an email on the list.
//
// email_verified is deliberately NOT required here, unlike Passes: the admin
// project has no public sign-up (accounts are created by hand in the Firebase
// console and are usually unverified), so the allowlist is the authorization
// boundary, exactly as in the analytics service's adminauth.go. The site
// principal that OptionalFirebaseAuth may have attached is ignored: a token
// from the public project never verifies here (wrong aud/iss).
func (a *AdminEmails) PassesAdminProject(c *gin.Context, v TokenVerifier) (*Principal, bool) {
	if a.Count() == 0 || c == nil || v == nil {
		return nil, false
	}
	header := strings.TrimSpace(c.GetHeader("Authorization"))
	token, ok := strings.CutPrefix(header, "Bearer ")
	token = strings.TrimSpace(token)
	if !ok || token == "" {
		return nil, false
	}
	p, err := v.Verify(c.Request.Context(), token)
	if err != nil || p == nil || !a.Contains(p.Email) {
		return nil, false
	}
	return p, true
}

// RequireAdminProjectEmail is the /api/admin middleware when
// API_ADMIN_FIREBASE_PROJECT_ID is set: the group verifies the Bearer token
// itself with the admin project's verifier (see PassesAdminProject). A nil
// verifier (init failed at boot, logged there at ERROR) fails CLOSED: every
// caller gets the same 404 as a stranger, never a pass.
func RequireAdminProjectEmail(a *AdminEmails, v TokenVerifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, ok := a.PassesAdminProject(c, v)
		if !ok {
			adminNotFound(c)
			return
		}
		c.Set(CtxAdminEmail, strings.ToLower(strings.TrimSpace(p.Email)))
		c.Set(CtxAdminUID, p.UID)
		c.Next()
	}
}

func adminNotFound(c *gin.Context) {
	c.Data(http.StatusNotFound, "text/plain", []byte(adminNotFoundBody))
	c.Abort()
}

// AdminEmailFrom returns the email the admin gate admitted.
func AdminEmailFrom(c *gin.Context) string {
	v, _ := c.Get(CtxAdminEmail)
	s, _ := v.(string)
	return s
}

// AdminUIDFrom returns the Firebase uid the admin gate admitted.
func AdminUIDFrom(c *gin.Context) string {
	v, _ := c.Get(CtxAdminUID)
	s, _ := v.(string)
	return s
}
