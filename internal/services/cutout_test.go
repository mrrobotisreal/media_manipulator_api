package services

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// writeCutoutFixture writes the RGBA PNG rembg would: the left half fully
// transparent (the removed background), the right half opaque red (the subject).
func writeCutoutFixture(t *testing.T, path string) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 32, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 32; x++ {
			if x >= 16 {
				img.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
			}
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

// needImageMagick skips when neither `magick` (IM7) nor `convert` (IM6, the
// server's) can encode WebP and JPEG on this machine.
func needImageMagick(t *testing.T) {
	t.Helper()
	name, args := resolveImageMagickConvertCommand("convert", []string{"-list", "format"})
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Skipf("ImageMagick not available: %v", err)
	}
	list := string(out)
	if !strings.Contains(list, "WEBP") || !strings.Contains(list, "JPEG") {
		t.Skip("ImageMagick here has no WebP or JPEG coder")
	}
}

// imPixel reads one pixel of an image through ImageMagick as "r,g,b,a" in 0..255.
func imPixel(t *testing.T, path string, x, y int) [4]int {
	t.Helper()
	format := "%[fx:int(255*p{" + strconv.Itoa(x) + "," + strconv.Itoa(y) + "}.r+0.5)],%[fx:int(255*p{" + strconv.Itoa(x) + "," + strconv.Itoa(y) + "}.g+0.5)],%[fx:int(255*p{" + strconv.Itoa(x) + "," + strconv.Itoa(y) + "}.b+0.5)],%[fx:int(255*p{" + strconv.Itoa(x) + "," + strconv.Itoa(y) + "}.a+0.5)]"
	name, args := resolveImageMagickConvertCommand("convert", []string{path, "-format", format, "info:"})
	// stdout only: IM7's `magick convert` prints a deprecation note on stderr.
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		t.Fatalf("read pixel of %s: %v %s", path, err, out)
	}
	parts := strings.Split(strings.TrimSpace(string(out)), ",")
	if len(parts) != 4 {
		t.Fatalf("unexpected pixel output %q", out)
	}
	var px [4]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil {
			t.Fatalf("pixel channel %q: %v", p, err)
		}
		px[i] = v
	}
	return px
}

// magicOf names the container by its first bytes.
func magicOf(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case len(b) > 8 && string(b[1:4]) == "PNG":
		return "png"
	case len(b) > 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "webp"
	case len(b) > 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return "jpg"
	}
	return "unknown"
}

// newCutoutConverter is a Converter whose rembg call is faked: the fake writes
// the fixture cutout to the path it was asked for, so everything after rembg
// (the real ImageMagick step) runs for real.
func newCutoutConverter(t *testing.T) (*Converter, *[]string) {
	t.Helper()
	cfg := &config.Config{TempDir: t.TempDir(), RembgBin: "rembg", RembgEnvScript: "/env.sh", RembgModelDir: "/models"}
	ai := NewAIService(cfg)
	ai.acquire = (&aiGPURecorder{}).acquire
	var rembgOutputs []string
	ai.run = func(_ context.Context, label string, _ []string, _ string, args ...string) error {
		if label != "rembg" {
			t.Fatalf("unexpected subprocess %s", label)
		}
		script := args[len(args)-1]
		out := script[strings.LastIndex(script, " ")+1:]
		out = strings.Trim(out, "'")
		rembgOutputs = append(rembgOutputs, out)
		writeCutoutFixture(t, out)
		return nil
	}
	return &Converter{cfg: cfg, ai: ai}, &rembgOutputs
}

func cutoutJob(format string, fill string) *models.ConversionJob {
	ai := map[string]interface{}{"enabled": true, "operation": "remove_background"}
	if fill != "" {
		ai["backgroundFill"] = fill
	}
	opts := map[string]interface{}{"quality": 85, "ai": ai}
	if format != "" {
		opts["format"] = format
	}
	return &models.ConversionJob{ID: "job-mm218", Options: opts, OriginalFile: models.OriginalFileInfo{Name: "shoe.jpg", Type: "image/jpeg"}}
}

func runCutout(t *testing.T, format, fill, outName string) (string, []string) {
	t.Helper()
	c, rembgOutputs := newCutoutConverter(t)
	in := filepath.Join(t.TempDir(), "shoe.jpg")
	if err := os.WriteFile(in, []byte("not read: rembg is faked"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), outName)
	if err := c.convertImage(cutoutJob(format, fill), in, out); err != nil {
		t.Fatalf("convertImage(%q, %q): %v", format, fill, err)
	}
	return out, *rembgOutputs
}

// MM218: a WebP cutout is a real WebP that keeps the alpha channel: the
// removed background is still fully transparent and the subject opaque.
func TestRemoveBackground_WebPKeepsTransparency(t *testing.T) {
	needImageMagick(t)
	out, rembg := runCutout(t, "webp", "", "converted.webp")
	if got := magicOf(t, out); got != "webp" {
		t.Fatalf("want a WebP file, got %s", got)
	}
	if bg := imPixel(t, out, 2, 8); bg[3] != 0 {
		t.Fatalf("background pixel must stay transparent in WebP, got alpha %d", bg[3])
	}
	if fg := imPixel(t, out, 24, 8); fg[3] != 255 || fg[0] < 240 {
		t.Fatalf("subject pixel must stay opaque red, got %v", fg)
	}
	if len(rembg) != 1 || filepath.Ext(rembg[0]) != ".png" || rembg[0] == out {
		t.Fatalf("rembg must write its RGBA PNG to a temp path, got %v", rembg)
	}
	if _, err := os.Stat(filepath.Dir(rembg[0])); !os.IsNotExist(err) {
		t.Fatalf("the temp cutout directory must be removed, stat err %v", err)
	}
}

