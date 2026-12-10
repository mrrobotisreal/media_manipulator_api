package photo

// MM221 conformance check (design docs/design/APERTURE_CONTENT_LAYERS.md
// §6.5 item 2, Q4 "every save"). The browser shapes text once with harfbuzzjs
// and stores each glyph's outline in the doc (`shaped.glyphs`); the server
// never shapes. This check proves every stored outline IS the outline of that
// glyph in the font file the server ships: it reads the glyph from the TTF with
// golang.org/x/image/font/sfnt and compares command by command (same sequence,
// coordinates within 1 font unit; harfbuzz writes implied on-curve midpoints
// as halves, sfnt truncates them in its 26.6 maths). A stale or forged shaped
// block can then at worst place real glyphs of our fonts in another order.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

// OutlineTolerance is the largest coordinate difference (font units) the check accepts.
const OutlineTolerance = 1.0

// OutlineFont is one font file the check may read: the catalogue family and
// weight it serves and its path on disk.
type OutlineFont struct {
	Family string
	Weight int // 400 | 700
	Path   string
}

// OutlineChecker verifies stored glyph outlines against the server's font
// files. Safe for concurrent use. The files are hashed on first use (they are
// read once; 11 MB for the caption catalogue) and parsed lazily per font.
type OutlineChecker struct {
	files []OutlineFont

	once  sync.Once
	err   error
	bySHA map[string]*outlineFont

	mu       sync.Mutex
	verified map[string]struct{} // "<sha>:<gid>:<path>" already proven
}

type outlineFont struct {
	OutlineFont
	once sync.Once
	font *sfnt.Font
	err  error
}

// maxVerifiedCache bounds the proven-outline cache (cleared when full).
const maxVerifiedCache = 50000

// NewOutlineChecker returns a checker over files (nothing is read yet).
func NewOutlineChecker(files []OutlineFont) *OutlineChecker {
	return &OutlineChecker{files: files}
}

func (oc *OutlineChecker) index() error {
	oc.once.Do(func() {
		oc.bySHA = make(map[string]*outlineFont, len(oc.files))
		for _, f := range oc.files {
			b, err := os.ReadFile(f.Path)
			if err != nil {
				oc.err = fmt.Errorf("outline check: %w", err)
				return
			}
			sum := sha256.Sum256(b)
			oc.bySHA[hex.EncodeToString(sum[:])] = &outlineFont{OutlineFont: f}
		}
	})
	return oc.err
}

func (of *outlineFont) load() (*sfnt.Font, error) {
	of.once.Do(func() {
		b, err := os.ReadFile(of.Path)
		if err != nil {
			of.err = err
			return
		}
		of.font, of.err = sfnt.Parse(b)
	})
	return of.font, of.err
}

// Ready reports whether the font files could be read (an error means the
// check cannot run on this host; the caller decides whether to skip it).
func (oc *OutlineChecker) Ready() error { return oc.index() }

