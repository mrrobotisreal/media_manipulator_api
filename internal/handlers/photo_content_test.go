package handlers

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MM221: text layers on save: the per-plan cap (photoContentLayers 8/8/32/32)
// and the outline conformance check (Q4: every save).

func textLayersDoc(t *testing.T, n int) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(`{"doc":{"version":1,"source":{"width":4000,"height":3000},"layers":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"id":"t` + itoa(i) + `","kind":"text","params":{"text":"Hi"}}`)
	}
	b.WriteString(`]}}`)
	return b.String()
}


func TestPhotoContentLayersPlanCap(t *testing.T) {
	e := newPhotoEnv(t)
	id := e.create("free")
	path := "/api/photo/projects/" + id
	// 8 text layers: within the free plan.
	if w := e.do("PUT", path, "free", []byte(textLayersDoc(t, 8)), map[string]string{"If-Match": "1"}); w.Code != http.StatusOK {
		t.Fatalf("8 layers = %d %s", w.Code, w.Body.String())
	}
	// 9: 403 photo_content_limit with the plan's limit and the upgrade path; the revision does not move.
	w := e.do("PUT", path, "free", []byte(textLayersDoc(t, 9)), map[string]string{"If-Match": "2"})
	body := decode(t, w)
	if w.Code != http.StatusForbidden || body["error"] != "photo_content_limit" || body["limit"] != 8.0 || body["used"] != 9.0 || body["upgradePath"] != "premium" {
		t.Fatalf("9 layers = %d %v", w.Code, body)
	}
	if e.store.projects[id].Revision != 2 {
		t.Fatal("a refused save must not move the revision")
	}
	// Premium allows 32; 33 is over the sanitizer's hard ceiling (422).
	pid := e.create("premium")
	if w := e.do("PUT", "/api/photo/projects/"+pid, "premium", []byte(textLayersDoc(t, 32)), map[string]string{"If-Match": "1"}); w.Code != http.StatusOK {
		t.Fatalf("premium 32 = %d %s", w.Code, w.Body.String())
	}
	w = e.do("PUT", "/api/photo/projects/"+pid, "premium", []byte(textLayersDoc(t, 33)), map[string]string{"If-Match": "2"})
	if w.Code != http.StatusUnprocessableEntity || decode(t, w)["code"] != "too_many_content_layers" {
		t.Fatalf("premium 33 = %d %s", w.Code, w.Body.String())
	}
}

func TestPhotoContentLayersOutlineCheckOnSave(t *testing.T) {
	e := newPhotoEnv(t)
	e.cfg.ContentStudioFontsDir = filepath.Join("..", "..", "assets", "fonts", "studio")
	raw, err := os.ReadFile(filepath.Join("..", "photo", "testdata", "golden-docs", "text_latin_outline_shadow.json"))
	if err != nil {
		t.Fatal(err)
	}
	id := e.create("free")
	path := "/api/photo/projects/" + id
	good := `{"doc":` + strings.TrimSpace(string(raw)) + `}`
	if w := e.do("PUT", path, "free", []byte(good), map[string]string{"If-Match": "1"}); w.Code != http.StatusOK {
		t.Fatalf("real outlines = %d %s", w.Code, w.Body.String())
	}
	// Tamper one stored outline: move its first point by 40 font units.
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	glyphs := doc["layers"].([]any)[0].(map[string]any)["shaped"].(map[string]any)["glyphs"].(map[string]any)
	for k, d := range glyphs {
		s := d.(string)
		if !strings.HasPrefix(s, "M") {
			continue
		}
		comma := strings.IndexByte(s, ',')
		glyphs[k] = "M9" + s[1:comma] + s[comma:]
		break
	}
	bad, _ := json.Marshal(map[string]any{"doc": doc})
	w := e.do("PUT", path, "free", bad, map[string]string{"If-Match": "2"})
	if w.Code != http.StatusUnprocessableEntity || decode(t, w)["code"] != "outline_mismatch" {
		t.Fatalf("tampered outline = %d %s", w.Code, w.Body.String())
	}
}
