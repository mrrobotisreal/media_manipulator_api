package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// AA16: the signup row's platform comes from the consumer app's User-Agent
// (mobile-app/src/lib/userAgent.ts), else web.
func TestPlatformFromUserAgent(t *testing.T) {
	cases := map[string]string{
		"MediaManipulator/1.4.0+27 (Android 15; SM-S928U)":       "android",
		"MediaManipulator/1.4.0+27 (iOS 18.1; iPhone16,2)":       "ios",
		"MediaManipulator/0.0.0+0 (Android unknown; unknown)":    "android",
		"  MediaManipulator/2.0.0+1 (iOS 17.0; iPad)  ":          "ios",
		"MediaManipulator/1.0.0+1":                               "web",
		"MediaManipulator/1.0.0+1 (Windows 11; PC)":              "web",
		"Mozilla/5.0 (Linux; Android 14; Pixel 8) Chrome/131":    "web",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X)": "web",
		"okhttp/4.12.0": "web",
		"":              "web",
	}
	for ua, want := range cases {
		if got := platformFromUserAgent(ua); got != want {
			t.Errorf("platformFromUserAgent(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestSignupOutboxPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{}
	h := NewAccountHandler(nil, tiers.New(cfg), cfg, nil, nil, nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/account/sync", nil)
	c.Request.Header.Set("User-Agent", "MediaManipulator/1.4.0+27 (Android 15; SM-S928U)")
	c.Request.Header.Set("CF-IPCountry", "br")
	u := &models.User{ID: "11111111-1111-4111-8111-111111111111", Tier: "free", Email: "a@example.com", DisplayName: "Ada"}
	for source, method := range map[string]string{"google": "google", "": "unknown", "magic-link": "other"} {
		ev := h.signupOutbox(c, source)(u, 1234)
		want := notifyoutbox.SignupPayload{Tier: "free", Method: method, Platform: "android", Country: "BR", TotalUsers: 1234}
		if ev.Type != notifyoutbox.TypeSignup || ev.TestMode || ev.Payload.(notifyoutbox.SignupPayload) != want {
			t.Fatalf("source %q: ev = %+v", source, ev)
		}
		raw, _ := json.Marshal(ev.Payload)
		if strings.Contains(string(raw), "@") || strings.Contains(string(raw), u.ID) || strings.Contains(string(raw), "Ada") {
			t.Fatalf("payload leaks identity: %s", raw)
		}
	}
}

func contactRig(t *testing.T, sender *fakeContactSender) (*ContactHandler, *notifyoutbox.FakeWriter, http.Handler) {
	t.Helper()
	h := NewContactHandler(sender, "", nil)
	h.newRef = func() string { return "ABCD2345EFGH" }
	ob := &notifyoutbox.FakeWriter{}
	h.SetOutbox(ob)
	return h, ob, contactRouter(h)
}

func TestContactOutboxAfterSendOnly(t *testing.T) {
	// Sent: one row, topic + reference only.
	_, ob, r := contactRig(t, &fakeContactSender{enabled: true})
	if w := postContact(r, validContactBody); w.Code != http.StatusAccepted {
		t.Fatalf("code %d", w.Code)
	}
	if ob.Len() != 1 {
		t.Fatalf("rows = %d", ob.Len())
	}
	want := notifyoutbox.ContactSubmittedPayload{Topic: "bug", Reference: "ABCD2345EFGH"}
	if ob.Events[0].Type != notifyoutbox.TypeContactSubmitted || ob.Events[0].Payload.(notifyoutbox.ContactSubmittedPayload) != want {
		t.Fatalf("row = %+v", ob.Events[0])
	}
	if p := string(ob.Payloads[0]); strings.Contains(p, "ada@example.com") || strings.Contains(p, "Ada") || strings.Contains(p, "GIF") {
		t.Fatalf("payload leaks the form: %s", p)
	}
	// Send failed, email disabled, invalid form: nothing.
	for name, tc := range map[string]struct {
		sender *fakeContactSender
		body   string
	}{
		"send failed": {&fakeContactSender{enabled: true, err: errors.New("provider 500")}, validContactBody},
		"disabled":    {&fakeContactSender{enabled: false}, validContactBody},
		"invalid":     {&fakeContactSender{enabled: true}, `{"name":"","email":"x","subject":"bug","message":"m"}`},
	} {
		_, ob, r := contactRig(t, tc.sender)
		_ = postContact(r, tc.body)
		if ob.Len() != 0 {
			t.Errorf("%s: wrote %d rows", name, ob.Len())
		}
	}
	// An outbox failure never changes the 202.
	_, ob, r = contactRig(t, &fakeContactSender{enabled: true})
	ob.Fail = errors.New("db down")
	if w := postContact(r, validContactBody); w.Code != http.StatusAccepted {
		t.Fatalf("outbox failure changed the answer: %d", w.Code)
	}
	// No outbox attached is fine.
	h := NewContactHandler(&fakeContactSender{enabled: true}, "", nil)
	h.SetOutbox(nil)
	if w := postContact(contactRouter(h), validContactBody); w.Code != http.StatusAccepted {
		t.Fatalf("nil outbox: %d", w.Code)
	}
}

func TestContactHoneypotWritesNothing(t *testing.T) {
	sender := &fakeContactSender{enabled: true}
	_, ob, r := contactRig(t, sender)
	body := `{"name":"Bot","email":"bot@example.com","subject":"other","message":"buy","website":"http://spam"}`
	if w := postContact(r, body); w.Code != http.StatusAccepted {
		t.Fatalf("code %d", w.Code)
	}
	if ob.Len() != 0 || len(sender.sent) != 0 {
		t.Fatalf("honeypot wrote %d rows, sent %d", ob.Len(), len(sender.sent))
	}
}
