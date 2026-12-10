package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// fakeWaitlistExport is fakeExport plus the account's waitlist row (MM180).
type fakeWaitlistExport struct {
	*fakeExport
	entry *telemetry.WaitlistEntry
}

func (f *fakeWaitlistExport) ExportWaitlistForUser(context.Context, string) (*telemetry.WaitlistEntry, error) {
	return f.entry, nil
}

// MM180: the data export includes the waitlist row holding the account's
// email, with the platforms, the consent version and the latest deletion date.
func TestExportListsWaitlistEntry(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	joined := now.Add(-48 * time.Hour)
	confirmed := now.Add(-47 * time.Hour)
	f := &fakeWaitlistExport{
		fakeExport: &fakeExport{users: map[string]*models.User{"firebase-uid": {ID: "user-1", Email: "ada@example.com", Tier: "free", CreatedAt: now}}},
		entry: &telemetry.WaitlistEntry{Email: "ada@example.com", Android: true, IOS: true, Locale: "de-de", Source: "footer",
			ConsentVersion: "2026-12-10", CreatedAt: joined, ConfirmedAt: &confirmed},
	}
	w := call(waitlistExportRouter(t, f, now), "GET", "/account/data/export", "", map[string]string{"X-Test-Signed": "1"})
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var raw []byte
	for _, zf := range zr.File {
		if zf.Name == "waitlist.json" {
			rc, _ := zf.Open()
			raw, _ = io.ReadAll(rc)
			rc.Close()
		}
	}
	var got struct {
		Note    string           `json:"note"`
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.Note == "" || len(got.Entries) != 1 {
		t.Fatalf("waitlist.json %s (%v)", raw, err)
	}
	e := got.Entries[0]
	if e["email"] != "ada@example.com" || e["source"] != "footer" || e["language"] != "de-de" || e["consentTextVersion"] != "2026-12-10" ||
		e["confirmedAt"] != "2026-12-08T13:00:00Z" || e["deletedBy"] != "2028-12-08T12:00:00Z" {
		t.Errorf("entry %v", e)
	}
	if ps, _ := e["platforms"].([]any); len(ps) != 2 || ps[0] != "android" || ps[1] != "ios" {
		t.Errorf("platforms %v", e["platforms"])
	}
	for _, k := range []string{"confirm_token_hash", "unsubscribe_token_hash", "token"} {
		if _, ok := e[k]; ok {
			t.Errorf("export must not carry %s", k)
		}
	}
	// No row: an empty list, never a failure.
	f.entry = nil
	w = call(waitlistExportRouter(t, f, now), "GET", "/account/data/export", "", map[string]string{"X-Test-Signed": "1"})
	if w.Code != 200 {
		t.Errorf("no row: %d", w.Code)
	}
}

func waitlistExportRouter(t *testing.T, f *fakeWaitlistExport, now time.Time) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := NewAccountDataHandler(f.fakeExport, nil, services.NewJobManager(), quiet)
	h.now = func() time.Time { return now }
	h.SetExport(ExportConfig{Store: f, OutputDir: t.TempDir()})
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if c.GetHeader("X-Test-Signed") == "1" {
			c.Set(middleware.CtxPrincipal, &middleware.Principal{UID: "firebase-uid"})
		}
		c.Next()
	})
	r.GET("/account/data/export", h.limitExport(), h.Export)
	return r
}
