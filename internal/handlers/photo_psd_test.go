package handlers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
)

// MM220 handler tests. The fixtures are real Photoshop files made with
// ImageMagick (testdata/, ≤ 2 KB): 64×48 RGB 8-bit with two layers and a
// composite, the same as a PSB, a PSD whose composite is fully transparent,
// and a PSD whose Version Info says "no merged data".

const (
	im7PSDList = "      PSB* PSD       rw+   Adobe Large Document Format\n      PSD* PSD       rw+   Adobe Photoshop bitmap\n"
	im6PSDList = "      PSB* rw+   Adobe Large Document Format\n      PSD* rw+   Adobe Photoshop bitmap\n"
	noPSDList  = "      PNG* PNG       rw-   Portable Network Graphics\n"
)

func listRunner(out string, err error) services.FormatListRunner {
	return func(context.Context) (string, error) { return out, err }
}

func psdBytes(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPhotoPSDStartupCheckLogsBothAnswers(t *testing.T) {
	for _, c := range []struct {
		name     string
		run      services.FormatListRunner
		readable bool
		log      string
	}{
		{"im7 lists PSD", listRunner(im7PSDList, nil), true, "ImageMagick lists a PSD reader"},
		{"im6 lists PSD", listRunner(im6PSDList, nil), true, "ImageMagick lists a PSD reader"},
		{"no PSD coder", listRunner(noPSDList, nil), false, "ImageMagick lists no PSD reader"},
		{"convert missing", listRunner("", errors.New("exec: convert: not found")), false, "PSD reader check failed"},
	} {
		var buf bytes.Buffer
		h := NewPhotoHandler(newFakePhotoStore(), nil, nil, slog.New(slog.NewTextHandler(&buf, nil)))
		calls := 0
		run := func(ctx context.Context) (string, error) { calls++; return c.run(ctx) }
		h.CheckPSDReader(context.Background(), run)
		if calls != 1 {
			t.Errorf("%s: the format list ran %d times, want once", c.name, calls)
		}
		if h.psdReadable() != c.readable {
			t.Errorf("%s: readable = %v", c.name, h.psdReadable())
		}
		if !strings.Contains(buf.String(), c.log) || !strings.Contains(strings.ToLower(buf.String()), "psd") {
			t.Errorf("%s: log %q lacks %q", c.name, buf.String(), c.log)
		}
	}
}

func TestPhotoPSDRefusedUpFrontWithoutAReader(t *testing.T) {
	e := newPhotoEnv(t)
	e.h.CheckPSDReader(context.Background(), listRunner(noPSDList, nil))
	for _, name := range []string{"art.psd", "poster.PSB"} {
		fixture := "psd-rgb8-two-layers.psd"
		if strings.HasSuffix(strings.ToLower(name), ".psb") {
			fixture = "psb-rgb8-two-layers.psb"
		}
		w := e.post("free", name, psdBytes(t, fixture), nil)
		body := decode(t, w)
		if w.Code != http.StatusUnsupportedMediaType || body["error"] != "photo_unsupported_source" || body["message"] != photoUnsupportedMessage {
			t.Errorf("%s = %d %v", name, w.Code, body)
		}
	}
	if e.ing.calls != 0 || len(e.store.projects) != 0 || len(e.led.rows) != 0 {
		t.Fatal("a refused PSD must not be stored, ingested or ledgered")
	}
	if b := decode(t, e.do("GET", "/api/photo/capabilities", "free", nil, nil)); b["psd"] != false {
		t.Fatalf("capabilities psd = %v, want false", b["psd"])
	}
	// Before the start-up check has run, Photoshop files are refused too.
	e2 := newPhotoEnv(t)
	if w := e2.post("free", "art.psd", psdBytes(t, "psd-rgb8-two-layers.psd"), nil); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("unchecked server = %d", w.Code)
	}
}

func TestPhotoPSDAndPSBCreateProjects(t *testing.T) {
	e := newPhotoEnv(t)
	e.h.CheckPSDReader(context.Background(), listRunner(im6PSDList, nil))
	if b := decode(t, e.do("GET", "/api/photo/capabilities", "", nil, nil)); b["psd"] != true {
		t.Fatalf("capabilities psd = %v, want true", b["psd"])
	}
	e.ing.w, e.ing.h = 64, 48
	for _, c := range []struct {
		file, fixture, ext string
		large              bool
	}{
		{"Poster.psd", "psd-rgb8-two-layers.psd", "psd", false},
		{"Billboard.psb", "psb-rgb8-two-layers.psb", "psb", true},
	} {
		w := e.post("free", c.file, psdBytes(t, c.fixture), nil)
		if w.Code != http.StatusCreated {
			t.Fatalf("%s = %d %s", c.file, w.Code, w.Body.String())
		}
		body := decode(t, w)
		proj := body["project"].(map[string]any)
		id := proj["id"].(string)
		if proj["width"] != 64.0 || proj["height"] != 48.0 || proj["originalExt"] != c.ext {
			t.Fatalf("%s project = %v", c.file, proj)
		}
		psd, _ := body["psd"].(map[string]any)
		if psd["bits"] != 8.0 || psd["colorMode"] != "rgb" || psd["large"] != c.large {
			t.Fatalf("%s psd = %v", c.file, body["psd"])
		}
		// The original is kept as uploaded; the proxy is the ingest's.
		if _, err := os.Stat(filepath.Join(e.root, id, "original."+c.ext)); err != nil {
			t.Fatalf("%s original: %v", c.file, err)
		}
		if w := e.do("GET", "/api/photo/projects/"+id+"/proxy", "free", nil, nil); w.Code != http.StatusOK {
			t.Fatalf("%s proxy = %d", c.file, w.Code)
		}
		if w := e.do("GET", "/api/photo/projects/"+id+"/original", "free", nil, nil); w.Header().Get("Content-Type") != "image/vnd.adobe.photoshop" {
			t.Fatalf("%s original type = %q", c.file, w.Header().Get("Content-Type"))
		}
	}
	// A file named .psd that is not a Photoshop file is refused up front.
	if w := e.post("free", "fake.psd", jpegBytes, nil); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("fake psd = %d", w.Code)
	}
}

