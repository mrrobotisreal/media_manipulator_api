package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

type fakeConnectorExport struct {
	*fakeExport
	apps []telemetry.ConnectedAppExport
}

func (f *fakeConnectorExport) ExportConnectedApps(context.Context, string) ([]telemetry.ConnectedAppExport, error) {
	return f.apps, nil
}

// MM208 decision 6: the data export lists connected AI apps (app,
// permissions, dates), never a token.
func TestExportListsConnectedApps(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	connected, used := now.Add(-48*time.Hour), now.Add(-time.Hour)
	f := &fakeConnectorExport{
		fakeExport: &fakeExport{users: map[string]*models.User{"firebase-uid": {ID: "user-1", Tier: "free", CreatedAt: now}}},
		apps: []telemetry.ConnectedAppExport{{App: "claude", AppName: "Claude", ClientID: "https://claude.ai/oauth/mcp-oauth-client-metadata",
			RedirectHost: "claude.ai", Permissions: "darkroom:read darkroom:edit", ConnectedAt: &connected, LastUsedAt: &used}},
	}
	gin.SetMode(gin.TestMode)
	h := NewAccountDataHandler(f, nil, services.NewJobManager(), quiet)
	h.now = func() time.Time { return now }
	h.SetExport(ExportConfig{Store: f, OutputDir: t.TempDir()})
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(middleware.CtxPrincipal, &middleware.Principal{UID: "firebase-uid"}) })
	r.GET("/account/data/export", h.limitExport(), h.Export)
	w := call(r, "GET", "/account/data/export", "", signed)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var raw, readme []byte
	for _, zf := range zr.File {
		rc, _ := zf.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		switch zf.Name {
		case "connected-apps.json":
			raw = b
		case "README.txt":
			readme = b
		}
	}
	var doc struct {
		Apps []map[string]any `json:"apps"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Apps) != 1 {
		t.Fatalf("connected-apps.json: %s (%v)", raw, err)
	}
	a := doc.Apps[0]
	if a["app"] != "claude" || a["appName"] != "Claude" || a["redirectHost"] != "claude.ai" || a["disconnectedAt"] != nil {
		t.Errorf("entry %v", a)
	}
	if p, _ := a["permissions"].([]any); len(p) != 2 || p[0] != "darkroom:read" {
		t.Errorf("permissions %v", a["permissions"])
	}
	for k := range a {
		if strings.Contains(strings.ToLower(k), "token") || strings.Contains(strings.ToLower(k), "hash") {
			t.Errorf("the export must hold no token: %s", k)
		}
	}
	if len(readme) > 0 && !strings.Contains(string(readme), "connected-apps.json") {
		t.Error("README.txt must describe connected-apps.json")
	}
}
