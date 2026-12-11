package photo

// MM221: content layers (design docs/design/APERTURE_CONTENT_LAYERS.md §5.3,
// §5.6, §6.2-§6.3). A content layer sits in doc.layers beside the adjustment
// layers; it carries `kind` (never `type`) and, for text, the glyph outlines
// the browser shaped once (`shaped`). This file is the Go mirror of
// contentLayerSchema / textParamsSchema / shapedTextSchema / shapeParamsSchema
// (MM222) in the UI's lib/photo/photoTypes.ts: same defaults, same clamps,
// same caps.

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// Content-layer caps (== photoTypes.ts PHOTO_MAX_CONTENT_LAYERS, TEXT_MAX_*, SHAPED_MAX_*).
const (
	MaxContentLayers = 32 // hard ceiling; the per-plan cap is tiers photoContentLayers
	textMaxChars     = 2000
	textMaxLines     = 20
	shapedMaxBytes   = 1 << 20
	shapedMaxGlyphs  = 2000
	shapedMaxItems   = 4000
	shapedMaxRuns    = 256
	shapedMaxFonts   = 8
	shapedMaxBG      = 20
)

// CodeUnknownContentKind refuses a content layer whose kind this build does not know.
const CodeUnknownContentKind = "unknown_content_kind"

// CodeTooManyContentLayers refuses a doc over MaxContentLayers (the per-plan
// cap is checked by the handler: 403 photo_content_limit).
const CodeTooManyContentLayers = "too_many_content_layers"

// CodeOutlineMismatch is the conformance check's refusal (outlines.go).
const CodeOutlineMismatch = "outline_mismatch"

// TextFamilies is the text family catalogue (Darkroom's caption fonts, design
// §6.1) with whether a 700 file ships, in picker order. Pinned to
// models.StudioCaptionFonts by TestTextFamiliesMatchCaptionCatalog and to the
// UI's PHOTO_TEXT_FAMILIES by the shared fixtures.
var TextFamilies = []struct {
	Family string
	Bold   bool
}{
	{"Inter", true}, {"Noto Sans", true}, {"Open Sans", true}, {"Montserrat", true}, {"Poppins", true},
	{"Raleway", true}, {"DejaVu Sans", true}, {"Oswald", true}, {"Bebas Neue", false}, {"Anton", false},
	{"Bangers", false}, {"Titan One", false}, {"Lilita One", false}, {"Bowlby One", false},
	{"Rubik Mono One", false}, {"Russo One", false}, {"Playfair Display", true}, {"Merriweather", true},
	{"Lora", true}, {"JetBrains Mono", true}, {"Space Mono", true}, {"Dancing Script", true},
	{"Pacifico", false}, {"Noto Sans Hebrew", true}, {"Noto Sans Arabic", true}, {"Noto Sans SC", false},
	{"Noto Sans KR", false},
}

// TextDefaultFamily is what an unknown family clamps to.
const TextDefaultFamily = "Inter"

func textFamily(name string) (bold, ok bool) {
	for _, f := range TextFamilies {
		if f.Family == name {
			return f.Bold, true
		}
	}
	return false, false
}

var contentBlendEnum = enumNode{vals: []string{"normal", "multiply", "screen", "overlay"}, def: "normal"}

// contentParams: one params spec per content kind.
var contentParams = map[string]node{"text": textParamsSpec, "shape": shapeParamsSpec}

// cleanContentLayer cleans one layer that has a `kind` key.
func cleanContentLayer(m map[string]any, path string, c *ctx) (any, bool, *ValidationError) {
	if _, both := m["type"]; both {
		return nil, false, fail(CodeInvalidDoc, path+"/type", "a content layer has kind, never type")
	}
	k, _ := m["kind"].(string)
	params, known := contentParams[k]
	if !known {
		return nil, false, fail(CodeUnknownContentKind, path+"/kind", "unknown content kind %q", k)
	}
	spec := obj(
		f("id", idNode{}),
		f("name", optNode{strNode{max: maxNameLen}}),
		f("group", optNode{strNode{max: maxNameLen}}),
		f("enabled", boolNode{def: true}),
		f("opacity", num(0, 1, 1)),
		f("blend", contentBlendEnum),
		f("mask", layerMask{}),
		f("kind", enumNode{vals: []string{k}, def: k}),
		f("box", obj(f("x", num(-1, 2, 0.5)), f("y", num(-1, 2, 0.5)), f("w", num(0.001, 4, 0.6)), f("h", num(0.001, 4, 0.12)), f("rotate", num(-180, 180, 0)))),
		f("lock", optNode{boolNode{}}),
		f("params", params),
	)
	if k == "text" {
		spec.fields = append(spec.fields, f("shaped", nullNode{shapedNode{}}))
	}
	return spec.clean(m, true, path, c)
}