func TestPhotoPSDNoCompositeIsRefusedAndDiscarded(t *testing.T) {
	e := newPhotoEnv(t)
	e.h.CheckPSDReader(context.Background(), listRunner(im7PSDList, nil))
	e.ing.err = &services.PhotoPSDNoCompositeError{}
	w := e.post("free", "layers-only.psd", psdBytes(t, "psd-no-merged-data.psd"), nil)
	body := decode(t, w)
	if w.Code != http.StatusUnprocessableEntity || body["error"] != "photo_psd_no_composite" {
		t.Fatalf("no composite = %d %v", w.Code, body)
	}
	if psd, _ := body["psd"].(map[string]any); psd["bits"] != 8.0 || psd["colorMode"] != "rgb" {
		t.Fatalf("psd = %v", body["psd"])
	}
	for id := range e.store.projects {
		if !e.store.deleted[id] {
			t.Errorf("project %s must be discarded", id)
		}
		if _, err := os.Stat(filepath.Join(e.root, id)); err == nil {
			t.Errorf("directory %s must be removed", id)
		}
	}
	// The same error from a JPG ingest is an ordinary failure, not a PSD refusal.
	if w := e.post("free", "a.jpg", jpegBytes, nil); w.Code != http.StatusBadGateway || decode(t, w)["error"] != "photo_ingest_failed" {
		t.Fatalf("jpg with the PSD error = %d %s", w.Code, w.Body.String())
	}
}

func TestPhotoPSDOverThePixelCapIsRefusedFromTheHeader(t *testing.T) {
	e := newPhotoEnv(t)
	e.h.CheckPSDReader(context.Background(), listRunner(im7PSDList, nil))
	e.cfg.PhotoMaxMegapixels = 120
	big := psdBytes(t, "psd-rgb8-two-layers.psd")
	// Rewrite the header's canvas to 12000 × 10001 (just over 120 MP).
	big[14], big[15], big[16], big[17] = 0, 0, 0x27, 0x11 // height 10001
	big[18], big[19], big[20], big[21] = 0, 0, 0x2E, 0xE0 // width 12000
	w := e.post("free", "huge.psd", big, nil)
	body := decode(t, w)
	if w.Code != http.StatusRequestEntityTooLarge || body["error"] != "photo_too_many_pixels" || body["maxMegapixels"] != 120.0 {
		t.Fatalf("over the cap = %d %v", w.Code, body)
	}
	if e.ing.calls != 0 || len(e.store.projects) != 0 {
		t.Fatal("a PSD over the cap must be refused before a row or an ingest")
	}
	// The ingest's own ceiling still answers for a header that lied.
	e.ing.w, e.ing.h = 12000, 10001
	if w := e.post("free", "liar.psd", psdBytes(t, "psd-rgb8-two-layers.psd"), nil); w.Code != http.StatusRequestEntityTooLarge || decode(t, w)["error"] != "photo_too_many_pixels" {
		t.Fatalf("ingest ceiling = %d %s", w.Code, w.Body.String())
	}
}

func TestPhotoPSDStatelessExportChecksTheComposite(t *testing.T) {
	e := newRenderEnv(t)
	e.h.CheckPSDReader(context.Background(), listRunner(im7PSDList, nil))
	checked := 0
	e.h.SetPSDCheck(func(_ context.Context, path string) error {
		checked++
		if strings.Contains(path, "flat") {
			return &services.PhotoPSDNoCompositeError{}
		}
		return nil
	})
	post := func(name string) (int, map[string]any) {
		body, ct := multipartFields(t, map[string][]byte{"file": psdBytes(t, "psd-rgb8-two-layers.psd")}, map[string]string{"file": name}, map[string]string{"format": "png"})
		w := e.do("POST", "/api/photo/export", "", body, map[string]string{"Content-Type": ct, "X-MM-Session-ID": "s-psd"})
		return w.Code, decode(t, w)
	}
	if code, b := post("Poster.psd"); code != http.StatusAccepted {
		t.Fatalf("stateless PSD export = %d %v", code, b)
	}
	if code, b := post("flat.psd"); code != http.StatusUnprocessableEntity || b["error"] != "photo_psd_no_composite" {
		t.Fatalf("no composite = %d %v", code, b)
	}
	// The refusal refunds its unit; only the accepted export is charged.
	if checked != 2 || e.quota.used("s-psd", models.MetricOps) != 1 {
		t.Fatalf("checked %d ops %d", checked, e.quota.used("s-psd", models.MetricOps))
	}
	entries, _ := os.ReadDir(e.up)
	if len(entries) != 1 {
		t.Fatalf("upload dirs = %d, want the accepted one", len(entries))
	}
}
