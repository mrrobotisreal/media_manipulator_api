package services

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// MM218: the background remover saves the cutout as PNG (the default) or WebP,
// both with the alpha channel kept, or as JPG flattened onto a white or black
// background the visitor picks. rembg always writes an RGBA PNG; WebP and JPG
// are one ImageMagick step after it, so the GPU step never changes.
const (
	CutoutFormatPNG  = "png"
	CutoutFormatWebP = "webp"
	CutoutFormatJPG  = "jpg"

	CutoutFillWhite = "white"
	CutoutFillBlack = "black"
)

// CutoutFormat is the format a remove_background job writes for the job's
// `format` option: webp, jpg (jpeg too), and png for anything else, including
// an omitted or unknown value, so Medi, the mobile app and older clients that
// send png or nothing get exactly the PNG they always did.
func CutoutFormat(format string) string {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), ".")) {
	case "webp":
		return CutoutFormatWebP
	case "jpg", "jpeg":
		return CutoutFormatJPG
	}
	return CutoutFormatPNG
}

// ValidCutoutFill reports whether fill is an accepted `ai.backgroundFill`:
// empty (white), "white" or "black". No other colours in MM218.
func ValidCutoutFill(fill string) bool {
	switch strings.TrimSpace(fill) {
	case "", CutoutFillWhite, CutoutFillBlack:
		return true
	}
	return false
}

// cutoutFill is the ImageMagick background colour a JPG cutout is flattened onto.
func cutoutFill(fill string) string {
	if strings.TrimSpace(fill) == CutoutFillBlack {
		return CutoutFillBlack
	}
	return CutoutFillWhite
}

// cutoutEncodeArgs turns rembg's RGBA PNG into the chosen format. WebP keeps
// the alpha channel (lossy colour at the form's quality with a lossless alpha
// plane; quality 100 is lossless). JPG has no alpha channel, so the cutout is
// flattened onto the fill colour first. The flags are ImageMagick 6 and 7 alike
// (the server runs 6 through `convert`).
func cutoutEncodeArgs(in, out, format, fill string, quality int) []string {
	if quality < 1 || quality > 100 {
		quality = 85
	}
	args := append([]string{}, imageMagickLimits...)
	args = append(args, in)
	switch format {
	case CutoutFormatWebP:
		args = append(args, "-quality", strconv.Itoa(quality))
	case CutoutFormatJPG:
		args = append(args, "-background", cutoutFill(fill), "-alpha", "remove", "-alpha", "off", "-quality", strconv.Itoa(quality))
	}
	return append(args, out)
}

// removeBackground runs rembg and, for WebP or JPG, re-encodes its PNG. A PNG
// job is the unchanged single rembg call writing straight to outputPath.
func (c *Converter) removeBackground(ctx context.Context, job *models.ConversionJob, options *models.ImageConversionOptions, inputPath, outputPath string) error {
	format := CutoutFormat(options.Format)
	if format == CutoutFormatPNG {
		return c.ai.RemoveBackground(ctx, job.ID, inputPath, outputPath, options.AI.BackgroundModel)
	}
	tempRoot := c.cfg.TempDir
	if tempRoot == "" {
		tempRoot = os.TempDir()
	}
	if err := os.MkdirAll(tempRoot, 0o755); err != nil {
		return fmt.Errorf("create temp dir for cutout: %w", err)
	}
	dir, err := os.MkdirTemp(tempRoot, "cutout-"+job.ID+"-")
	if err != nil {
		return fmt.Errorf("create cutout temp dir: %w", err)
	}
	defer os.RemoveAll(dir)
	cutout := filepath.Join(dir, "cutout.png")
	if err := c.ai.RemoveBackground(ctx, job.ID, inputPath, cutout, options.AI.BackgroundModel); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	args := cutoutEncodeArgs(cutout, outputPath, format, options.AI.BackgroundFill, options.Quality)
	if err := c.runImageMagickWithProgress(job.ID, "convert", args...); err != nil {
		return fmt.Errorf("encode %s cutout: %w", format, err)
	}
	return nil
}