// ---- ShapeParams (MM222, design §7.1; == photoTypes.ts shapeParamsSchema) ----

// Shape caps (== photoTypes.ts SHAPE_MAX_POINTS, SHAPE_MAX_STROKE).
const (
	shapeMaxPoints = 256
	shapeMaxStroke = 0.05
)

// shapeParamsSpec: the outline is computed from these params (shapePath.ts and
// its port in photo_render.py), never stored. Points and gradient ends are
// box-local fractions; the stroke width is in H units.
var shapeParamsSpec = obj(
	f("shape", enumNode{vals: []string{"rect", "ellipse", "line", "polygon"}, def: "rect"}),
	f("fill", nullNode{obj(
		f("color", colorNode{def: "#ffffff"}), f("alpha", num(0, 1, 1)),
		f("gradient", nullNode{obj(f("color", colorNode{def: "#000000"}), f("alpha", num(0, 1, 1)), f("from", pt(0.5, 0)), f("to", pt(0.5, 1)))}),
	)}),
	f("stroke", nullNode{obj(
		f("color", colorNode{def: "#000000"}), f("alpha", num(0, 1, 1)), f("width", num(0, shapeMaxStroke, 0.005)),
		f("dash", enumNode{vals: []string{"solid", "dash", "dot"}, def: "solid"}),
	)}),
	f("radius", optNode{num(0, 0.5, 0)}),
	f("points", optNode{arrNode{item: obj(f("x", num(0, 1, 0)), f("y", num(0, 1, 0))), max: shapeMaxPoints}}),
	f("arrow", optNode{enumNode{vals: []string{"none", "end", "both"}, def: "none"}}),
).withPost(func(m map[string]any, path string, _ *ctx) *ValidationError {
	pts, has := m["points"].([]any)
	switch m["shape"] {
	case "polygon":
		if len(pts) < 3 {
			return fail(CodeInvalidDoc, path+"/points", "a polygon needs 3..%d points", shapeMaxPoints)
		}
	case "line":
		if has && len(pts) != 2 {
			return fail(CodeInvalidDoc, path+"/points", "a line has exactly 2 points")
		}
	}
	return nil
})

// ---- TextParams (design §6.3) ----

var textParamsSpec = obj(
	f("text", textNode{}),
	f("family", familyNode{}),
	f("weight", weightNode{}),
	f("size", num(0.005, 0.5, 0.06)),
	f("lineHeight", num(0.8, 3, 1.2)),
	f("letterSpacing", num(-0.1, 0.5, 0)),
	f("align", enumNode{vals: []string{"left", "center", "right"}, def: "center"}),
	f("vAlign", enumNode{vals: []string{"top", "middle", "bottom"}, def: "middle"}),
	f("wrap", enumNode{vals: []string{"box", "none"}, def: "box"}),
	f("fill", obj(f("color", colorNode{def: "#ffffff"}), f("alpha", num(0, 1, 1)))),
	f("outline", nullNode{obj(f("color", colorNode{def: "#000000"}), f("alpha", num(0, 1, 1)), f("width", num(0, 0.02, 0.004)))}),
	f("shadow", nullNode{obj(
		f("color", colorNode{def: "#000000"}), f("alpha", num(0, 1, 0.6)),
		f("dx", num(-0.1, 0.1, 0.004)), f("dy", num(-0.1, 0.1, 0.004)), f("blur", num(0, 0.02, 0.004)),
	)}),
	f("background", nullNode{obj(
		f("color", colorNode{def: "#000000"}), f("alpha", num(0, 1, 0.6)),
		f("padding", num(0, 0.2, 0.02)), f("radius", num(0, 0.5, 0.2)),
		f("mode", enumNode{vals: []string{"block", "line"}, def: "block"}),
	)}),
	f("uppercase", boolNode{}),
).withPost(func(m map[string]any, _ string, _ *ctx) *ValidationError {
	// No synthetic bold: a family without a 700 file is drawn at 400.
	if w, _ := m["weight"].(float64); w == 700 {
		if bold, _ := textFamily(m["family"].(string)); !bold {
			m["weight"] = 400.0
		}
	}
	return nil
})

