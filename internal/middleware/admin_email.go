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

// RequireAdminEmail is the middleware on every /api/admin route. Everyone who
// does not pass gets the router's own 404 (never 401/403, never a log line
// naming the route), so the surface is invisible to a probe.
func RequireAdminEmail(a *AdminEmails) gin.HandlerFunc {
	return func(c *gin.Context) {
		email, ok := a.Passes(c)
		if !ok {
			c.Data(http.StatusNotFound, "text/plain", []byte(adminNotFoundBody))
			c.Abort()
			return
		}
		c.Set(CtxAdminEmail, email)
		c.Next()
	}
}

// AdminEmailFrom returns the email RequireAdminEmail admitted.
func AdminEmailFrom(c *gin.Context) string {
	v, _ := c.Get(CtxAdminEmail)
	s, _ := v.(string)
	return s
}
