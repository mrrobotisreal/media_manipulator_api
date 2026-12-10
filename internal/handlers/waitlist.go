package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/email"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/waitlist"
)

// MM180: the app waitlist. A visitor leaves an email address on the home page
// or in the footer and gets ONE email when the Media Manipulator app is
// available for the platform they ticked. Double opt-in.
//
//	POST /api/waitlist  {email, platforms, locale, source, website}
//	  -> 202 {"status":"accepted"}  new, repeated, confirmed, honeypot: always the
//	                                same answer, so it never tells whether an
//	                                address is already on the list
//	  -> 400 {"error":"invalid_waitlist","field"}  email (not an address),
//	                                platforms (none of android / ios), body
//	  -> 503 {"error":"waitlist_unavailable"}      no database or email off
//	  -> 502 {"error":"waitlist_send_failed"}      the provider refused the
//	                                confirmation email (the row is rolled back)
//
//	GET  /api/waitlist/confirm?token=&lang=      303 to the site's home page,
//	                                ?waitlist=confirmed | expired
//	GET  /api/waitlist/unsubscribe?token=&lang=  deletes the row; 303 to the
//	                                home page, ?waitlist=removed | unknown
//	POST /api/waitlist/unsubscribe?token=        the same delete for a mail
//	                                client's one-click unsubscribe (RFC 8058);
//	                                200 {"status":"removed"} either way
//	GET  /api/admin/waitlist/summary             counts by platform, confirmed
//	                                state and source (admin group only)
//
// No quota charge. Abuse control: the honeypot, the `waitlist` limiter bucket
// (WAITLIST_PER_SESSION_PER_HOUR, WAITLIST_PER_IP_PER_HOUR, in cmd/api's
// routeLimitDispatcher), and waitlist.DecideRepeat (one confirmation email per
// address per 10 minutes, at most 3 in all). The address is never logged.

// Paths (cmd/api's route table and its access-log skip).
const (
	WaitlistPath            = "/api/waitlist"
	WaitlistConfirmPath     = "/api/waitlist/confirm"
	WaitlistUnsubscribePath = "/api/waitlist/unsubscribe"
)

const (
	waitlistMaxBody    = 4 << 10
	waitlistSendWindow = 15 * time.Second
	waitlistUnavailMsg = "The app waitlist is temporarily unavailable"
)

// Redirect states the UI's home page note reads from ?waitlist=.
const (
	WaitlistStateConfirmed = "confirmed"
	WaitlistStateExpired   = "expired"
	WaitlistStateRemoved   = "removed"
	WaitlistStateUnknown   = "unknown"
)

// IsWaitlistTokenPath reports whether a request carries a waitlist token in
// its query string (the access log skips it, like the MCP spike's path).
func IsWaitlistTokenPath(path string) bool {
	return path == WaitlistConfirmPath || path == WaitlistUnsubscribePath
}

// WaitlistStore is the slice of *telemetry.Store the waitlist uses.
type WaitlistStore interface {
	JoinWaitlist(ctx context.Context, in telemetry.WaitlistJoin, now time.Time) (waitlist.Action, error)
	UndoWaitlistSend(ctx context.Context, confirmHash string, inserted bool) error
	ConfirmWaitlist(ctx context.Context, confirmHash string, now time.Time) (locale string, found bool, err error)
	UnsubscribeWaitlist(ctx context.Context, unsubHash string) (locale string, found bool, err error)
	WaitlistSummary(ctx context.Context) (telemetry.WaitlistSummary, error)
}

// WaitlistHandler serves /api/waitlist and /api/admin/waitlist/summary.
type WaitlistHandler struct {
	store    WaitlistStore
	sender   email.Sender
	renderer *email.Renderer
	// apiBase prefixes the links in the email (https://api.media-manipulator.com);
	// siteBase is where they land (https://media-manipulator.com).
	apiBase  string
	siteBase string
	log      *slog.Logger
	now      func() time.Time
	newToken func() (token, hash string, err error)
}

// NewWaitlistHandler builds the handler. A nil store answers 503 on POST.
func NewWaitlistHandler(store WaitlistStore, sender email.Sender, apiBase, siteBase string, log *slog.Logger) *WaitlistHandler {
	if log == nil {
		log = slog.Default()
	}
	return &WaitlistHandler{
		store: store, sender: sender, renderer: email.MustRenderer(),
		apiBase:  strings.TrimRight(strings.TrimSpace(apiBase), "/"),
		siteBase: strings.TrimRight(strings.TrimSpace(siteBase), "/"),
		log:      log, now: time.Now, newToken: waitlist.NewToken,
	}
}

// RegisterWaitlistRoutes mounts the public routes. A nil handler mounts nothing.
func RegisterWaitlistRoutes(r gin.IRoutes, h *WaitlistHandler) {
	if h == nil {
		return
	}
	r.POST("/waitlist", h.Join)
	r.GET("/waitlist/confirm", h.Confirm)
	r.GET("/waitlist/unsubscribe", h.Unsubscribe)
	r.POST("/waitlist/unsubscribe", h.UnsubscribeOneClick)
}