// textNode: <= textMaxChars UTF-16 units and <= textMaxLines lines.
type textNode struct{}

func (textNode) clean(v any, present bool, path string, c *ctx) (any, bool, *ValidationError) {
	out, _, err := strNode{max: textMaxChars}.clean(v, present, path, c)
	if err != nil {
		return nil, false, err
	}
	if strings.Count(out.(string), "\n")+1 > textMaxLines {
		return nil, false, fail(CodeInvalidDoc, path, "more than %d lines", textMaxLines)
	}
	return out, false, nil
}

// familyNode: a catalogue family; anything else clamps to the default.
type familyNode struct{}

func (familyNode) clean(v any, present bool, path string, c *ctx) (any, bool, *ValidationError) {
	out, _, err := strNode{max: maxNameLen, def: TextDefaultFamily}.clean(v, present, path, c)
	if err != nil {
		return nil, false, err
	}
	if _, ok := textFamily(out.(string)); !ok {
		return TextDefaultFamily, false, nil
	}
	return out, false, nil
}

// weightNode: any number becomes 400 or 700 (>= 550 is bold).
type weightNode struct{}

func (weightNode) clean(v any, present bool, path string, _ *ctx) (any, bool, *ValidationError) {
	if !present {
		return 400.0, false, nil
	}
	n, ok := v.(float64)
	if !ok {
		return nil, false, typeErr(path, "number")
	}
	if n >= 550 {
		return 700.0, false, nil
	}
	return 400.0, false, nil
}

// ---- ShapedText (design §6.2) ----

var (
	glyphKeyRe   = regexp.MustCompile(`^[0-9]{1,2}:[0-9]{1,6}$`)
	shapedKeyRe  = regexp.MustCompile(`^[0-9a-f]{16}$`)
	sha256Re     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	pathNumberRe = regexp.MustCompile(`^-?[0-9]{1,6}(\.[0-9]{1,2})?$`)
)

var pathArity = map[byte]int{'M': 2, 'L': 2, 'Q': 4, 'C': 6, 'Z': 0}

// ValidGlyphPath reports whether d follows the stored outline grammar:
// commands [MLQCZ] with exactly 2/2/4/6/0 numbers, numbers -?d{1,6}(.d{1,2})?,
// separated by ',' or ' ' (photoTypes.ts validGlyphPath).
func ValidGlyphPath(d string) bool {
	_, ok := parseGlyphPath(d)
	return ok
}

// glyphCmd is one parsed outline command.
type glyphCmd struct {
	op byte
	v  []float64
}

func parseGlyphPath(d string) ([]glyphCmd, bool) {
	if len(d) > shapedMaxBytes {
		return nil, false
	}
	var out []glyphCmd
	i := 0
	for i < len(d) {
		op := d[i]
		n, ok := pathArity[op]
		if !ok {
			return nil, false
		}
		i++
		j := i
		for j < len(d) {
			if _, isOp := pathArity[d[j]]; isOp {
				break
			}
			j++
		}
		body := d[i:j]
		var nums []string
		if body != "" {
			nums = strings.FieldsFunc(body, func(r rune) bool { return r == ',' || r == ' ' })
			// FieldsFunc drops empty fields; the grammar does not allow them.
			if strings.Count(body, ",")+strings.Count(body, " ")+1 != len(nums) {
				return nil, false
			}
		}
		if len(nums) != n {
			return nil, false
		}
		vals := make([]float64, n)
		for k, s := range nums {
			if !pathNumberRe.MatchString(s) {
				return nil, false
			}
			vals[k], _ = strconv.ParseFloat(s, 64)
		}
		out = append(out, glyphCmd{op: op, v: vals})
		i = j
	}
	return out, true
}

type intRange struct{ min, max float64 }

// intRange: a required integer in [min, max] (refused, not clamped: shaped
// data is generated, never hand-edited).
func (n intRange) clean(v any, present bool, path string, _ *ctx) (any, bool, *ValidationError) {
	if !present {
		return nil, false, fail(CodeInvalidDoc, path, "required")
	}
	x, ok := v.(float64)
	if !ok || x != float64(int64(x)) || x < n.min || x > n.max {
		return nil, false, fail(CodeInvalidDoc, path, "expected an integer %v..%v", n.min, n.max)
	}
	if x == 0 {
		x = 0
	}
	return x, false, nil
}