// CheckDoc verifies every text layer of a canonical doc (Sanitize output).
// Refusals are *ValidationError with CodeOutlineMismatch; a host problem (font
// files unreadable) is a plain error.
func (oc *OutlineChecker) CheckDoc(doc []byte) error {
	var d struct {
		Layers []struct {
			Kind   string          `json:"kind"`
			Shaped json.RawMessage `json:"shaped"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		return fail(CodeInvalidDoc, "", "document is not JSON")
	}
	for i, l := range d.Layers {
		if l.Kind != "text" || len(l.Shaped) == 0 || string(l.Shaped) == "null" {
			continue
		}
		if err := oc.CheckShaped(l.Shaped, "/layers/"+itoa(i)+"/shaped"); err != nil {
			return err
		}
	}
	return nil
}

// CheckShaped verifies one shaped block (JSON). path prefixes error paths.
func (oc *OutlineChecker) CheckShaped(raw []byte, path string) error {
	if err := oc.index(); err != nil {
		return err
	}
	var s struct {
		Fonts []struct {
			Family string  `json:"family"`
			Weight float64 `json:"weight"`
			SHA256 string  `json:"sha256"`
		} `json:"fonts"`
		Glyphs map[string]string `json:"glyphs"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return fail(CodeInvalidDoc, path, "shaped is not an object")
	}
	fonts := make([]*outlineFont, len(s.Fonts))
	for i, f := range s.Fonts {
		of := oc.bySHA[f.SHA256]
		if of == nil {
			return fail(CodeOutlineMismatch, path+"/fonts/"+itoa(i)+"/sha256", "not a font this server ships")
		}
		if of.Family != f.Family || float64(of.Weight) != f.Weight {
			return fail(CodeOutlineMismatch, path+"/fonts/"+itoa(i), "font file is %s %d, not %s %v", of.Family, of.Weight, f.Family, f.Weight)
		}
		fonts[i] = of
	}
	var buf sfnt.Buffer
	for key, d := range s.Glyphs {
		colon := strings.IndexByte(key, ':')
		if colon < 0 {
			return fail(CodeInvalidDoc, path+"/glyphs/"+key, "bad glyph key")
		}
		fi, err1 := strconv.Atoi(key[:colon])
		gid, err2 := strconv.Atoi(key[colon+1:])
		if err1 != nil || err2 != nil || fi < 0 || fi >= len(fonts) {
			return fail(CodeInvalidDoc, path+"/glyphs/"+key, "bad glyph key")
		}
		of := fonts[fi]
		cacheKey := s.Fonts[fi].SHA256 + ":" + key[colon+1:] + ":" + d
		if oc.isVerified(cacheKey) {
			continue
		}
		font, err := of.load()
		if err != nil {
			return fmt.Errorf("outline check: %s: %w", of.Path, err)
		}
		if gid >= font.NumGlyphs() {
			return fail(CodeOutlineMismatch, path+"/glyphs/"+key, "glyph %d is not in %s", gid, of.Family)
		}
		if msg := compareOutline(font, &buf, gid, d); msg != "" {
			return fail(CodeOutlineMismatch, path+"/glyphs/"+key, "outline differs from %s %d: %s", of.Family, of.Weight, msg)
		}
		oc.markVerified(cacheKey)
	}
	return nil
}

func (oc *OutlineChecker) isVerified(k string) bool {
	oc.mu.Lock()
	defer oc.mu.Unlock()
	_, ok := oc.verified[k]
	return ok
}

func (oc *OutlineChecker) markVerified(k string) {
	oc.mu.Lock()
	defer oc.mu.Unlock()
	if oc.verified == nil || len(oc.verified) >= maxVerifiedCache {
		oc.verified = make(map[string]struct{}, 1024)
	}
	oc.verified[k] = struct{}{}
}

// outlineSeg is one drawing command in font units, y up: the control points
// then the end point.
type outlineSeg struct {
	op  byte // L Q C
	pts []float64
}

// contour is one closed contour: its start point and the segments that walk
// it back to the start.
type contour struct {
	x, y float64
	segs []outlineSeg
}

// fontOutline reads glyph gid as contours in font units (y up).
func fontOutline(font *sfnt.Font, buf *sfnt.Buffer, gid int) ([]contour, error) {
	upem := font.UnitsPerEm()
	segs, err := font.LoadGlyph(buf, sfnt.GlyphIndex(gid), fixed.I(int(upem)), nil)
	if err != nil {
		return nil, err
	}
	b := contourBuilder{}
	for _, sg := range segs {
		n := map[sfnt.SegmentOp]int{sfnt.SegmentOpMoveTo: 1, sfnt.SegmentOpLineTo: 1, sfnt.SegmentOpQuadTo: 2, sfnt.SegmentOpCubeTo: 3}[sg.Op]
		pts := make([]float64, 0, 2*n)
		for i := 0; i < n; i++ {
			pts = append(pts, float64(sg.Args[i].X)/64, -float64(sg.Args[i].Y)/64)
		}
		b.add("MLQC"[sg.Op], pts)
	}
	return b.done(), nil
}

// storedOutline parses a stored path into contours.
func storedOutline(d string) ([]contour, bool) {
	cmds, ok := parseGlyphPath(d)
	if !ok {
		return nil, false
	}
	b := contourBuilder{}
	for _, c := range cmds {
		if c.op != 'Z' {
			b.add(c.op, c.v)
		}
	}
	return b.done(), true
}

// contourBuilder splits a command list at every M, closes each contour with a
// line back to its start when it does not end there, and drops lines to the
// point the pen is already at (harfbuzz omits a closing line that sfnt writes;
// a zero-length line draws nothing).
type contourBuilder struct {
	out    []contour
	cur    *contour
	cx, cy float64
}

func (b *contourBuilder) add(op byte, pts []float64) {
	if op == 'M' {
		b.close()
		b.out = append(b.out, contour{x: pts[0], y: pts[1]})
		b.cur = &b.out[len(b.out)-1]
		b.cx, b.cy = pts[0], pts[1]
		return
	}
	if b.cur == nil {
		b.out = append(b.out, contour{x: b.cx, y: b.cy})
		b.cur = &b.out[len(b.out)-1]
	}
	n := len(pts)
	if op == 'L' && near(pts[0], b.cx) && near(pts[1], b.cy) {
		return
	}
	b.cur.segs = append(b.cur.segs, outlineSeg{op, pts})
	b.cx, b.cy = pts[n-2], pts[n-1]
}

func (b *contourBuilder) close() {
	if b.cur != nil && !(near(b.cx, b.cur.x) && near(b.cy, b.cur.y)) {
		b.cur.segs = append(b.cur.segs, outlineSeg{'L', []float64{b.cur.x, b.cur.y}})
	}
	b.cur = nil
}

func (b *contourBuilder) done() []contour {
	b.close()
	out := b.out[:0]
	for _, c := range b.out {
		if len(c.segs) > 0 {
			out = append(out, c)
		}
	}
	return out
}

func near(a, b float64) bool { return math.Abs(a-b) <= OutlineTolerance }

func segsEqual(a, b outlineSeg) bool {
	if a.op != b.op || len(a.pts) != len(b.pts) {
		return false
	}
	for k := range a.pts {
		if !near(a.pts[k], b.pts[k]) {
			return false
		}
	}
	return true
}

// contoursEqual compares two closed contours as cycles: harfbuzz starts a
// TrueType contour at an on-curve point, sfnt at the implied midpoint of its
// first two off-curve points, so the same contour may be written from a
// different starting segment.
func contoursEqual(got, want contour) bool {
	n := len(got.segs)
	if n != len(want.segs) {
		return false
	}
	for r := 0; r < n; r++ {
		ok := true
		for i := 0; i < n && ok; i++ {
			ok = segsEqual(got.segs[i], want.segs[(i+r)%n])
		}
		if ok {
			return true
		}
	}
	return false
}

// compareOutline returns "" when stored d matches glyph gid, else a reason.
func compareOutline(font *sfnt.Font, buf *sfnt.Buffer, gid int, d string) string {
	want, err := fontOutline(font, buf, gid)
	if err != nil {
		return "the font's glyph cannot be read: " + err.Error()
	}
	got, ok := storedOutline(d)
	if !ok {
		return "bad path"
	}
	if len(got) != len(want) {
		return fmt.Sprintf("%d contours, the font has %d", len(got), len(want))
	}
	for i := range got {
		if !contoursEqual(got[i], want[i]) {
			return fmt.Sprintf("contour %d differs", i)
		}
	}
	return ""
}
