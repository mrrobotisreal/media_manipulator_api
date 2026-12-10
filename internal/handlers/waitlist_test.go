package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/email"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/waitlist"
)

// fakeWaitlistRow is one in-memory mm_app_waitlist row.
type fakeWaitlistRow struct {
	telemetry.WaitlistJoin
	createdAt, sentAt time.Time
	sends             int
	confirmedAt       *time.Time
}

// fakeWaitlistStore applies the same rules as the SQL (waitlist.DecideRepeat,
// the union of boxes, token rotation) in memory.
type fakeWaitlistStore struct {
	mu      sync.Mutex
	rows    map[string]*fakeWaitlistRow
	joinErr error
	undone  []string
}

func newFakeWaitlistStore() *fakeWaitlistStore {
	return &fakeWaitlistStore{rows: map[string]*fakeWaitlistRow{}}
}

func (f *fakeWaitlistStore) JoinWaitlist(_ context.Context, in telemetry.WaitlistJoin, now time.Time) (waitlist.Action, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.joinErr != nil {
		return waitlist.ActionNone, f.joinErr
	}
	r, ok := f.rows[in.Email]
	if !ok {
		f.rows[in.Email] = &fakeWaitlistRow{WaitlistJoin: in, createdAt: now, sentAt: now, sends: 1}
		return waitlist.ActionInserted, nil
	}
	a := waitlist.DecideRepeat(waitlist.Existing{Confirmed: r.confirmedAt != nil, ConfirmSentAt: r.sentAt, ConfirmSends: r.sends}, now)
	if a == waitlist.ActionResent {
		r.Platforms = r.Platforms.Union(in.Platforms)
		r.Locale, r.ConfirmHash, r.UnsubHash = in.Locale, in.ConfirmHash, in.UnsubHash
		r.sentAt, r.sends = now, r.sends+1
	}
	return a, nil
}

func (f *fakeWaitlistStore) UndoWaitlistSend(_ context.Context, hash string, inserted bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.undone = append(f.undone, hash)
	for k, r := range f.rows {
		if r.ConfirmHash == hash && r.confirmedAt == nil {
			if inserted {
				delete(f.rows, k)
			} else {
				r.sentAt, r.sends = r.sentAt.Add(-time.Hour), r.sends-1
			}
		}
	}
	return nil
}

func (f *fakeWaitlistStore) ConfirmWaitlist(_ context.Context, hash string, now time.Time) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.rows {
		if r.ConfirmHash == hash {
			if r.confirmedAt == nil {
				t := now
				r.confirmedAt = &t
			}
			return r.Locale, true, nil
		}
	}
	return "", false, nil
}

func (f *fakeWaitlistStore) UnsubscribeWaitlist(_ context.Context, hash string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, r := range f.rows {
		if r.UnsubHash == hash {
			delete(f.rows, k)
			return r.Locale, true, nil
		}
	}
	return "", false, nil
}

func (f *fakeWaitlistStore) WaitlistSummary(context.Context) (telemetry.WaitlistSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s telemetry.WaitlistSummary
	for _, r := range f.rows {
		c := r.confirmedAt != nil
		if c {
			s.Confirmed++
		} else {
			s.Unconfirmed++
		}
		if r.Platforms.Android {
			if c {
				s.AndroidConfirmed++
			} else {
				s.AndroidUnconfirmed++
			}
		}
		if r.Platforms.IOS {
			if c {
				s.IOSConfirmed++
			} else {
				s.IOSUnconfirmed++
			}
		}
		if r.Source == waitlist.SourceFooter {
			s.FromFooter++
		} else {
			s.FromHome++
		}
	}
	return s, nil
}

// waitlistSpySender records every message.
type waitlistSpySender struct {
	mu      sync.Mutex
	enabled bool
	err     error
	sent    []email.Message
}

func (s *waitlistSpySender) Enabled() bool { return s.enabled }
func (s *waitlistSpySender) Send(_ context.Context, m email.Message) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return "", s.err
	}
	s.sent = append(s.sent, m)
	return "id", nil
}