// finiteNum: a required number (parseJSON already refuses non-finite) with optional bounds.
type finiteNum struct {
	min, max       float64
	hasMin, hasMax bool
}

func (n finiteNum) clean(v any, present bool, path string, _ *ctx) (any, bool, *ValidationError) {
	if !present {
		return nil, false, fail(CodeInvalidDoc, path, "required")
	}
	x, ok := v.(float64)
	if !ok || (n.hasMin && x < n.min) || (n.hasMax && x > n.max) {
		return nil, false, fail(CodeInvalidDoc, path, "number out of range")
	}
	if x == 0 {
		x = 0
	}
	return x, false, nil
}

type patternStr struct {
	re   *regexp.Regexp
	max  int
	what string
}

func (n patternStr) clean(v any, present bool, path string, _ *ctx) (any, bool, *ValidationError) {
	if !present {
		return nil, false, fail(CodeInvalidDoc, path, "required")
	}
	s, ok := v.(string)
	if !ok || (n.re != nil && !n.re.MatchString(s)) || (n.max > 0 && utf16Len(s) > n.max) {
		return nil, false, fail(CodeInvalidDoc, path, "expected %s", n.what)
	}
	return s, false, nil
}

type weight400700 struct{}

func (weight400700) clean(v any, present bool, path string, _ *ctx) (any, bool, *ValidationError) {
	x, ok := v.(float64)
	if !present || !ok || (x != 400 && x != 700) {
		return nil, false, fail(CodeInvalidDoc, path, "weight must be 400 or 700")
	}
	return x, false, nil
}

// tupleNode: a fixed-length array of required items.
type tupleNode []node

func (t tupleNode) clean(v any, present bool, path string, c *ctx) (any, bool, *ValidationError) {
	in, ok := v.([]any)
	if !present || !ok || len(in) != len(t) {
		return nil, false, fail(CodeInvalidDoc, path, "expected an array of %d", len(t))
	}
	out := make([]any, len(t))
	for i, n := range t {
		o, _, err := n.clean(in[i], true, path+"/"+itoa(i), c)
		if err != nil {
			return nil, false, err
		}
		out[i] = o
	}
	return out, false, nil
}

// reqArr: a required array (min..max items).
type reqArr struct {
	item     node
	min, max int
}

func (n reqArr) clean(v any, present bool, path string, c *ctx) (any, bool, *ValidationError) {
	if !present {
		return nil, false, fail(CodeInvalidDoc, path, "required")
	}
	in, ok := v.([]any)
	if !ok || len(in) < n.min || len(in) > n.max {
		return nil, false, fail(CodeInvalidDoc, path, "expected %d..%d items", n.min, n.max)
	}
	return arrNode{item: n.item, max: n.max}.clean(v, true, path, c)
}

// reqObj: a required object.
type reqObj struct{ in objNode }

func (n reqObj) clean(v any, present bool, path string, c *ctx) (any, bool, *ValidationError) {
	if !present {
		return nil, false, fail(CodeInvalidDoc, path, "required")
	}
	return n.in.clean(v, true, path, c)
}

// glyphMap: {"<fontIdx>:<gid>": path}.
type glyphMap struct{}

func (glyphMap) clean(v any, present bool, path string, _ *ctx) (any, bool, *ValidationError) {
	if !present {
		return nil, false, fail(CodeInvalidDoc, path, "required")
	}
	in, ok := v.(map[string]any)
	if !ok {
		return nil, false, typeErr(path, "object")
	}
	if len(in) > shapedMaxGlyphs {
		return nil, false, fail(CodeInvalidDoc, path, "more than %d glyphs", shapedMaxGlyphs)
	}
	out := make(map[string]any, len(in))
	for k, d := range in {
		if !glyphKeyRe.MatchString(k) {
			return nil, false, fail(CodeInvalidDoc, path+"/"+k, "glyph key must be <font>:<glyph>")
		}
		s, isStr := d.(string)
		if !isStr || !ValidGlyphPath(s) {
			return nil, false, fail(CodeInvalidDoc, path+"/"+k, "bad glyph path")
		}
		out[k] = s
	}
	return out, false, nil
}

