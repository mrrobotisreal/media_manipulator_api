package photo

import (
	"strings"
	"testing"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// TestTextFamiliesMatchCaptionCatalog pins TextFamilies to Darkroom's caption
// catalogue (design §6.1): same families, same order, bold iff a 700 file ships.
func TestTextFamiliesMatchCaptionCatalog(t *testing.T) {
	if len(TextFamilies) != len(models.StudioCaptionFonts) {
		t.Fatalf("%d text families, %d caption fonts", len(TextFamilies), len(models.StudioCaptionFonts))
	}
	for i, f := range models.StudioCaptionFonts {
		if TextFamilies[i].Family != f.Family || TextFamilies[i].Bold != (f.Bold != "") {
			t.Errorf("text family %d = %+v, caption font %s bold=%q", i, TextFamilies[i], f.Family, f.Bold)
		}
	}
}

const textDoc = `{"version":1,"source":{"width":10,"height":10},"layers":[%s]}`

func textLayer(extra string) string {
	return strings.Replace(textDoc, "%s", `{"id":"t","kind":"text"`+extra+`}`, 1)
}

func TestContentLayerDefaultsAndClamps(t *testing.T) {
	l := sanitize(t, textLayer(`,"params":{"family":"Bebas Neue","weight":900,"size":3,"text":"x"}`))["layers"].([]any)[0].(map[string]any)
	p := l["params"].(map[string]any)
	if p["family"] != "Bebas Neue" || p["weight"] != 400.0 || p["size"] != 0.5 {
		t.Fatalf("no-bold family / size clamp: %v", p)
	}
	if l["shaped"] != nil || l["blend"] != "normal" || l["box"].(map[string]any)["w"] != 0.6 {
		t.Fatalf("defaults: %v", l)
	}
	if _, has := l["lock"]; has {
		t.Fatal("lock must be absent when unset")
	}
	if _, has := l["type"]; has {
		t.Fatal("a content layer never gains type")
	}
}

func TestContentLayerRefusals(t *testing.T) {
	cases := map[string]string{
		`,"blend":"luminosity"`:                                   CodeInvalidDoc, // adjustment-only blend
		`,"params":{"text":"` + strings.Repeat("a\\n", 20) + `"}`: CodeInvalidDoc, // 21 lines
		`,"params":{"text":"` + strings.Repeat("é", 2001) + `"}`:  CodeInvalidDoc,
		`,"params":{"fill":{"color":"red"}}`:                      CodeInvalidDoc,
		`,"lock":null`:                                            CodeInvalidDoc,
	}
	for extra, code := range cases {
		wantCode(t, textLayer(extra), Limits{}, code)
	}
	wantCode(t, `{"version":1,"source":{"width":1,"height":1},"layers":[{"id":"t","kind":"sticker"}]}`, Limits{}, CodeUnknownContentKind)
	wantCode(t, `{"version":1,"source":{"width":1,"height":1},"layers":[{"id":"t","kind":"text","type":"invert"}]}`, Limits{}, CodeInvalidDoc)
}

func shapeLayer(extra string) string {
	return strings.Replace(textDoc, "%s", `{"id":"s","kind":"shape"`+extra+`}`, 1)
}

// TestShapeLayerDefaultsAndClamps (MM222): defaults filled, out-of-range
// numbers clamped, optional fields absent, and no `shaped` on a shape.
func TestShapeLayerDefaultsAndClamps(t *testing.T) {
	l := sanitize(t, shapeLayer(""))["layers"].([]any)[0].(map[string]any)
	p := l["params"].(map[string]any)
	if p["shape"] != "rect" || p["fill"] != nil || p["stroke"] != nil {
		t.Fatalf("defaults: %v", p)
	}
	for _, k := range []string{"radius", "points", "arrow"} {
		if _, has := p[k]; has {
			t.Fatalf("%s must be absent when unset: %v", k, p)
		}
	}
	if _, has := l["shaped"]; has {
		t.Fatal("a shape layer never gains shaped")
	}
	l = sanitize(t, shapeLayer(`,"params":{"shape":"polygon","radius":3,"points":[{"x":-1,"y":0.5},{"x":2},{"y":1}],`+
		`"fill":{"color":"#ABCDEF","gradient":{"from":{"x":5}}},"stroke":{"width":1,"dash":"dot"},"future":1}`))["layers"].([]any)[0].(map[string]any)
	p = l["params"].(map[string]any)
	fill := p["fill"].(map[string]any)
	g := fill["gradient"].(map[string]any)
	if fill["color"] != "#abcdef" || fill["alpha"] != 1.0 || g["color"] != "#000000" || g["from"].(map[string]any)["x"] != 2.0 || g["from"].(map[string]any)["y"] != 0.0 || g["to"].(map[string]any)["y"] != 1.0 {
		t.Fatalf("fill: %v", fill)
	}
	if st := p["stroke"].(map[string]any); st["width"] != 0.05 || st["dash"] != "dot" || st["color"] != "#000000" {
		t.Fatalf("stroke: %v", st)
	}
	pts := p["points"].([]any)
	if p["radius"] != 0.5 || pts[0].(map[string]any)["x"] != 0.0 || pts[1].(map[string]any)["x"] != 1.0 || pts[2].(map[string]any)["x"] != 0.0 || p["future"] != 1.0 {
		t.Fatalf("clamps / unknown key: %v", p)
	}
}

func TestShapeLayerRefusals(t *testing.T) {
	for _, extra := range []string{
		`,"params":{"shape":"star"}`,
		`,"params":{"shape":"polygon"}`,
		`,"params":{"shape":"polygon","points":[{"x":0,"y":0},{"x":1,"y":1}]}`,
		`,"params":{"shape":"line","points":[{"x":0,"y":0}]}`,
		`,"params":{"shape":"line","arrow":"start"}`,
		`,"params":{"stroke":{"dash":"wavy"}}`,
		`,"params":{"radius":null}`,
		`,"params":{"points":null}`,
		`,"params":{"fill":{"color":"red"}}`,
		`,"params":{"points":[` + strings.TrimSuffix(strings.Repeat(`{"x":0,"y":0},`, 257), ",") + `]}`,
	} {
		wantCode(t, shapeLayer(extra), Limits{}, CodeInvalidDoc)
	}
	// A line without points (corner to corner) and a 256-point polygon are fine.
	sanitize(t, shapeLayer(`,"params":{"shape":"line","arrow":"both"}`))
	sanitize(t, shapeLayer(`,"params":{"shape":"polygon","points":[`+strings.TrimSuffix(strings.Repeat(`{"x":0.5,"y":0.5},`, 256), ",")+`]}`))
}

func TestContentLayerCap(t *testing.T) {
	var b strings.Builder
	for i := 0; i <= MaxContentLayers; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"id":"t` + itoa(i) + `","kind":"text"}`)
	}
	doc := strings.Replace(textDoc, "%s", b.String(), 1)
	wantCode(t, doc, Limits{}, CodeTooManyContentLayers)
	// A lower doc limit applies; a higher one never lifts the hard ceiling.
	wantCode(t, strings.Replace(textDoc, "%s", `{"id":"a","kind":"text"},{"id":"b","kind":"text"}`, 1), Limits{MaxContentLayers: 1}, CodeTooManyContentLayers)
	wantCode(t, doc, Limits{MaxContentLayers: 99}, CodeTooManyContentLayers)
	if n := ContentLayerCount([]byte(strings.Replace(textDoc, "%s", `{"id":"a","kind":"text"},{"id":"b","type":"invert"}`, 1))); n != 1 {
		t.Fatalf("ContentLayerCount = %d", n)
	}
	// MM222: text and shape layers count together.
	wantCode(t, strings.Replace(textDoc, "%s", `{"id":"a","kind":"text"},{"id":"b","kind":"shape"}`, 1), Limits{MaxContentLayers: 1}, CodeTooManyContentLayers)
	if n := ContentLayerCount([]byte(strings.Replace(textDoc, "%s", `{"id":"a","kind":"text"},{"id":"b","kind":"shape"}`, 1))); n != 2 {
		t.Fatalf("ContentLayerCount (text + shape) = %d", n)
	}
}

func shapedJSON(glyph, items string) string {
	return `,"shaped":{"v":1,"key":"0123456789abcdef","fonts":[{"family":"Inter","weight":400,"sha256":"` + strings.Repeat("a", 64) + `","upem":2048}],` +
		`"anchor":{"x":0,"y":0},"glyphs":{"0:5":"` + glyph + `"},"runs":[{"font":0,"size":0.1,"x0":0,"y0":0,"items":[` + items + `]}],"bg":[],"bounds":{"w":1,"h":1}}`
}

func TestShapedGrammarAndRefs(t *testing.T) {
	sanitize(t, textLayer(shapedJSON("M0,0L10.5,-3Q1,2 3,4C1,2 3,4 5,6Z", `["0:5",0.1,0]`)))
	for _, bad := range []string{
		"M0,0L1",     // arity
		"M0,0X1,2",   // unknown op
		"M0.123,0",   // 3 decimals
		"M1e3,0",     // exponent
		"M0,,0",      // empty field
		"M1234567,0", // 7 digits
		"M0,0 Z",     // separator after a full argument list
	} {
		wantCode(t, textLayer(shapedJSON(bad, `["0:5",0,0]`)), Limits{}, CodeInvalidDoc)
	}
	wantCode(t, textLayer(shapedJSON("M0,0Z", `["0:6",0,0]`)), Limits{}, CodeInvalidDoc) // glyph with no outline
	wantCode(t, textLayer(shapedJSON("M0,0Z", `["0:5",0]`)), Limits{}, CodeInvalidDoc)   // short item
	wantCode(t, strings.Replace(textLayer(shapedJSON("M0,0Z", `["0:5",0,0]`)), `"font":0`, `"font":1`, 1), Limits{}, CodeInvalidDoc)
	wantCode(t, strings.Replace(textLayer(shapedJSON("M0,0Z", `["0:5",0,0]`)), `"v":1`, `"v":2`, 1), Limits{}, CodeInvalidDoc)
}