type waitlistFixture struct {
	store  *fakeWaitlistStore
	sender *waitlistSpySender
	h      *WaitlistHandler
	r      *gin.Engine
	now    time.Time
	logs   *bytes.Buffer
}

func newWaitlistFixture(t *testing.T) *waitlistFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	f := &waitlistFixture{store: newFakeWaitlistStore(), sender: &waitlistSpySender{enabled: true},
		now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), logs: &bytes.Buffer{}}
	log := slog.New(slog.NewTextHandler(f.logs, nil))
	f.h = NewWaitlistHandler(f.store, f.sender, "https://api.example.test/", "https://site.example.test", log)
	f.h.now = func() time.Time { return f.now }
	f.r = gin.New()
	api := f.r.Group("/api")
	RegisterWaitlistRoutes(api, f.h)
	RegisterAdminWaitlistRoutes(api.Group("/admin"), f.h)
	return f
}

func (f *waitlistFixture) join(body string) (int, map[string]any) {
	w := call(f.r, http.MethodPost, "/api/waitlist", body, nil)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// lastLink returns the confirm or unsubscribe URL in the last email's text.
func (f *waitlistFixture) lastLink(t *testing.T, path string) string {
	t.Helper()
	if len(f.sender.sent) == 0 {
		t.Fatal("no email sent")
	}
	text := f.sender.sent[len(f.sender.sent)-1].Text
	i := strings.Index(text, "https://api.example.test"+path+"?")
	if i < 0 {
		t.Fatalf("no %s link in:\n%s", path, text)
	}
	end := strings.IndexAny(text[i:], " \n")
	return text[i : i+end]
}

func (f *waitlistFixture) follow(t *testing.T, method, link string) *http.Response {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	w := call(f.r, method, u.RequestURI(), "", nil)
	return w.Result()
}

const waitlistGood = `{"email":"ada@example.com","platforms":["android"],"locale":"en-US","source":"home","website":""}`

// MM180 acceptance 2: 202 for a new, a repeated and a malformed-but-plausible
// address, and the response is the same whatever the list held.
func TestWaitlistJoinAlwaysAccepts(t *testing.T) {
	f := newWaitlistFixture(t)
	code, body := f.join(waitlistGood)
	if code != http.StatusAccepted || body["status"] != "accepted" {
		t.Fatalf("new: %d %v", code, body)
	}
	if len(f.sender.sent) != 1 {
		t.Fatalf("new address must get one confirmation email, got %d", len(f.sender.sent))
	}
	// Repeated at once: same answer, no second email.
	code2, body2 := f.join(waitlistGood)
	if code2 != code || body2["status"] != body["status"] || len(f.sender.sent) != 1 {
		t.Errorf("repeat: %d %v, sent %d", code2, body2, len(f.sender.sent))
	}
	// Malformed but plausible: spaces and capitals are the same address.
	code3, _ := f.join(`{"email":"  ADA@Example.COM ","platforms":["ANDROID","ios"],"locale":"de","source":"footer"}`)
	if code3 != http.StatusAccepted || len(f.store.rows) != 1 {
		t.Errorf("plausible: %d, rows %d", code3, len(f.store.rows))
	}
	if _, ok := f.store.rows["ada@example.com"]; !ok {
		t.Error("the address must be stored lower-cased and trimmed")
	}
	// Unknown extra fields, missing source and locale: still a plain join.
	if code, _ := f.join(`{"email":"bob@example.org","platforms":["ios"],"extra":1}`); code != http.StatusAccepted {
		t.Errorf("minimal body: %d", code)
	}
	row := f.store.rows["bob@example.org"]
	if row == nil || row.Source != waitlist.SourceHome || row.Locale != "en-us" || row.ConsentVersion != waitlist.ConsentTextVersion {
		t.Errorf("defaults: %+v", row)
	}
	if strings.Contains(f.logs.String(), "ada@") || strings.Contains(f.logs.String(), "bob@") {
		t.Errorf("the address reached the log:\n%s", f.logs.String())
	}
}

// A confirmed address answers like any other and changes nothing: a stranger
// typing it cannot alter the boxes or trigger mail.
func TestWaitlistConfirmedAddressIsLeftAlone(t *testing.T) {
	f := newWaitlistFixture(t)
	f.join(waitlistGood)
	f.follow(t, http.MethodGet, f.lastLink(t, WaitlistConfirmPath))
	f.now = f.now.Add(time.Hour)
	code, _ := f.join(`{"email":"ada@example.com","platforms":["ios"]}`)
	r := f.store.rows["ada@example.com"]
	if code != http.StatusAccepted || len(f.sender.sent) != 1 || r.Platforms.IOS {
		t.Errorf("confirmed row changed: %d sent %d %+v", code, len(f.sender.sent), r.Platforms)
	}
}

// After the resend window a repeat resends (new tokens: the old links stop
// working), adds the new box, and stops at the cap.
func TestWaitlistResendRotatesTokensAndCaps(t *testing.T) {
	f := newWaitlistFixture(t)
	f.join(waitlistGood)
	oldConfirm := f.lastLink(t, WaitlistConfirmPath)
	f.now = f.now.Add(waitlist.ResendAfter + time.Second)
	f.join(`{"email":"ada@example.com","platforms":["ios"]}`)
	if len(f.sender.sent) != 2 {
		t.Fatalf("resend: sent %d", len(f.sender.sent))
	}
	if p := f.store.rows["ada@example.com"].Platforms; !p.Android || !p.IOS {
		t.Errorf("a resend must add boxes, never untick: %+v", p)
	}
	if res := f.follow(t, http.MethodGet, oldConfirm); !strings.HasSuffix(res.Header.Get("Location"), "waitlist="+WaitlistStateExpired) {
		t.Errorf("the first email's link must stop working: %s", res.Header.Get("Location"))
	}
	for i := 0; i < 5; i++ {
		f.now = f.now.Add(waitlist.ResendAfter + time.Second)
		f.join(waitlistGood)
	}
	if len(f.sender.sent) != waitlist.MaxConfirmSends {
		t.Errorf("sends %d, want the cap %d", len(f.sender.sent), waitlist.MaxConfirmSends)
	}
}

func TestWaitlistHoneypot(t *testing.T) {
	f := newWaitlistFixture(t)
	code, body := f.join(`{"email":"bot@example.com","platforms":["android"],"website":"https://spam.example"}`)
	if code != http.StatusAccepted || body["status"] != "accepted" {
		t.Errorf("honeypot: %d %v", code, body)
	}
	if len(f.store.rows) != 0 || len(f.sender.sent) != 0 {
		t.Error("a filled honeypot must store and send nothing")
	}
	// Checked before validation: junk with the honeypot filled is still a 202.
	if code, _ := f.join(`{"email":"nope","website":"x"}`); code != http.StatusAccepted {
		t.Errorf("honeypot before validation: %d", code)
	}
}

func TestWaitlistRefusals(t *testing.T) {
	f := newWaitlistFixture(t)
	for body, field := range map[string]string{
		`{"email":"ada@","platforms":["android"]}`:                  "email",
		`{"email":"Ada <ada@example.com>","platforms":["android"]}`: "email",
		`{"email":"ada@example.com","platforms":[]}`:                "platforms",
		`{"email":"ada@example.com","platforms":["windows"]}`:       "platforms",
		`not json`: "body",
		`{"email":"ada@example.com","platforms":"android"}`:                 "body",
		`{"email":"` + strings.Repeat("a", 5000) + `@x.co","platforms":[]}`: "body",
	} {
		code, out := f.join(body)
		if code != http.StatusBadRequest || out["error"] != "invalid_waitlist" || out["field"] != field {
			t.Errorf("%.40s: %d %v, want 400 %s", body, code, out, field)
		}
	}
	if len(f.sender.sent) != 0 || len(f.store.rows) != 0 {
		t.Error("a refused request stores and sends nothing")
	}
}

func TestWaitlistUnavailable(t *testing.T) {
	f := newWaitlistFixture(t)
	f.sender.enabled = false
	if code, out := f.join(waitlistGood); code != http.StatusServiceUnavailable || out["error"] != "waitlist_unavailable" {
		t.Errorf("email off: %d %v", code, out)
	}
	if len(f.store.rows) != 0 {
		t.Error("with email off nothing is stored")
	}
	g := newWaitlistFixture(t)
	g.h.store = nil
	if code, _ := g.join(waitlistGood); code != http.StatusServiceUnavailable {
		t.Errorf("no database: %d", code)
	}
	h := newWaitlistFixture(t)
	h.store.joinErr = errors.New("db down")
	if code, _ := h.join(waitlistGood); code != http.StatusServiceUnavailable {
		t.Errorf("store error: %d", code)
	}
}

// A refused confirmation email rolls the new row back, so the address is not
// kept without the visitor ever being asked.
func TestWaitlistSendFailureRollsBack(t *testing.T) {
	f := newWaitlistFixture(t)
	f.sender.err = &email.PermanentError{Msg: "resend status 422: invalid to"}
	code, out := f.join(waitlistGood)
	if code != http.StatusBadGateway || out["error"] != "waitlist_send_failed" {
		t.Errorf("%d %v", code, out)
	}
	if len(f.store.rows) != 0 || len(f.store.undone) != 1 {
		t.Errorf("rows %d undone %d", len(f.store.rows), len(f.store.undone))
	}
	f.sender.err = nil
	if code, _ := f.join(waitlistGood); code != http.StatusAccepted || len(f.sender.sent) != 1 {
		t.Errorf("retry after a failed send: %d sent %d", code, len(f.sender.sent))
	}
}

// The email: one confirm link and one unsubscribe link to this API, the
// List-Unsubscribe headers, the platforms named, the locale's language.
func TestWaitlistConfirmationEmail(t *testing.T) {
	f := newWaitlistFixture(t)
	f.join(`{"email":"ada@example.com","platforms":["android","ios"],"locale":"de-DE","source":"footer"}`)
	m := f.sender.sent[0]
	if m.To != "ada@example.com" || m.Subject == "" || m.HTML == "" {
		t.Fatalf("%+v", m)
	}
	confirm := f.lastLink(t, WaitlistConfirmPath)
	unsub := f.lastLink(t, WaitlistUnsubscribePath)
	if !strings.Contains(confirm, "&lang=de-de") || !strings.Contains(unsub, "&lang=de-de") {
		t.Errorf("links lack the locale: %s %s", confirm, unsub)
	}
	if m.Headers["List-Unsubscribe"] != "<"+unsub+">" || m.Headers["List-Unsubscribe-Post"] != "List-Unsubscribe=One-Click" {
		t.Errorf("headers %v", m.Headers)
	}
	row := f.store.rows["ada@example.com"]
	tok := strings.TrimPrefix(confirm[strings.Index(confirm, "token="):], "token=")
	tok = tok[:strings.Index(tok, "&")]
	if row.ConfirmHash != waitlist.HashToken(tok) || strings.Contains(row.ConfirmHash, tok) {
		t.Error("only the token's hash may be stored")
	}
	if strings.Contains(m.Text, "/account") {
		t.Error("the waitlist email is not about an account: no preferences link")
	}
}

func TestWaitlistConfirm(t *testing.T) {
	f := newWaitlistFixture(t)
	f.join(`{"email":"ada@example.com","platforms":["android"],"locale":"uk-UA"}`)
	res := f.follow(t, http.MethodGet, f.lastLink(t, WaitlistConfirmPath))
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "https://site.example.test/uk/?waitlist=confirmed" {
		t.Errorf("%d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if res.Header.Get("Referrer-Policy") != "no-referrer" || res.Header.Get("Cache-Control") != "no-store" {
		t.Error("a token link must not leak through Referer or a cache")
	}
	if f.store.rows["ada@example.com"].confirmedAt == nil {
		t.Error("row not confirmed")
	}
	// A second click still lands on "confirmed".
	if res := f.follow(t, http.MethodGet, f.lastLink(t, WaitlistConfirmPath)); !strings.HasSuffix(res.Header.Get("Location"), "waitlist=confirmed") {
		t.Errorf("second click: %s", res.Header.Get("Location"))
	}
	// Unknown and junk tokens: "expired", in the link's language.
	for _, q := range []string{"?token=" + strings.Repeat("A", 43) + "&lang=fr", "?token=%27%20OR%201%3D1&lang=fr", "?lang=fr"} {
		w := call(f.r, http.MethodGet, WaitlistConfirmPath+q, "", nil)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "https://site.example.test/fr/?waitlist=expired" {
			t.Errorf("%s: %d %s", q, w.Code, w.Header().Get("Location"))
		}
	}
}

// MM180 acceptance 2: unsubscribe deletes the row.
func TestWaitlistUnsubscribeDeletes(t *testing.T) {
	f := newWaitlistFixture(t)
	f.join(waitlistGood)
	link := f.lastLink(t, WaitlistUnsubscribePath)
	res := f.follow(t, http.MethodGet, link)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "https://site.example.test/?waitlist=removed" {
		t.Errorf("%d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if len(f.store.rows) != 0 {
		t.Fatal("unsubscribe must delete the row")
	}
	if res := f.follow(t, http.MethodGet, link); !strings.HasSuffix(res.Header.Get("Location"), "waitlist="+WaitlistStateUnknown) {
		t.Errorf("second click: %s", res.Header.Get("Location"))
	}
	// One-click (RFC 8058) POST from a mail client.
	f.join(`{"email":"eve@example.com","platforms":["ios"]}`)
	w := call(f.r, http.MethodPost, strings.TrimPrefix(f.lastLink(t, WaitlistUnsubscribePath), "https://api.example.test"), "List-Unsubscribe=One-Click", nil)
	if w.Code != http.StatusOK || len(f.store.rows) != 0 {
		t.Errorf("one-click: %d rows %d", w.Code, len(f.store.rows))
	}
	if w := call(f.r, http.MethodPost, WaitlistUnsubscribePath+"?token=nope", "", nil); w.Code != http.StatusOK {
		t.Errorf("one-click with a junk token: %d", w.Code)
	}
}

// MM180 acceptance 2: the admin summary counts by platform, confirmed state
// and source, and never returns an address.
func TestWaitlistAdminSummary(t *testing.T) {
	f := newWaitlistFixture(t)
	f.join(`{"email":"a@example.com","platforms":["android"],"source":"home"}`)
	f.follow(t, http.MethodGet, f.lastLink(t, WaitlistConfirmPath))
	f.join(`{"email":"b@example.com","platforms":["android","ios"],"source":"footer"}`)
	f.join(`{"email":"c@example.com","platforms":["ios"],"source":"home"}`)
	f.follow(t, http.MethodGet, f.lastLink(t, WaitlistConfirmPath))
	w := call(f.r, http.MethodGet, "/api/admin/waitlist/summary", "", nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "@") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var got struct {
		Total, Confirmed, Unconfirmed int
		Platforms                     map[string]map[string]int
		Sources                       map[string]int
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Total != 3 || got.Confirmed != 2 || got.Unconfirmed != 1 ||
		got.Platforms["android"]["confirmed"] != 1 || got.Platforms["android"]["unconfirmed"] != 1 ||
		got.Platforms["ios"]["confirmed"] != 1 || got.Platforms["ios"]["unconfirmed"] != 1 ||
		got.Sources["home"] != 2 || got.Sources["footer"] != 1 {
		t.Errorf("summary %+v", got)
	}
	// After an unsubscribe the summary shows it gone (the ticket's last "Your turn" step).
	f.join(`{"email":"d@example.com","platforms":["ios"]}`)
	f.follow(t, http.MethodGet, f.lastLink(t, WaitlistUnsubscribePath))
	w = call(f.r, http.MethodGet, "/api/admin/waitlist/summary", "", nil)
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.Total != 3 {
		t.Errorf("after unsubscribe total %d", got.Total)
	}
}

func TestWaitlistTokenPathsAreKnown(t *testing.T) {
	if !IsWaitlistTokenPath(WaitlistConfirmPath) || !IsWaitlistTokenPath(WaitlistUnsubscribePath) || IsWaitlistTokenPath(WaitlistPath) {
		t.Error("IsWaitlistTokenPath")
	}
}
