// Package waitlist holds the pure rules of the MM180 app waitlist: a visitor
// leaves an email address on the home page or in the footer and gets ONE email
// when the Media Manipulator app is available for the platform they ticked. Not
// a newsletter.
//
// The rules here have no database and no network: address normalisation, the
// platform and source vocabularies, the token format and its hash, and the
// retention windows. internal/telemetry stores rows (waitlist_store.go),
// internal/handlers serves the routes (waitlist.go), the cleanup purger
// applies the windows (purge_store.go rules app_waitlist_*).
//
// Privacy rules, enforced by tests:
//   - the address is lower-cased and trimmed, never logged, never sent to
//     analytics;
//   - only SHA-256 hashes of the confirm and unsubscribe tokens are stored;
//   - POST /api/waitlist answers 202 for every plausible address, so the
//     response never tells whether an address is already on the list.
package waitlist

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/mail"
	"strings"
	"time"
)

// ConsentTextVersion is the version of the consent sentence under the form
// (the UI's `appWaitlist.consent` string). Stored on every row; bump it when
// that sentence changes meaning.
const ConsentTextVersion = "2026-12-10"

// Sources: where the form was sent from (the CHECK domain of
// mm_app_waitlist.source).
const (
	SourceHome   = "home"
	SourceFooter = "footer"
)

// Platforms: the boxes on the form.
const (
	PlatformAndroid = "android"
	PlatformIOS     = "ios"
)

// Retention windows (the ticket's decision 3).
const (
	// UnconfirmedRetention: a row nobody confirmed is deleted this long after
	// its last confirmation email.
	UnconfirmedRetention = 7 * 24 * time.Hour
	// MaxRetentionMonths: every row is deleted this many months after it was
	// created, confirmed or not.
	MaxRetentionMonths = 24
	// ResendAfter: a repeat request for a still-unconfirmed address sends a new
	// confirmation email at most this often (the answer is 202 either way).
	ResendAfter = 10 * time.Minute
	// MaxConfirmSends caps the confirmation emails one unconfirmed row can
	// cause, so the form cannot be used to flood someone else's inbox.
	MaxConfirmSends = 3
)

// Action is what a join request does to the list.
type Action int

const (
	// ActionNone changes nothing visible and sends nothing (a confirmed
	// address, or a repeat inside the resend window or past the send cap).
	ActionNone Action = iota
	// ActionInserted added a new unconfirmed row: send the confirmation.
	ActionInserted
	// ActionResent rotated the tokens of an unconfirmed row: send the
	// confirmation again (only the newest email's links work).
	ActionResent
)

// SendsEmail reports whether the action needs a confirmation email.
func (a Action) SendsEmail() bool { return a == ActionInserted || a == ActionResent }

// Existing is what a join request needs to know about a row already on the
// list for the same address.
type Existing struct {
	Confirmed     bool
	ConfirmSentAt time.Time
	ConfirmSends  int
}

// DecideRepeat is the rule for a join request whose address is already on the
// list. A confirmed row is left alone: a stranger who types someone's address
// must not change what that person signed up for. An unconfirmed row gets the
// new boxes added (the confirmation covers them) and a fresh confirmation
// email, at most every ResendAfter and MaxConfirmSends times in all.
func DecideRepeat(e Existing, now time.Time) Action {
	if e.Confirmed {
		return ActionNone
	}
	if e.ConfirmSends >= MaxConfirmSends || now.Sub(e.ConfirmSentAt) < ResendAfter {
		return ActionNone
	}
	return ActionResent
}

// MaxEmail is the longest address accepted (RFC 5321 path limit).
const MaxEmail = 254

// tokenBytes is the entropy of a confirm or unsubscribe token (256 bits).
const tokenBytes = 32

// NormalizeEmail trims and lower-cases an address and reports whether it is a
// plausible one: a bare address (no display name), a dotted domain, no spaces
// or angle brackets, at most MaxEmail bytes. It is a sanity check, not
// deliverability proof: the confirmation email is the proof.
func NormalizeEmail(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || len(s) > MaxEmail || strings.ContainsAny(s, " \t\r\n<>,;\"") {
		return "", false
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Name != "" || addr.Address != s {
		return "", false
	}
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at == len(s)-1 {
		return "", false
	}
	domain := s[at+1:]
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return "", false
	}
	return s, true
}

// Platforms are the ticked boxes.
type Platforms struct {
	Android bool
	IOS     bool
}

// Any reports whether at least one box is ticked.
func (p Platforms) Any() bool { return p.Android || p.IOS }

// Union adds the boxes of q (a repeat request never unticks a platform).
func (p Platforms) Union(q Platforms) Platforms {
	return Platforms{Android: p.Android || q.Android, IOS: p.IOS || q.IOS}
}

// List is the platforms as their wire names, android first.
func (p Platforms) List() []string {
	out := []string{}
	if p.Android {
		out = append(out, PlatformAndroid)
	}
	if p.IOS {
		out = append(out, PlatformIOS)
	}
	return out
}

// ParsePlatforms reads the request's platform list. Unknown names, duplicates
// and case are tolerated; the result is ok only when at least one known
// platform was named.
func ParsePlatforms(in []string) (Platforms, bool) {
	var p Platforms
	for _, v := range in {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case PlatformAndroid:
			p.Android = true
		case PlatformIOS, "iphone":
			p.IOS = true
		}
	}
	return p, p.Any()
}

// NormalizeSource maps the request's source to the vocabulary; empty or
// unknown is SourceHome (the field is a label, never worth a refusal).
func NormalizeSource(s string) string {
	if strings.TrimSpace(strings.ToLower(s)) == SourceFooter {
		return SourceFooter
	}
	return SourceHome
}

// NewToken returns a fresh URL-safe token (256 bits from crypto/rand) and its
// stored hash. Only the hash is ever written to the database.
func NewToken() (token, hash string, err error) {
	buf := make([]byte, tokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	token = base64.RawURLEncoding.EncodeToString(buf)
	return token, HashToken(token), nil
}

// HashToken is the stored form of a token: SHA-256, lower-case hex (64
// characters, the CHECK on mm_app_waitlist).
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// PlausibleToken reports whether a query-string token has the shape NewToken
// produces, so a junk value never reaches the database.
func PlausibleToken(token string) bool {
	if len(token) != base64.RawURLEncoding.EncodedLen(tokenBytes) {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(token)
	return err == nil
}

// ExpiresAt is when a row created at createdAt is deleted at the latest.
func ExpiresAt(createdAt time.Time) time.Time {
	return createdAt.AddDate(0, MaxRetentionMonths, 0)
}
