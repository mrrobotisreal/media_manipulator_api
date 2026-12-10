package services

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The MM220 fixtures live beside the handler tests (≤ 2 KB each, made with
// ImageMagick 7.1.2 from a 64×48 red picture with a blue and a green
// rectangle; layers: the red background and the blue rectangle).
func psdFixture(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join("..", "handlers", "testdata", name)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return p
}

func TestReadPSDHeaderFixtures(t *testing.T) {
	for _, c := range []struct {
		file    string
		version int
	}{
		{"psd-rgb8-two-layers.psd", 1},
		{"psb-rgb8-two-layers.psb", 2},
	} {
		hdr, err := ReadPSDHeaderFile(psdFixture(t, c.file))
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		if hdr.Version != c.version || hdr.Width != 64 || hdr.Height != 48 || hdr.Depth != 8 || hdr.ColorMode != "rgb" || hdr.PSDBitsProp() != "8" {
			t.Errorf("%s: header %+v", c.file, hdr)
		}
	}
	if hdr, err := ReadPSDHeaderFile(psdFixture(t, "psd-transparent-composite.psd")); err != nil || hdr.ColorMode != "gray" {
		t.Errorf("transparent fixture: %+v %v", hdr, err)
	}
}

func TestReadPSDHeaderRefusesOtherBytes(t *testing.T) {
	for _, b := range [][]byte{
		nil,
		[]byte("\xff\xd8\xff\xe0JFIF-not-a-psd-at-all-but-long"),
		append([]byte("8BPS\x00\x03"), make([]byte, 20)...), // version 3
		[]byte("8BPS\x00\x01"),                              // truncated
	} {
		if _, err := ReadPSDHeader(bytes.NewReader(b)); !errors.Is(err, ErrNotPSD) {
			t.Errorf("%q: err = %v", b, err)
		}
	}
	// Unknown colour modes and depths are reported, not refused.
	h := append([]byte("8BPS\x00\x01"), make([]byte, 20)...)
	h[13], h[17], h[21], h[23], h[25] = 3, 10, 10, 12, 42
	hdr, err := ReadPSDHeader(bytes.NewReader(h))
	if err != nil || hdr.ColorMode != "other" || hdr.PSDBitsProp() != "" || hdr.Width != 10 {
		t.Errorf("odd header = %+v %v", hdr, err)
	}
}

func TestPSDMergedDataReadsVersionInfo(t *testing.T) {
	for _, c := range []struct {
		file          string
		known, merged bool
	}{
		{"psd-rgb8-two-layers.psd", false, false}, // ImageMagick writes no Version Info
		{"psd-no-merged-data.psd", true, false},   // Photoshop with Maximize Compatibility off
	} {
		f, err := os.Open(psdFixture(t, c.file))
		if err != nil {
			t.Fatal(err)
		}
		known, merged, err := PSDMergedData(f)
		_ = f.Close()
		if err != nil || known != c.known || merged != c.merged {
			t.Errorf("%s: known=%v merged=%v err=%v", c.file, known, merged, err)
		}
	}
}

func TestPhotoPSDCheck(t *testing.T) {
	ctx := context.Background()
	opaque := func(context.Context, string) (string, error) { return "1", nil }
	clear := func(context.Context, string) (string, error) { return "0", nil }
	broken := func(context.Context, string) (string, error) { return "", errors.New("no frame") }
	var nc *PhotoPSDNoCompositeError
	if err := PhotoPSDCheck(ctx, psdFixture(t, "psd-rgb8-two-layers.psd"), opaque); err != nil {
		t.Errorf("opaque composite: %v", err)
	}
	if err := PhotoPSDCheck(ctx, psdFixture(t, "psd-rgb8-two-layers.psd"), clear); !errors.As(err, &nc) {
		t.Errorf("transparent composite: %v", err)
	}
	if err := PhotoPSDCheck(ctx, psdFixture(t, "psd-rgb8-two-layers.psd"), broken); !errors.As(err, &nc) {
		t.Errorf("missing frame [0]: %v", err)
	}
	// Version Info says no merged data: refused without asking ImageMagick.
	called := false
	err := PhotoPSDCheck(ctx, psdFixture(t, "psd-no-merged-data.psd"), func(context.Context, string) (string, error) { called = true; return "1", nil })
	if !errors.As(err, &nc) || called {
		t.Errorf("no merged data: %v (ImageMagick asked: %v)", err, called)
	}
}

// IM6 (the server) and IM7 (this MacBook) print the same columns; some IM6
// builds leave the module column out.
func TestParsePSDFormatList(t *testing.T) {
	im7 := `   Format  Module    Mode  Description
-------------------------------------------------------------------------------
      PPM* PNM       rw+   Portable pixmap format (color)
      PSB* PSD       rw+   Adobe Large Document Format
      PSD* PSD       rw+   Adobe Photoshop bitmap
      QOI* QOI       rw-   Quite OK image format
`
	im6 := `   Format  Mode  Description
-------------------------------------------------------------------------------
      PSB* rw+   Adobe Large Document Format
      PSD* rw+   Adobe Photoshop bitmap
`
	im6Module := "      PSD* PSD       rw+   Adobe Photoshop bitmap\n"
	writeOnly := "      PSD* PSD       -w+   Adobe Photoshop bitmap\n      PSB* PSD       -w+   Adobe Large Document Format\n"
	noPSD := "      PNG* PNG       rw-   Portable Network Graphics\n      PSDX  X  rw- not it\n"
	for _, c := range []struct {
		name     string
		out      string
		psd, psb bool
		line     string
	}{
		{"im7", im7, true, true, "PSD* PSD       rw+   Adobe Photoshop bitmap"},
		{"im6 no module", im6, true, true, "PSD* rw+   Adobe Photoshop bitmap"},
		{"im6 module, no psb", im6Module, true, false, "PSD* PSD       rw+   Adobe Photoshop bitmap"},
		{"write only", writeOnly, false, false, "PSD* PSD       -w+   Adobe Photoshop bitmap"},
		{"no psd", noPSD, false, false, ""},
		{"empty", "", false, false, ""},
	} {
		s := ParsePSDFormatList(c.out)
		if s.PSD != c.psd || s.PSB != c.psb || s.Line != c.line || s.Readable() != c.psd {
			t.Errorf("%s: %+v", c.name, s)
		}
	}
}

func TestCheckPSDSupportUsesTheRunnerOnce(t *testing.T) {
	calls := 0
	s, err := CheckPSDSupport(context.Background(), func(context.Context) (string, error) {
		calls++
		return "      PSD* PSD       rw+   Adobe Photoshop bitmap\n", nil
	})
	if err != nil || !s.Readable() || calls != 1 {
		t.Fatalf("%+v %v calls=%d", s, err, calls)
	}
	s, err = CheckPSDSupport(context.Background(), func(context.Context) (string, error) { return "", errors.New("convert: not found") })
	if err == nil || s.Readable() {
		t.Fatalf("a failing runner must report no reader: %+v %v", s, err)
	}
}

func TestPhotoIngestRefusesPSDWithoutComposite(t *testing.T) {
	dir := t.TempDir()
	var calls [][]string
	p := fakeIngest(64, 48, false, &calls)
	p.psdAlpha = func(context.Context, string) (string, error) { return "0", nil }
	src := filepath.Join(dir, "original.psd")
	b, _ := os.ReadFile(psdFixture(t, "psd-rgb8-two-layers.psd"))
	_ = os.WriteFile(src, b, 0o644)
	_, err := p.Ingest(context.Background(), dir, src, 120)
	var nc *PhotoPSDNoCompositeError
	if !errors.As(err, &nc) || len(calls) != 0 {
		t.Fatalf("err = %v, magick calls = %d", err, len(calls))
	}
	// A JPG never runs the PSD check.
	p.psdAlpha = func(context.Context, string) (string, error) { t.Fatal("PSD check on a JPG"); return "", nil }
	if _, err := p.Ingest(context.Background(), dir, filepath.Join(dir, "original.jpg"), 120); err != nil {
		t.Fatal(err)
	}
}

// --- against the real ImageMagick (skips without one that reads PSD) -------

func needPSDImageMagick(t *testing.T) {
	t.Helper()
	name, args := resolveImageMagickConvertCommand("convert", []string{"-list", "format"})
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Skipf("ImageMagick not available: %v", err)
	}
	if !ParsePSDFormatList(string(out)).Readable() {
		t.Skip("ImageMagick here has no PSD reader")
	}
}

