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
