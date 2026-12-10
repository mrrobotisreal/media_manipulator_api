package photo

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// catalogueFonts lists the caption catalogue's TTFs in assets/fonts/studio.
func catalogueFonts(t *testing.T) []OutlineFont {
	t.Helper()
	dir := filepath.Join("..", "..", "assets", "fonts", "studio")
	var out []OutlineFont
	for _, f := range models.StudioCaptionFonts {
		out = append(out, OutlineFont{Family: f.Family, Weight: 400, Path: filepath.Join(dir, f.Regular)})
		if f.Bold != "" {
			out = append(out, OutlineFont{Family: f.Family, Weight: 700, Path: filepath.Join(dir, f.Bold)})
		}
	}
	return out
}

func shapingGoldens(t *testing.T) map[string][]byte {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("testdata", "shaping", "*.json"))
	if err != nil || len(files) < 20 {
		t.Fatalf("want >= 20 shaping goldens, got %d (%v)", len(files), err)
	}
	sort.Strings(files)
	out := map[string][]byte{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[strings.TrimSuffix(filepath.Base(f), ".json")] = b
	}
	return out
}

// TestOutlineConformanceShapingGoldens: every outline the browser stored in
// the shaping goldens is the outline of that glyph in the server's font file.
func TestOutlineConformanceShapingGoldens(t *testing.T) {
	oc := NewOutlineChecker(catalogueFonts(t))
	if err := oc.Ready(); err != nil {
		t.Fatal(err)
	}
	glyphs := 0
	for name, raw := range shapingGoldens(t) {
		t.Run(name, func(t *testing.T) {
			if err := oc.CheckShaped(raw, ""); err != nil {
				t.Fatal(err)
			}
		})
		var s struct{ Glyphs map[string]string }
		_ = json.Unmarshal(raw, &s)
		glyphs += len(s.Glyphs)
	}
	t.Logf("%d stored outlines verified", glyphs)
}

// TestOutlineConformanceTextGoldens runs the doc-level check over the raster
// golden docs (Sanitize output, as on a save).
func TestOutlineConformanceTextGoldens(t *testing.T) {
	oc := NewOutlineChecker(catalogueFonts(t))
	files, _ := filepath.Glob(filepath.Join("testdata", "golden-docs", "text_*.json"))
	if len(files) < 8 {
		t.Fatalf("want >= 8 text golden docs, got %d", len(files))
	}
	for _, f := range append(files, filepath.Join("testdata", "docs", "text-layers.json")) {
		raw, _ := os.ReadFile(f)
		doc, err := Sanitize(raw, Limits{})
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if err := oc.CheckDoc(doc); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
}

func mismatch(t *testing.T, err error) {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.Code != CodeOutlineMismatch {
		t.Fatalf("want %s, got %v", CodeOutlineMismatch, err)
	}
}

// TestOutlineConformanceRefusesTampering: a moved point, a dropped command, a
// glyph from another font file and an unknown font hash are all refused.
func TestOutlineConformanceRefusesTampering(t *testing.T) {
	oc := NewOutlineChecker(catalogueFonts(t))
	raw := shapingGoldens(t)["latin-kerning-ligature"]
	var s map[string]any
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	glyphs := s["glyphs"].(map[string]any)
	var key string
	for k, d := range glyphs {
		if d.(string) != "" && (key == "" || k < key) {
			key = k
		}
	}
	orig := glyphs[key].(string)
	tamper := func(mut func(map[string]any)) []byte {
		var c map[string]any
		_ = json.Unmarshal(raw, &c)
		mut(c)
		b, _ := json.Marshal(c)
		return b
	}
	// 1. One point moved by 2 font units.
	cmds, _ := parseGlyphPath(orig)
	cmds[1].v[0] += 2
	mismatch(t, oc.CheckShaped(tamper(func(c map[string]any) { c["glyphs"].(map[string]any)[key] = formatCmds(cmds) }), ""))
	// 2. A command dropped from the middle of the outline.
	cmds, _ = parseGlyphPath(orig)
	mid := len(cmds) / 2
	cut := formatCmds(append(append([]glyphCmd{}, cmds[:mid]...), cmds[mid+1:]...))
	mismatch(t, oc.CheckShaped(tamper(func(c map[string]any) { c["glyphs"].(map[string]any)[key] = cut }), ""))
	// 3. Another glyph's outline under this key.
	for k, d := range glyphs {
		if k != key && d != orig {
			mismatch(t, oc.CheckShaped(tamper(func(c map[string]any) { c["glyphs"].(map[string]any)[key] = d }), ""))
			break
		}
	}
	// 4. A font hash the server does not ship, and a family that does not match the file.
	mismatch(t, oc.CheckShaped(tamper(func(c map[string]any) {
		c["fonts"].([]any)[0].(map[string]any)["sha256"] = strings.Repeat("0", 64)
	}), ""))
	mismatch(t, oc.CheckShaped(tamper(func(c map[string]any) { c["fonts"].([]any)[0].(map[string]any)["family"] = "Inter" }), ""))
	// Untampered still passes (and a half-unit difference is inside the tolerance).
	if err := oc.CheckShaped(raw, ""); err != nil {
		t.Fatal(err)
	}
	cmds, _ = parseGlyphPath(orig)
	cmds[1].v[1] += 0.5
	if err := oc.CheckShaped(tamper(func(c map[string]any) { c["glyphs"].(map[string]any)[key] = formatCmds(cmds) }), ""); err != nil {
		t.Fatalf("half a unit must pass: %v", err)
	}
}

func formatCmds(cmds []glyphCmd) string {
	var b strings.Builder
	for _, c := range cmds {
		b.WriteByte(c.op)
		for i, v := range c.v {
			if i > 0 {
				if i%2 == 0 {
					b.WriteByte(' ')
				} else {
					b.WriteByte(',')
				}
			}
			b.WriteString(formatNumber(v))
		}
	}
	return b.String()
}
