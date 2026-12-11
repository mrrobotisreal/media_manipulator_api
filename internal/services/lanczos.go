package services

import (
	"context"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"math"
	"os"
	"runtime"
	"sync"
)

// MM195: the "halved with a Lanczos filter" step of the x4x4half 8x method;
// MM235: also the second step of 2x for the models with only 4x weights.
//
// It runs in Go rather than through ImageMagick because the intermediate has
// four times the result's pixels (up to about 268 megapixels with the default
// result limit, for 8x and 2x alike), past the width, area and disk limits of
// a stock ImageMagick policy.xml. One halving runs at a time
// (upscaleHalveGate): the decoded intermediate is about 4 bytes a pixel.

// upscaleHalveGate lets one upscale halving (2x or 8x) run at a time.
var upscaleHalveGate = make(chan struct{}, 1)

// lanczos3 is the Lanczos kernel with a = 3.
func lanczos3(x float64) float64 {
	if x == 0 {
		return 1
	}
	if x <= -3 || x >= 3 {
		return 0
	}
	px := math.Pi * x
	return 3 * math.Sin(px) * math.Sin(px/3) / (px * px)
}

// halfTaps are the 12 weights of an exact 2:1 Lanczos-3 reduction: output
// pixel o covers input pixels 2o and 2o+1, so the taps are input pixels
// 2o-5 .. 2o+6 at distance (i + 0.5) - (2o + 1) in input pixels, i.e. a
// distance of d/2 in output pixels. The phase is the same for every pixel.
var halfTaps = func() [12]float32 {
	var w [12]float64
	sum := 0.0
	for k := 0; k < 12; k++ {
		d := float64(k-5) + 0.5 - 1 // (2o-5+k + 0.5) - (2o + 1)
		w[k] = lanczos3(d / 2)
		sum += w[k]
	}
	var out [12]float32
	for k := range w {
		out[k] = float32(w[k] / sum)
	}
	return out
}()

// premulRows reads one row of an image as premultiplied RGBA floats (0-255).
type premulRows struct {
	rgba  *image.RGBA
	nrgba *image.NRGBA
	w     int
}

func newPremulRows(src image.Image) premulRows {
	switch m := src.(type) {
	case *image.RGBA:
		return premulRows{rgba: m, w: m.Rect.Dx()}
	case *image.NRGBA:
		return premulRows{nrgba: m, w: m.Rect.Dx()}
	}
	b := src.Bounds()
	n := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(n, n.Rect, src, b.Min, draw.Src)
	return premulRows{nrgba: n, w: n.Rect.Dx()}
}

func (p premulRows) row(y int, dst []float32) {
	if p.rgba != nil {
		off := p.rgba.PixOffset(p.rgba.Rect.Min.X, p.rgba.Rect.Min.Y+y)
		pix := p.rgba.Pix[off : off+4*p.w]
		for i, v := range pix {
			dst[i] = float32(v)
		}
		return
	}
	off := p.nrgba.PixOffset(p.nrgba.Rect.Min.X, p.nrgba.Rect.Min.Y+y)
	pix := p.nrgba.Pix[off : off+4*p.w]
	for i := 0; i < len(pix); i += 4 {
		a := float32(pix[i+3])
		dst[i] = float32(pix[i]) * a / 255
		dst[i+1] = float32(pix[i+1]) * a / 255
		dst[i+2] = float32(pix[i+2]) * a / 255
		dst[i+3] = a
	}
}

func clampIndex(i, n int) int {
	if i < 0 {
		return 0
	}
	if i >= n {
		return n - 1
	}
	return i
}

// HalveLanczos returns src at half its width and height (rounded down, at
// least 1), filtered with Lanczos-3 in premultiplied alpha so transparent
// edges do not bleed colour. Edges repeat their outermost pixel.
func HalveLanczos(src image.Image) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	ow, oh := max(w/2, 1), max(h/2, 1)
	out := image.NewRGBA(image.Rect(0, 0, ow, oh))
	if w == 0 || h == 0 {
		return out
	}
	rows := newPremulRows(src)

	workers := min(max(runtime.GOMAXPROCS(0)/2, 1), 8, oh)
	band := (oh + workers - 1) / workers
	var wg sync.WaitGroup
	for start := 0; start < oh; start += band {
		end := min(start+band, oh)
		wg.Add(1)
		go func(y0, y1 int) {
			defer wg.Done()
			in := make([]float32, 4*w)
			// A ring of horizontally reduced input rows; the window of one
			// output row is 12 input rows and moves by 2.
			const ring = 16
			cache := make([][]float32, ring)
			tags := make([]int, ring)
			for i := range cache {
				cache[i] = make([]float32, 4*ow)
				tags[i] = -1
			}
			hrow := func(y int) []float32 {
				slot := y % ring
				if tags[slot] == y {
					return cache[slot]
				}
				rows.row(y, in)
				dst := cache[slot]
				for ox := 0; ox < ow; ox++ {
					var r, g, bl, a float32
					base := 2*ox - 5
					for k, wt := range halfTaps {
						i := 4 * clampIndex(base+k, w)
						r += wt * in[i]
						g += wt * in[i+1]
						bl += wt * in[i+2]
						a += wt * in[i+3]
					}
					dst[4*ox], dst[4*ox+1], dst[4*ox+2], dst[4*ox+3] = r, g, bl, a
				}
				tags[slot] = y
				return dst
			}
			acc := make([]float32, 4*ow)
			for oy := y0; oy < y1; oy++ {
				clear(acc)
				base := 2*oy - 5
				for k, wt := range halfTaps {
					src := hrow(clampIndex(base+k, h))
					for i, v := range src {
						acc[i] += wt * v
					}
				}
				off := out.PixOffset(0, oy)
				pix := out.Pix[off : off+4*ow]
				for i := 0; i < len(pix); i += 4 {
					a := clampByte(acc[i+3])
					pix[i+3] = a
					pix[i] = min(clampByte(acc[i]), a)
					pix[i+1] = min(clampByte(acc[i+1]), a)
					pix[i+2] = min(clampByte(acc[i+2]), a)
				}
			}
		}(start, end)
	}
	wg.Wait()
	return out
}

func clampByte(v float32) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v + 0.5)
}

// halvePNGLanczos reads the PNG at in, halves it with HalveLanczos and writes
// the PNG at out. size ("2x", "8x") names the result in errors. One runs at a
// time (upscaleHalveGate).
func halvePNGLanczos(ctx context.Context, in, out, size string) error {
	select {
	case upscaleHalveGate <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("waiting to halve the %s result: %w", size, ctx.Err())
	}
	defer func() { <-upscaleHalveGate }()

	f, err := os.Open(in)
	if err != nil {
		return fmt.Errorf("open the last 4x pass of the %s result: %w", size, err)
	}
	src, err := png.Decode(f)
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("decode the last 4x pass of the %s result: %w", size, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	half := HalveLanczos(src)
	src = nil
	dst, err := os.Create(out)
	if err != nil {
		return fmt.Errorf("create the %s result: %w", size, err)
	}
	if err := png.Encode(dst, half); err != nil {
		_ = dst.Close()
		return fmt.Errorf("encode the %s result: %w", size, err)
	}
	return dst.Close()
}