// MM218: a JPG cutout is flattened onto the colour the visitor picked: the
// formerly transparent pixels are white (the default) or black.
func TestRemoveBackground_JPGFlattensOntoTheChosenColour(t *testing.T) {
	needImageMagick(t)
	for _, tc := range []struct {
		fill string
		want int
	}{{"white", 255}, {"black", 0}, {"", 255}} {
		out, _ := runCutout(t, "jpg", tc.fill, "converted.jpg")
		if got := magicOf(t, out); got != "jpg" {
			t.Fatalf("fill %q: want a JPEG file, got %s", tc.fill, got)
		}
		bg := imPixel(t, out, 2, 8)
		for ch := 0; ch < 3; ch++ {
			if d := bg[ch] - tc.want; d < -6 || d > 6 {
				t.Fatalf("fill %q: background pixel %v, want every channel near %d", tc.fill, bg, tc.want)
			}
		}
		if fg := imPixel(t, out, 24, 8); fg[0] < 230 || fg[1] > 30 || fg[2] > 30 {
			t.Fatalf("fill %q: subject pixel must stay red, got %v", tc.fill, fg)
		}
	}
}

// MM218: with no format (Medi's card and older clients) or an explicit png
// (the mobile app), the job is the one rembg call writing the PNG straight to
// the output path, exactly as before, and ImageMagick never runs.
func TestRemoveBackground_NoFormatIsThePNGAsToday(t *testing.T) {
	for _, format := range []string{"", "png", "gif", "svg", "ico", "pdf"} {
		out, rembg := runCutout(t, format, "black", "converted.png")
		if len(rembg) != 1 || rembg[0] != out {
			t.Fatalf("format %q: rembg must write the output path directly, got %v (out %s)", format, rembg, out)
		}
		if got := magicOf(t, out); got != "png" {
			t.Fatalf("format %q: want PNG, got %s", format, got)
		}
	}
}

// MM218: only white and black are accepted fills; anything else is refused
// before the job runs.
func TestValidateAIImageOptions_BackgroundFill(t *testing.T) {
	for _, fill := range []string{"", "white", "black"} {
		if err := validateAIImageOptions(&models.AIImageOptions{Operation: "remove_background", BackgroundFill: fill}); err != nil {
			t.Fatalf("fill %q must be accepted: %v", fill, err)
		}
	}
	for _, fill := range []string{"red", "#ffffff", "WHITE", "transparent"} {
		if err := validateAIImageOptions(&models.AIImageOptions{Operation: "remove_background", BackgroundFill: fill}); err == nil {
			t.Fatalf("fill %q must be refused", fill)
		}
	}
}

func TestCutoutFormat(t *testing.T) {
	cases := map[string]string{
		"": "png", "png": "png", "PNG": "png", "webp": "webp", ".webp": "webp", "jpg": "jpg", "jpeg": "jpg", " JPG ": "jpg",
		"gif": "png", "avif": "png", "svg": "png", "nonsense": "png",
	}
	for in, want := range cases {
		if got := CutoutFormat(in); got != want {
			t.Errorf("CutoutFormat(%q) = %q, want %q", in, got, want)
		}
	}
}

// The argument lists are plain ImageMagick 6 `convert` flags (the server has
// no `magick`): WebP re-encodes at the form's quality and keeps alpha; JPG
// flattens onto the fill with -alpha remove before dropping the channel.
func TestCutoutEncodeArgs(t *testing.T) {
	lim := append([]string{}, imageMagickLimits...)
	want := map[string][]string{
		"webp|":      append(append([]string{}, lim...), "in.png", "-quality", "85", "out.webp"),
		"jpg|white":  append(append([]string{}, lim...), "in.png", "-background", "white", "-alpha", "remove", "-alpha", "off", "-quality", "85", "out.jpg"),
		"jpg|black":  append(append([]string{}, lim...), "in.png", "-background", "black", "-alpha", "remove", "-alpha", "off", "-quality", "85", "out.jpg"),
		"jpg|":       append(append([]string{}, lim...), "in.png", "-background", "white", "-alpha", "remove", "-alpha", "off", "-quality", "85", "out.jpg"),
		"webp|black": append(append([]string{}, lim...), "in.png", "-quality", "85", "out.webp"),
	}
	for key, w := range want {
		parts := strings.SplitN(key, "|", 2)
		got := cutoutEncodeArgs("in.png", "out."+parts[0], parts[0], parts[1], 85)
		if !reflect.DeepEqual(got, w) {
			t.Errorf("%s:\n got %v\nwant %v", key, got, w)
		}
		for _, a := range got {
			if a == "magick" {
				t.Fatalf("%s: never name magick in the arguments", key)
			}
		}
	}
	if got := cutoutEncodeArgs("in.png", "out.webp", "webp", "", 0); got[len(got)-2] != "85" {
		t.Fatalf("an unset quality falls back to 85, got %v", got)
	}
}
