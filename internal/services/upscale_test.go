package services

import (
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// writeUpscalePNG writes a w x h PNG and returns its path.
func writeUpscalePNG(t *testing.T, w, h int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "in.png")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return p
}

// MM195 decision 1: one limit for every size, and the refusal names the
// largest size that fits.
func TestCheckUpscaleOutput(t *testing.T) {
	const max = DefaultAIUpscaleMaxOutputPixels // 67,108,864
	if err := CheckUpscaleOutput(2048, 2048, 4, max, false); err != nil {
		t.Fatalf("2048 x 2048 at 4x is exactly the limit: %v", err)
	}
	err := CheckUpscaleOutput(4000, 3000, 4, max, false) // 12 MP at 4x = 192 MP
	var tl *UpscaleTooLargeError
	if !errors.As(err, &tl) {
		t.Fatalf("12 MP at 4x must be refused, got %v", err)
	}
	if tl.LargestScale != 2 || !strings.Contains(err.Error(), "2x") || !strings.Contains(err.Error(), "192 megapixels") {
		t.Errorf("refusal %+v %q: want largest 2x and the 192 megapixel result named", tl, err)
	}
	// Too large even at 2x.
	err = CheckUpscaleOutput(6000, 4000, 2, max, false)
	if !errors.As(err, &tl) || tl.LargestScale != 0 || !strings.Contains(err.Error(), "Even 2x") {
		t.Errorf("24 MP at 2x: %v", err)
	}
	// No limit configured.
	if err := CheckUpscaleOutput(9000, 9000, 8, 0, true); err != nil {
		t.Errorf("max 0 means no limit: %v", err)
	}
	// 8x counts in the largest size only while it is on.
	if got := LargestUpscaleScale(1024, 1024, max, true); got != 8 {
		t.Errorf("1 MP with 8x on: largest %d, want 8", got)
	}
	if got := LargestUpscaleScale(1024, 1024, max, false); got != 4 {
		t.Errorf("1 MP with 8x off: largest %d, want 4", got)
	}
}

func TestImagePixelSizeReadsTheHeader(t *testing.T) {
	w, h, err := ImagePixelSize(context.Background(), writeUpscalePNG(t, 37, 21))
	if err != nil || w != 37 || h != 21 {
		t.Fatalf("got %d x %d (%v), want 37 x 21", w, h, err)
	}
}

// MM195 acceptance 2: an oversized request is refused before any GPU slot or
// subprocess.
func TestUpscaleImageRefusesAnOversizedResultBeforeTheGPU(t *testing.T) {
	a, rec := newAITestService(t, 1, 1, 1)
	a.cfg.AIUpscaleMaxOutputPixels = 10_000
	ran := 0
	a.run = func(context.Context, string, []string, string, ...string) error { ran++; return nil }
	in := writeUpscalePNG(t, 100, 100) // 4x = 160,000 pixels
	err := a.UpscaleImage(context.Background(), "job", in, filepath.Join(t.TempDir(), "out.png"), 4, "")
	var tl *UpscaleTooLargeError
	if !errors.As(err, &tl) {
		t.Fatalf("want UpscaleTooLargeError, got %v", err)
	}
	if ran != 0 || len(rec.reqs) != 0 {
		t.Fatalf("the GPU was asked for (%d slots, %d runs) before the refusal", len(rec.reqs), ran)
	}
	// Within the limit it runs.
	a.cfg.AIUpscaleMaxOutputPixels = 0
	if err := a.UpscaleImage(context.Background(), "job", in, filepath.Join(t.TempDir(), "out.png"), 4, ""); err != nil || ran != 1 {
		t.Fatalf("within the limit: err %v, runs %d", err, ran)
	}
}

// fakeESRGAN is a realesrgan-ncnn-vulkan stand-in: it writes a black PNG of
// the input's size times -s to -o, so the passes after it read real files.
func fakeESRGAN(t *testing.T, calls *[][]string) func(context.Context, string, []string, string, ...string) error {
	t.Helper()
	return func(ctx context.Context, label string, _ []string, _ string, args ...string) error {
		if label != "realesrgan-ncnn-vulkan" {
			t.Fatalf("unexpected subprocess %s", label)
		}
		*calls = append(*calls, append([]string(nil), args...))
		w, h, err := ImagePixelSize(ctx, argAfter(args, "-i"))
		if err != nil {
			return err
		}
		s := 0
		for _, c := range argAfter(args, "-s") {
			s = s*10 + int(c-'0')
		}
		f, err := os.Create(argAfter(args, "-o"))
		if err != nil {
			return err
		}
		defer f.Close()
		return png.Encode(f, image.NewRGBA(image.Rect(0, 0, w*s, h*s)))
	}
}