var shapedSpec = obj(
	f("v", fixedOne{}),
	f("key", patternStr{re: shapedKeyRe, what: "a 16-hex key"}),
	f("fonts", reqArr{item: obj(
		f("family", patternStr{max: maxNameLen, what: "a family name"}),
		f("weight", weight400700{}),
		f("sha256", patternStr{re: sha256Re, what: "a sha256"}),
		f("upem", intRange{16, 16384}),
	), min: 1, max: shapedMaxFonts}),
	f("anchor", reqObj{obj(f("x", intRange{-1, 1}), f("y", intRange{-1, 1}))}),
	f("glyphs", glyphMap{}),
	f("runs", reqArr{item: obj(
		f("font", intRange{0, shapedMaxFonts - 1}),
		f("size", finiteNum{min: 0, max: 1, hasMin: true, hasMax: true}),
		f("x0", finiteNum{}),
		f("y0", finiteNum{}),
		f("items", reqArr{item: tupleNode{patternStr{re: glyphKeyRe, what: "a glyph key"}, finiteNum{}, finiteNum{}}, max: shapedMaxItems}),
	), max: shapedMaxRuns}),
	f("bg", arrNode{item: tupleNode{finiteNum{}, finiteNum{}, finiteNum{}, finiteNum{}, finiteNum{}}, max: shapedMaxBG}),
	f("bounds", reqObj{obj(f("w", finiteNum{min: 0, hasMin: true}), f("h", finiteNum{min: 0, hasMin: true}))}),
).withPost(checkShaped)

// fixedOne: the shaping format version, exactly 1.
type fixedOne struct{}

func (fixedOne) clean(v any, present bool, path string, _ *ctx) (any, bool, *ValidationError) {
	if x, ok := v.(float64); !present || !ok || x != 1 {
		return nil, false, fail(CodeInvalidDoc, path, "unsupported shaped version")
	}
	return 1.0, false, nil
}

type shapedNode struct{}

func (shapedNode) clean(v any, present bool, path string, c *ctx) (any, bool, *ValidationError) {
	return shapedSpec.clean(v, present, path, c)
}

// checkShaped: the cross-field rules of shapedTextSchema's superRefine.
func checkShaped(m map[string]any, path string, _ *ctx) *ValidationError {
	fonts := len(m["fonts"].([]any))
	glyphs := m["glyphs"].(map[string]any)
	items := 0
	for i, r := range m["runs"].([]any) {
		run := r.(map[string]any)
		if int(run["font"].(float64)) >= fonts {
			return fail(CodeInvalidDoc, path+"/runs/"+itoa(i)+"/font", "run font out of range")
		}
		its := run["items"].([]any)
		items += len(its)
		for j, it := range its {
			k := it.([]any)[0].(string)
			if _, ok := glyphs[k]; !ok {
				return fail(CodeInvalidDoc, path+"/runs/"+itoa(i)+"/items/"+itoa(j), "glyph %s has no outline", k)
			}
		}
	}
	if items > shapedMaxItems {
		return fail(CodeInvalidDoc, path+"/runs", "more than %d placed glyphs", shapedMaxItems)
	}
	for k := range glyphs {
		fi, _ := strconv.Atoi(k[:strings.IndexByte(k, ':')])
		if fi >= fonts {
			return fail(CodeInvalidDoc, path+"/glyphs/"+k, "glyph %s font out of range", k)
		}
	}
	// JSON.stringify length of the cleaned block (UTF-16 units; the canonical
	// emitter writes the same characters as JSON.stringify, only key order differs).
	if utf16Len(string(emit(m))) > shapedMaxBytes {
		return fail(CodeInvalidDoc, path, "shaped text too large")
	}
	return nil
}

// checkContentCount: at most lim.MaxContentLayers content layers per doc.
func checkContentCount(layers []any, path string, c *ctx) *ValidationError {
	n := 0
	for _, l := range layers {
		if m, ok := l.(map[string]any); ok {
			if _, isContent := m["kind"]; isContent {
				n++
			}
		}
	}
	if n > c.lim.MaxContentLayers {
		return fail(CodeTooManyContentLayers, path, "more than %d content layers", c.lim.MaxContentLayers)
	}
	return nil
}

// ContentLayerCount counts the content layers of a canonical doc (the handler's
// per-plan check). Malformed input counts 0.
func ContentLayerCount(doc []byte) int {
	var m struct {
		Layers []map[string]json.RawMessage `json:"layers"`
	}
	if json.Unmarshal(doc, &m) != nil {
		return 0
	}
	n := 0
	for _, l := range m.Layers {
		if _, ok := l["kind"]; ok {
			n++
		}
	}
	return n
}