// RegisterAdminWaitlistRoutes mounts the admin summary on the admin group.
func RegisterAdminWaitlistRoutes(admin gin.IRouter, h *WaitlistHandler) {
	if h == nil {
		return
	}
	admin.GET("/waitlist/summary", h.AdminSummary)
}

type waitlistBody struct {
	Email     string   `json:"email"`
	Platforms []string `json:"platforms"`
	Locale    string   `json:"locale"`
	Source    string   `json:"source"`
	// Website is the honeypot: a field humans never see. Filled means a bot.
	Website string `json:"website"`
}

func (h *WaitlistHandler) clock() time.Time {
	if h.now != nil {
		return h.now().UTC()
	}
	return time.Now().UTC()
}

// sendingEnabled reports whether the sender can deliver (NoopSender: false).
func (h *WaitlistHandler) sendingEnabled() bool {
	if h == nil || h.sender == nil {
		return false
	}
	if e, ok := h.sender.(interface{ Enabled() bool }); ok {
		return e.Enabled()
	}
	return true
}

func invalidWaitlist(c *gin.Context, field string) {
	c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_waitlist", "field": field})
}

func waitlistAccepted(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusAccepted, gin.H{"status": "accepted"})
}

// Join handles POST /api/waitlist.
func (h *WaitlistHandler) Join(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, waitlistMaxBody)
	raw, err := io.ReadAll(c.Request.Body)
	var b waitlistBody
	if err != nil || json.Unmarshal(raw, &b) != nil {
		invalidWaitlist(c, "body")
		return
	}
	// The honeypot answers exactly like a success, before validation, so a bot
	// learns nothing and nothing is stored or sent.
	if strings.TrimSpace(b.Website) != "" {
		waitlistAccepted(c)
		return
	}
	addr, ok := waitlist.NormalizeEmail(b.Email)
	if !ok {
		invalidWaitlist(c, "email")
		return
	}
	platforms, ok := waitlist.ParsePlatforms(b.Platforms)
	if !ok {
		invalidWaitlist(c, "platforms")
		return
	}
	if h.store == nil || !h.sendingEnabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "waitlist_unavailable", "message": waitlistUnavailMsg})
		return
	}
	locale := email.LocaleOrDefault(b.Locale)
	confirm, confirmHash, err := h.newToken()
	if err != nil {
		h.unavailable(c, "token", err)
		return
	}
	unsub, unsubHash, err := h.newToken()
	if err != nil {
		h.unavailable(c, "token", err)
		return
	}
	now := h.clock()
	action, err := h.store.JoinWaitlist(c.Request.Context(), telemetry.WaitlistJoin{
		Email: addr, Platforms: platforms, Locale: locale, Source: waitlist.NormalizeSource(b.Source),
		ConsentVersion: waitlist.ConsentTextVersion, ConfirmHash: confirmHash, UnsubHash: unsubHash,
	}, now)
	if err != nil {
		h.unavailable(c, "join", err)
		return
	}
	if !action.SendsEmail() {
		waitlistAccepted(c)
		return
	}
	// The email names the boxes this request ticked (a resend's row holds
	// these plus any ticked before).
	msg, err := h.confirmMessage(addr, locale, platforms, confirm, unsub, confirmHash)
	if err == nil {
		ctx, cancel := context.WithTimeout(c.Request.Context(), waitlistSendWindow)
		_, err = h.sender.Send(ctx, msg)
		cancel()
	}
	if err != nil {
		// Never the address: the action and the error class are enough.
		h.log.Warn("waitlist: confirmation email not sent", "inserted", action == waitlist.ActionInserted,
			"permanent", email.IsPermanent(err), "error", err.Error())
		uctx, ucancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 3*time.Second)
		if uerr := h.store.UndoWaitlistSend(uctx, confirmHash, action == waitlist.ActionInserted); uerr != nil {
			h.log.Warn("waitlist: rollback after a failed send failed", "error", uerr.Error())
		}
		ucancel()
		c.JSON(http.StatusBadGateway, gin.H{"error": "waitlist_send_failed"})
		return
	}
	waitlistAccepted(c)
}

