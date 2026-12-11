package services

import (
	"context"
	"fmt"
	"image"
	"os"
	"strconv"
	"strings"

	// Decoders for ImagePixelSize: DecodeConfig reads only the header.
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// AI upscale sizes and the limit on the result (MM195).
//
// Every size has one limit on the result, AI_UPSCALE_MAX_OUTPUT_PIXELS
// (default 67,108,864, the same as IMAGE_RESTORE_MAX_OUTPUT_PIXELS). A request
// whose result would be larger is refused before the GPU runs: /upload refuses
// it before a job exists (the deferred allowance is given back with the 4xx),
// and UpscaleImage checks again before it asks for a GPU slot (a job that
// fails gives its allowance back).

// DefaultAIUpscaleMaxOutputPixels is the result limit when none is configured.
const DefaultAIUpscaleMaxOutputPixels int64 = 67108864

// UpscaleScales are the sizes in the order the form offers them. 8 is offered
// only while AI_UPSCALE_8X_ENABLED is on.
var UpscaleScales = []int{2, 4, 8}

// UpscaleResultPixels is the pixel count of a w x h image enlarged scale times.
func UpscaleResultPixels(w, h, scale int) int64 {
	return int64(w) * int64(scale) * int64(h) * int64(scale)
}

// LargestUpscaleScale is the largest offered size whose result fits maxPixels,
// or 0 when not even 2x fits. maxPixels <= 0 means no limit.
func LargestUpscaleScale(w, h int, maxPixels int64, eightOn bool) int {
	largest := 0
	for _, s := range UpscaleScales {
		if s == 8 && !eightOn {
			continue
		}
		if maxPixels <= 0 || UpscaleResultPixels(w, h, s) <= maxPixels {
			largest = s
		}
	}
	return largest
}

// UpscaleTooLargeError is the refusal for a result over the limit. The /upload
// body carries its fields so the page can say it in the visitor's language.
type UpscaleTooLargeError struct {
	Width, Height, Scale int
	MaxPixels            int64
	// LargestScale is the largest offered size that fits, 0 when none does.
	LargestScale int
}

func (e *UpscaleTooLargeError) Error() string {
	out := UpscaleResultPixels(e.Width, e.Height, e.Scale)
	head := fmt.Sprintf("At %dx this %d x %d image would become %d x %d (%d megapixels), over the limit of %d megapixels.",
		e.Scale, e.Width, e.Height, e.Width*e.Scale, e.Height*e.Scale, out/1_000_000, e.MaxPixels/1_000_000)
	if e.LargestScale > 0 {
		return fmt.Sprintf("%s The largest size that fits this image is %dx.", head, e.LargestScale)
	}
	return fmt.Sprintf("%s Even 2x is too large: make the image smaller first (at most about %d megapixels).", head, e.MaxPixels/4/1_000_000)
}

// CheckUpscaleOutput refuses a result over maxPixels (<= 0 means no limit).
func CheckUpscaleOutput(w, h, scale int, maxPixels int64, eightOn bool) error {
	if maxPixels <= 0 || w <= 0 || h <= 0 || UpscaleResultPixels(w, h, scale) <= maxPixels {
		return nil
	}
	return &UpscaleTooLargeError{Width: w, Height: h, Scale: scale, MaxPixels: maxPixels, LargestScale: LargestUpscaleScale(w, h, maxPixels, eightOn)}
}

// ImagePixelSize reads an image's stored width and height without decoding the
// pixels: Go's decoders for JPEG, PNG, GIF, WebP, BMP and TIFF, else ImageMagick
// identify (HEIC, AVIF and the rest). The pixel count, which is all the limit
// reads, is the same whichever way EXIF says the picture is turned.
func ImagePixelSize(ctx context.Context, path string) (int, int, error) {
	if f, err := os.Open(path); err == nil {
		cfg, _, decErr := image.DecodeConfig(f)
		_ = f.Close()
		if decErr == nil && cfg.Width > 0 && cfg.Height > 0 {
			return cfg.Width, cfg.Height, nil
		}
	}
	bin, args := identifyCommand()
	args = append(args, "-format", "%w %h", path+"[0]")
	stdout, stderr, err := runCommand(ctx, bin, args...)
	if err != nil {
		return 0, 0, fmt.Errorf("identify: %w (%s)", err, commandTail(stderr, 300))
	}
	f := strings.Fields(stdout)
	if len(f) < 2 {
		return 0, 0, fmt.Errorf("unexpected identify output %q", commandTail(stdout, 80))
	}
	w, err1 := strconv.Atoi(f[0])
	h, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("unexpected identify output %q", commandTail(stdout, 80))
	}
	return w, h, nil
}

// upscaleMaxOutputPixels is the configured limit (AI_UPSCALE_MAX_OUTPUT_PIXELS).
func (a *AIService) upscaleMaxOutputPixels() int64 {
	if a.cfg != nil && a.cfg.AIUpscaleMaxOutputPixels > 0 {
		return a.cfg.AIUpscaleMaxOutputPixels
	}
	return DefaultAIUpscaleMaxOutputPixels
}