// The real ingest reads each fixture's stored composite: the right size, an
// opaque JPG proxy whose pixels are the composite's (blue rectangle, green
// square), not a layer's.
func TestPhotoIngestPSDAndPSBFixturesWithImageMagick(t *testing.T) {
	needPSDImageMagick(t)
	for _, name := range []string{"psd-rgb8-two-layers.psd", "psb-rgb8-two-layers.psb"} {
		dir := t.TempDir()
		ext := filepath.Ext(name)
		src := filepath.Join(dir, "original"+ext)
		b, err := os.ReadFile(psdFixture(t, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src, b, 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := NewPhotoIngest(0).Ingest(context.Background(), dir, src, 120)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Width != 64 || res.Height != 48 || res.HasAlpha || res.Ext != "jpg" {
			t.Fatalf("%s: %+v", name, res)
		}
		proxy := filepath.Join(dir, "proxy.jpg")
		if st, err := os.Stat(proxy); err != nil || st.Size() == 0 {
			t.Fatalf("%s: proxy %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "thumb.jpg")); err != nil {
			t.Fatalf("%s: thumb %v", name, err)
		}
		w, h, err := probePhotoSize(context.Background(), proxy)
		if err != nil || w != 64 || h != 48 {
			t.Fatalf("%s: proxy is %dx%d (%v)", name, w, h, err)
		}
		// Composite pixels: green square at (55,40), blue rectangle at (20,15),
		// red background at (2,2). JPEG is lossy, so compare loosely.
		for _, px := range []struct {
			x, y int
			want string
		}{{55, 40, "green"}, {20, 15, "blue"}, {2, 2, "red"}} {
			if got := dominant(t, proxy, px.x, px.y); got != px.want {
				t.Errorf("%s: pixel (%d,%d) is %s, want %s (the composite, not a layer)", name, px.x, px.y, got, px.want)
			}
		}
	}
}

func TestPhotoPSDCheckTransparentCompositeWithImageMagick(t *testing.T) {
	needPSDImageMagick(t)
	var nc *PhotoPSDNoCompositeError
	if err := PhotoPSDCheck(context.Background(), psdFixture(t, "psd-transparent-composite.psd"), nil); !errors.As(err, &nc) {
		t.Fatalf("transparent composite: %v", err)
	}
	if err := PhotoPSDCheck(context.Background(), psdFixture(t, "psd-rgb8-two-layers.psd"), nil); err != nil {
		t.Fatalf("opaque composite: %v", err)
	}
	if err := PhotoPSDCheck(context.Background(), psdFixture(t, "psb-rgb8-two-layers.psb"), nil); err != nil {
		t.Fatalf("PSB composite: %v", err)
	}
}

// The decode args stay `in[0]` for Photoshop files (decision 2: no coder
// prefix needed; the PSD coder reads PSB by its version-2 header).
func TestPhotoDecodeArgsReadFrameZeroOfPSD(t *testing.T) {
	for _, in := range []string{"/p/original.psd", "/p/original.psb"} {
		args := photoDecodeArgs(in, "/p/base.png", false)
		if !hasArg(args, in+"[0]") {
			t.Errorf("%s: %v", in, args)
		}
		if a := buildImageProxyArgs(in, "/p/proxy.jpg", false); !hasArg(a, in+"[0]") {
			t.Errorf("%s proxy: %v", in, a)
		}
	}
}

func hasArg(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// dominant names the strongest channel of one pixel ("red", "green", "blue").
func dominant(t *testing.T, path string, x, y int) string {
	t.Helper()
	bin := magickBinary()
	out, err := exec.Command(bin, path, "-format", "%[fx:int(255*p{"+strconv.Itoa(x)+","+strconv.Itoa(y)+"}.r)] %[fx:int(255*p{"+strconv.Itoa(x)+","+strconv.Itoa(y)+"}.g)] %[fx:int(255*p{"+strconv.Itoa(x)+","+strconv.Itoa(y)+"}.b)]", "info:").Output()
	if err != nil {
		t.Fatalf("read pixel: %v", err)
	}
	f := strings.Fields(string(out))
	if len(f) != 3 {
		t.Fatalf("pixel output %q", out)
	}
	r, _ := strconv.Atoi(f[0])
	g, _ := strconv.Atoi(f[1])
	b, _ := strconv.Atoi(f[2])
	switch {
	case r > g && r > b:
		return "red"
	case g > r && g > b:
		return "green"
	default:
		return "blue"
	}
}