// confirmMessage renders the double opt-in email.
func (h *WaitlistHandler) confirmMessage(to, locale string, p waitlist.Platforms, confirm, unsub, confirmHash string) (email.Message, error) {
	q := func(token string) string {
		return "?token=" + url.QueryEscape(token) + "&lang=" + url.QueryEscape(locale)
	}
	confirmURL := h.apiBase + WaitlistConfirmPath + q(confirm)
	unsubURL := h.apiBase + WaitlistUnsubscribePath + q(unsub)
	out, err := h.renderer.Render(email.KindAppWaitlistConfirm, locale, email.Data{
		BaseURL: h.siteBase, Android: p.Android, IOS: p.IOS, ConfirmURL: confirmURL, UnsubscribeURL: unsubURL,
	})
	if err != nil {
		return email.Message{}, err
	}
	return email.Message{
		To: to, Subject: out.Subject, Text: out.Text, HTML: out.HTML,
		Headers: map[string]string{
			"List-Unsubscribe":      "<" + unsubURL + ">",
			"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		},
		// One provider-side idempotency key per minted token pair.
		IdempotencyKey: "waitlist-" + confirmHash[:32],
	}, nil
}

func (h *WaitlistHandler) unavailable(c *gin.Context, what string, err error) {
	h.log.Warn("waitlist: "+what+" failed", "error", err.Error())
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "waitlist_unavailable", "message": waitlistUnavailMsg})
}

// landing is the site URL a link lands on: the home page in the row's (or the
// link's) language, with ?waitlist=<state> for the note to read.
func (h *WaitlistHandler) landing(locale, state string) string {
	return h.siteBase + email.URLPrefix(locale) + "/?waitlist=" + state
}

func (h *WaitlistHandler) redirect(c *gin.Context, locale, state string) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Redirect(http.StatusSeeOther, h.landing(locale, state))
}

// tokenHash reads ?token= and returns its hash, or "" for a value that cannot
// be one of ours (never sent to the database).
func tokenHash(c *gin.Context) string {
	t := strings.TrimSpace(c.Query("token"))
	if !waitlist.PlausibleToken(t) {
		return ""
	}
	return waitlist.HashToken(t)
}

// Confirm handles GET /api/waitlist/confirm?token=&lang=.
func (h *WaitlistHandler) Confirm(c *gin.Context) {
	lang := email.LocaleOrDefault(c.Query("lang"))
	hash := tokenHash(c)
	if hash == "" || h.store == nil {
		h.redirect(c, lang, WaitlistStateExpired)
		return
	}
	locale, found, err := h.store.ConfirmWaitlist(c.Request.Context(), hash, h.clock())
	if err != nil {
		h.log.Warn("waitlist: confirm failed", "error", err.Error())
		h.redirect(c, lang, WaitlistStateExpired)
		return
	}
	if !found {
		h.redirect(c, lang, WaitlistStateExpired)
		return
	}
	h.redirect(c, locale, WaitlistStateConfirmed)
}

// Unsubscribe handles GET /api/waitlist/unsubscribe?token=&lang=: the row
// holding the token is deleted.
func (h *WaitlistHandler) Unsubscribe(c *gin.Context) {
	lang := email.LocaleOrDefault(c.Query("lang"))
	locale, found := h.unsubscribe(c)
	if !found {
		h.redirect(c, lang, WaitlistStateUnknown)
		return
	}
	h.redirect(c, locale, WaitlistStateRemoved)
}

// UnsubscribeOneClick handles POST /api/waitlist/unsubscribe?token= from a mail
// client's unsubscribe button (RFC 8058). The answer does not depend on
// whether a row was found.
func (h *WaitlistHandler) UnsubscribeOneClick(c *gin.Context) {
	h.unsubscribe(c)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"status": WaitlistStateRemoved})
}

func (h *WaitlistHandler) unsubscribe(c *gin.Context) (string, bool) {
	hash := tokenHash(c)
	if hash == "" || h.store == nil {
		return "", false
	}
	locale, found, err := h.store.UnsubscribeWaitlist(c.Request.Context(), hash)
	if err != nil {
		h.log.Warn("waitlist: unsubscribe failed", "error", err.Error())
		return "", false
	}
	return locale, found
}

// AdminSummary handles GET /api/admin/waitlist/summary.
//
//	200 {"total", "confirmed", "unconfirmed",
//	     "platforms": {"android": {confirmed, unconfirmed}, "ios": {confirmed, unconfirmed}},
//	     "sources": {"home", "footer"}}
//
// A row with both boxes ticked counts under both platforms. No address is ever
// returned.
func (h *WaitlistHandler) AdminSummary(c *gin.Context) {
	if h.store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "waitlist_unavailable", "message": waitlistUnavailMsg})
		return
	}
	s, err := h.store.WaitlistSummary(c.Request.Context())
	if err != nil {
		if !errors.Is(err, telemetry.ErrNoStore) {
			h.log.Warn("waitlist: admin summary failed", "error", err.Error())
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "waitlist_unavailable", "message": waitlistUnavailMsg})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"total": s.Confirmed + s.Unconfirmed, "confirmed": s.Confirmed, "unconfirmed": s.Unconfirmed,
		"platforms": gin.H{
			"android": gin.H{"confirmed": s.AndroidConfirmed, "unconfirmed": s.AndroidUnconfirmed},
			"ios":     gin.H{"confirmed": s.IOSConfirmed, "unconfirmed": s.IOSUnconfirmed},
		},
		"sources": gin.H{"home": s.FromHome, "footer": s.FromFooter},
	})
}