func eightXService(t *testing.T, method string) (*AIService, *aiGPURecorder, *[][]string) {
	t.Helper()
	a, rec := newAITestService(t, 1, 1, 1)
	a.cfg.AIUpscale8xEnabled = true
	a.cfg.AIUpscale8xMethod = method
	a.cfg.AIVulkanGPU = 1
	calls := &[][]string{}
	a.run = fakeESRGAN(t, calls)
	return a, rec, calls
}

// MM195 acceptance 2: x4x2 is 4x then the model's own 2x, both passes in one
// GPU slot, the second reading the first's PNG, the result written straight
// to the output.
func TestUpscale8x_X4X2BuildsTwoPassesInOneSlot(t *testing.T) {
	a, rec, calls := eightXService(t, "x4x2")
	in := writeUpscalePNG(t, 10, 6)
	out := filepath.Join(t.TempDir(), "converted.png")
	if err := a.UpscaleImage(context.Background(), "job8", in, out, 8, "realesr-animevideov3"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 2 || len(rec.reqs) != 1 || rec.reqs[0].Kind != "ai_upscale" {
		t.Fatalf("%d passes under %d slots, want 2 under 1 ai_upscale slot", len(*calls), len(rec.reqs))
	}
	p1, p2 := (*calls)[0], (*calls)[1]
	if argAfter(p1, "-i") != in || argAfter(p1, "-s") != "4" || argAfter(p1, "-n") != "realesr-animevideov3" || argAfter(p1, "-g") != "1" || argAfter(p1, "-t") != "0" || argAfter(p1, "-f") != "png" {
		t.Errorf("pass 1 args %v", p1)
	}
	if argAfter(p2, "-i") != argAfter(p1, "-o") || argAfter(p2, "-s") != "2" || argAfter(p2, "-o") != out {
		t.Errorf("pass 2 must read pass 1 and write the result at 2x: %v", p2)
	}
	if w, h, _ := ImagePixelSize(context.Background(), out); w != 80 || h != 48 {
		t.Errorf("result %d x %d, want 80 x 48", w, h)
	}
	if _, err := os.Stat(filepath.Dir(argAfter(p1, "-o"))); !os.IsNotExist(err) {
		t.Errorf("the 8x temp dir was left behind: %v", err)
	}
}

// A model without 2x weights never runs the cut-down "-s 2": under x4x2 it is
// made x4x4half (4x, 4x, halved).
func TestUpscale8x_X4X2FallsBackForA4xOnlyModel(t *testing.T) {
	a, _, calls := eightXService(t, "x4x2")
	in := writeUpscalePNG(t, 10, 6)
	out := filepath.Join(t.TempDir(), "converted.png")
	if err := a.UpscaleImage(context.Background(), "job8", in, out, 8, "realesrgan-x4plus"); err != nil {
		t.Fatal(err)
	}
	for _, c := range *calls {
		if argAfter(c, "-s") != "4" {
			t.Fatalf("a 4x-only model ran -s %s: %v", argAfter(c, "-s"), c)
		}
	}
	if len(*calls) != 2 {
		t.Fatalf("%d passes, want 2", len(*calls))
	}
	if w, h, _ := ImagePixelSize(context.Background(), out); w != 80 || h != 48 {
		t.Errorf("result %d x %d, want 80 x 48", w, h)
	}
}

// MM195 acceptance 2: x4x4half is 4x, 4x on the first result, both in one
// slot, then the 16x image halved on the CPU (outside the slot) into the result.
func TestUpscale8x_X4X4HalfBuildsTwoPassesAndHalves(t *testing.T) {
	a, rec, calls := eightXService(t, "x4x4half")
	in := writeUpscalePNG(t, 10, 6)
	out := filepath.Join(t.TempDir(), "converted.png")
	if err := a.UpscaleImage(context.Background(), "job8", in, out, 8, "realesr-animevideov3"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 2 || len(rec.reqs) != 1 {
		t.Fatalf("%d passes under %d slots, want 2 under 1", len(*calls), len(rec.reqs))
	}
	p1, p2 := (*calls)[0], (*calls)[1]
	if argAfter(p1, "-s") != "4" || argAfter(p2, "-s") != "4" || argAfter(p2, "-i") != argAfter(p1, "-o") {
		t.Fatalf("passes %v / %v", p1, p2)
	}
	if argAfter(p2, "-o") == out {
		t.Fatal("the 16x pass must not be the result")
	}
	if w, h, _ := ImagePixelSize(context.Background(), out); w != 80 || h != 48 {
		t.Errorf("result %d x %d, want 80 x 48", w, h)
	}
	if rec.held != 0 {
		t.Errorf("a slot is still held: %d", rec.held)
	}
}

// MM195 acceptance 2: 8x is refused while the switch is off, before any slot.
func TestUpscale8x_RefusedWhileOff(t *testing.T) {
	a, rec, calls := eightXService(t, "x4x2")
	a.cfg.AIUpscale8xEnabled = false
	err := a.UpscaleImage(context.Background(), "job8", writeUpscalePNG(t, 10, 6), filepath.Join(t.TempDir(), "o.png"), 8, "")
	if err == nil || err.Error() != Upscale8xOffMessage {
		t.Fatalf("want %q, got %v", Upscale8xOffMessage, err)
	}
	if len(*calls) != 0 || len(rec.reqs) != 0 {
		t.Fatal("the GPU was asked for while 8x is off")
	}
	if err := validateAIImageOptions(&models.AIImageOptions{Operation: AIImageOpUpscale, UpscaleScale: 3}); err == nil {
		t.Error("3x must be refused")
	}
	if err := validateAIImageOptions(&models.AIImageOptions{Operation: AIImageOpUpscale, UpscaleScale: 8}); err != nil {
		t.Errorf("8 is a known size (the switch is the service's): %v", err)
	}
}

// The 8x limit: about one megapixel at the default.
func TestUpscale8x_RefusesAResultOverTheLimit(t *testing.T) {
	a, rec, _ := eightXService(t, "x4x2")
	a.cfg.AIUpscaleMaxOutputPixels = 64 * 64 * 64 // 64 x 64 at 8x fits, 65 x 64 does not
	ok := writeUpscalePNG(t, 64, 64)
	if err := a.UpscaleImage(context.Background(), "j", ok, filepath.Join(t.TempDir(), "o.png"), 8, "realesr-animevideov3"); err != nil {
		t.Fatalf("64 x 64 at 8x is exactly the limit: %v", err)
	}
	n := len(rec.reqs)
	err := a.UpscaleImage(context.Background(), "j", writeUpscalePNG(t, 65, 64), filepath.Join(t.TempDir(), "o.png"), 8, "realesr-animevideov3")
	var tl *UpscaleTooLargeError
	if !errors.As(err, &tl) || tl.LargestScale != 4 || len(rec.reqs) != n {
		t.Fatalf("65 x 64 at 8x: %v (largest %v), slots %d -> %d", err, tl, n, len(rec.reqs))
	}
	if got := Upscale8xMethodFor("x4x2", "realesrgan-x4plus-anime"); got != "x4x4half" {
		t.Errorf("anime model under x4x2 = %s", got)
	}
}

// twoXService is an upscaler with the fake binary and 8x off (2x never needs it).
func twoXService(t *testing.T) (*AIService, *aiGPURecorder, *[][]string) {
	t.Helper()
	a, rec := newAITestService(t, 1, 1, 1)
	a.cfg.AIVulkanGPU = 1
	calls := &[][]string{}
	a.run = fakeESRGAN(t, calls)
	return a, rec, calls
}

// MM235: a model with only 4x weights never runs the cut-down "-s 2" (the crop
// or zoom). 2x is one 4x pass into the job's temp dir under one ai_upscale
// slot, then halved with Lanczos-3 outside the slot, exactly 2x the source.
func TestUpscale2x_FourXOnlyModelsRun4xThenHalve(t *testing.T) {
	for _, model := range []string{"realesrgan-x4plus", "realesrgan-x4plus-anime", ""} {
		t.Run("model="+model, func(t *testing.T) {
			a, rec, calls := twoXService(t)
			in := writeUpscalePNG(t, 13, 7) // odd on both sides
			out := filepath.Join(t.TempDir(), "converted.png")
			if err := a.UpscaleImage(context.Background(), "job2", in, out, 2, model); err != nil {
				t.Fatal(err)
			}
			if len(*calls) != 1 || len(rec.reqs) != 1 || rec.reqs[0].Kind != "ai_upscale" {
				t.Fatalf("%d passes under %d slots, want 1 under 1 ai_upscale slot", len(*calls), len(rec.reqs))
			}
			p := (*calls)[0]
			if argAfter(p, "-s") != "4" || argAfter(p, "-i") != in || argAfter(p, "-t") != "0" || argAfter(p, "-f") != "png" || argAfter(p, "-g") != "1" {
				t.Fatalf("the 4x pass args %v", p)
			}
			if want := model; want != "" && argAfter(p, "-n") != want {
				t.Errorf("model %s, want %s", argAfter(p, "-n"), want)
			}
			if argAfter(p, "-o") == out {
				t.Fatal("the 4x pass must not write the result")
			}
			if w, h, err := ImagePixelSize(context.Background(), out); err != nil || w != 26 || h != 14 {
				t.Fatalf("result %d x %d (%v), want exactly 2x: 26 x 14", w, h, err)
			}
			if rec.held != 0 {
				t.Errorf("a slot is still held: %d", rec.held)
			}
			if _, err := os.Stat(filepath.Dir(argAfter(p, "-o"))); !os.IsNotExist(err) {
				t.Errorf("the 2x temp dir was left behind: %v", err)
			}
		})
	}
}

// MM235: realesr-animevideov3 has 2x weights of its own: one -s 2 pass straight
// to the output, no halving.
func TestUpscale2x_AnimeVideoModelKeepsItsNative2x(t *testing.T) {
	a, rec, calls := twoXService(t)
	in := writeUpscalePNG(t, 13, 7)
	out := filepath.Join(t.TempDir(), "converted.png")
	if err := a.UpscaleImage(context.Background(), "job2", in, out, 2, "realesr-animevideov3"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || len(rec.reqs) != 1 {
		t.Fatalf("%d passes under %d slots, want 1 under 1", len(*calls), len(rec.reqs))
	}
	if p := (*calls)[0]; argAfter(p, "-s") != "2" || argAfter(p, "-o") != out || argAfter(p, "-n") != "realesr-animevideov3" {
		t.Fatalf("native 2x pass args %v", p)
	}
	if w, h, _ := ImagePixelSize(context.Background(), out); w != 26 || h != 14 {
		t.Errorf("result %d x %d, want 26 x 14", w, h)
	}
}

// MM235: 4x is unchanged for every model: one -s 4 pass straight to the output.
func TestUpscale4x_IsOnePassForEveryModel(t *testing.T) {
	for m := range validUpscaleModels {
		a, _, calls := twoXService(t)
		out := filepath.Join(t.TempDir(), "converted.png")
		if err := a.UpscaleImage(context.Background(), "job4", writeUpscalePNG(t, 5, 3), out, 4, m); err != nil {
			t.Fatal(err)
		}
		if len(*calls) != 1 || argAfter((*calls)[0], "-s") != "4" || argAfter((*calls)[0], "-o") != out {
			t.Errorf("%s at 4x: %v", m, *calls)
		}
	}
}

// MM235 decision 1: the result limit still applies at 2x, and it is refused
// before any GPU slot or pass, whichever way 2x is made.
func TestUpscale2x_RefusesAResultOverTheLimitBeforeTheGPU(t *testing.T) {
	for _, model := range []string{"realesrgan-x4plus", "realesr-animevideov3"} {
		a, rec, calls := twoXService(t)
		a.cfg.AIUpscaleMaxOutputPixels = 40 * 40 * 4 // a 40 x 40 source fits 2x exactly
		if err := a.UpscaleImage(context.Background(), "j", writeUpscalePNG(t, 40, 40), filepath.Join(t.TempDir(), "o.png"), 2, model); err != nil {
			t.Fatalf("%s: 40 x 40 at 2x is exactly the limit: %v", model, err)
		}
		n, runs := len(rec.reqs), len(*calls)
		err := a.UpscaleImage(context.Background(), "j", writeUpscalePNG(t, 41, 40), filepath.Join(t.TempDir(), "o.png"), 2, model)
		var tl *UpscaleTooLargeError
		if !errors.As(err, &tl) || tl.Scale != 2 || tl.LargestScale != 0 {
			t.Fatalf("%s: 41 x 40 at 2x: %v (%+v)", model, err, tl)
		}
		if len(rec.reqs) != n || len(*calls) != runs {
			t.Fatalf("%s: the GPU was asked for before the refusal (slots %d -> %d, runs %d -> %d)", model, n, len(rec.reqs), runs, len(*calls))
		}
	}
}

// MM235: GET /api/features reports how each model makes 2x.
func TestUpscale2xMethods(t *testing.T) {
	got := Upscale2xMethods()
	want := map[string]string{
		"realesrgan-x4plus":       Upscale2xMethodX4Half,
		"realesrgan-x4plus-anime": Upscale2xMethodX4Half,
		"realesr-animevideov3":    Upscale2xMethodNative,
	}
	if len(got) != len(want) {
		t.Fatalf("methods %v, want %v", got, want)
	}
	for m, w := range want {
		if got[m] != w {
			t.Errorf("%s: %q, want %q", m, got[m], w)
		}
	}
}
