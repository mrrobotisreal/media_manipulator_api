package services

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

// The 2:1 Lanczos-3 weights sum to one and are symmetric.
func TestHalfTapsAreNormalisedAndSymmetric(t *testing.T) {
	var sum float32
	for i, w := range halfTaps {
		sum += w
		if d := w - halfTaps[len(halfTaps)-1-i]; d > 1e-6 || d < -1e-6 {
			t.Fatalf("tap %d %v != tap %d %v", i, w, len(halfTaps)-1-i, halfTaps[len(halfTaps)-1-i])
		}
	}
	if sum < 0.9999 || sum > 1.0001 {
		t.Fatalf("taps sum to %v", sum)
	}
}

// A flat colour stays that colour, the size halves, and an odd size rounds down.
func TestHalveLanczosFlatAndSize(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 33, 20))
	for i := 0; i < len(src.Pix); i += 4 {
		src.Pix[i], src.Pix[i+1], src.Pix[i+2], src.Pix[i+3] = 200, 100, 50, 255
	}
	out := HalveLanczos(src)
	if out.Rect.Dx() != 16 || out.Rect.Dy() != 10 {
		t.Fatalf("size %v, want 16 x 10", out.Rect)
	}
	for y := 0; y < 10; y++ {
		for x := 0; x < 16; x++ {
			if c := out.RGBAAt(x, y); c != (color.RGBA{200, 100, 50, 255}) {
				t.Fatalf("(%d,%d) = %v", x, y, c)
			}
		}
	}
}

// Transparent pixels do not bleed their colour into opaque neighbours
// (premultiplied filtering): half opaque red, half fully transparent green.
func TestHalveLanczosNoColourBleedFromTransparency(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 40, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 40; x++ {
			if x < 20 {
				src.SetNRGBA(x, y, color.NRGBA{255, 0, 0, 255})
			} else {
				src.SetNRGBA(x, y, color.NRGBA{0, 255, 0, 0})
			}
		}
	}
	out := HalveLanczos(src)
	for x := 0; x < 20; x++ {
		c := out.RGBAAt(x, 1)
		if c.G > 1 {
			t.Fatalf("x=%d: green %d bled in from transparent pixels (%v)", x, c.G, c)
		}
	}
}

// A one-pixel checkerboard (above the new Nyquist limit) becomes flat grey,
// which a nearest-neighbour halving would not do.
func TestHalveLanczosFiltersDetailAboveNyquist(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			v := uint8(0)
			if (x+y)%2 == 0 {
				v = 255
			}
			src.SetRGBA(x, y, color.RGBA{v, v, v, 255})
		}
	}
	out := HalveLanczos(src)
	c := out.RGBAAt(8, 8)
	if c.R < 110 || c.R > 145 {
		t.Fatalf("checkerboard halved to %v, want about mid grey", c)
	}
}

func TestHalvePNGLanczosWritesThePNG(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "x16.png")
	f, _ := os.Create(in)
	_ = png.Encode(f, image.NewRGBA(image.Rect(0, 0, 64, 40)))
	_ = f.Close()
	out := filepath.Join(dir, "x8.png")
	if err := halvePNGLanczos(context.Background(), in, out, "8x"); err != nil {
		t.Fatal(err)
	}
	if w, h, err := ImagePixelSize(context.Background(), out); err != nil || w != 32 || h != 20 {
		t.Fatalf("%d x %d (%v)", w, h, err)
	}
}
