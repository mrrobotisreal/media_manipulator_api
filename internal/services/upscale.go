package services

import (
	"context"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	// Decoders for ImagePixelSize: DecodeConfig reads only the header.
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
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

// Upscale8xOffMessage is the refusal while AI_UPSCALE_8X_ENABLED is off.
const Upscale8xOffMessage = "8x is not available yet: use 2x or 4x"

// upscaleModelsWith2xWeights are the models whose 2x pass has weights of its
// own (realesr-animevideov3-x2.param/.bin). Every other model has only 4x
// weights: realesrgan-ncnn-vulkan loads <model>.param whatever -s says, so its
// "2x" is the 4x network cut down, the crop or zoom 2x is known for (README and
// src/main.cpp of Real-ESRGAN-ncnn-vulkan, read 2026-12-11).
var upscaleModelsWith2xWeights = map[string]bool{
	"realesr-animevideov3": true,
}

// Upscale8xMethodFor is how 8x is made for a model under the configured method:
// x4x2 only for a model with real 2x weights, else x4x4half.
func Upscale8xMethodFor(method, model string) string {
	if method == config.Upscale8xMethodX4X2 && upscaleModelsWith2xWeights[model] {
		return config.Upscale8xMethodX4X2
	}
	return config.Upscale8xMethodX4X4Half
}

// Upscale8xMethods is the effective method for every model (GET /api/features).
func Upscale8xMethods(method string) map[string]string {
	out := make(map[string]string, len(validUpscaleModels))
	for m := range validUpscaleModels {
		out[m] = Upscale8xMethodFor(method, m)
	}
	return out
}

// How a model makes 2x (MM235, GET /api/features upscale2xMethod).
const (
	// Upscale2xMethodNative is the model's own 2x pass (realesr-animevideov3).
	Upscale2xMethodNative = "native"
	// Upscale2xMethodX4Half is 4x, then halved with Lanczos-3: the models with
	// only 4x weights, whose "-s 2" is the 4x network cut down (the crop or
	// zoom MM195 found). The result is exactly 2x, with the source's framing.
	Upscale2xMethodX4Half = "x4half"
)

// Upscale2xMethodFor is how a model makes 2x.
func Upscale2xMethodFor(model string) string {
	if upscaleModelsWith2xWeights[model] {
		return Upscale2xMethodNative
	}
	return Upscale2xMethodX4Half
}

// Upscale2xMethods is the 2x method for every model (GET /api/features).
func Upscale2xMethods() map[string]string {
	out := make(map[string]string, len(validUpscaleModels))
	for m := range validUpscaleModels {
		out[m] = Upscale2xMethodFor(m)
	}
	return out
}

// upscaleStep is one realesrgan-ncnn-vulkan pass of a multi-step run.
type upscaleStep struct {
	In, Out string
	Scale   int
}

// upscale8xSteps is the plan for an 8x run in workDir: the GPU passes, and
// halve = the file the last pass writes is halved into outputPath.
func upscale8xSteps(method, inputPath, outputPath, workDir string) (steps []upscaleStep, halve string) {
	first := filepath.Join(workDir, "pass1-x4.png")
	if method == config.Upscale8xMethodX4X2 {
		return []upscaleStep{{inputPath, first, 4}, {first, outputPath, 2}}, ""
	}
	second := filepath.Join(workDir, "pass2-x16.png")
	return []upscaleStep{{inputPath, first, 4}, {first, second, 4}}, second
}

func (a *AIService) upscale8xEnabled() bool { return a.cfg != nil && a.cfg.AIUpscale8xEnabled }

func (a *AIService) upscale8xMethod() string {
	if a.cfg == nil || a.cfg.AIUpscale8xMethod == "" {
		return config.Upscale8xMethodX4X2
	}
	return a.cfg.AIUpscale8xMethod
}

// upscale2xSteps is the plan for a 2x run of a 4x-only model in workDir (MM235):
// one 4x pass, then halve = that file halved into outputPath.
func upscale2xSteps(inputPath, workDir string) (steps []upscaleStep, halve string) {
	x4 := filepath.Join(workDir, "pass1-x4.png")
	return []upscaleStep{{inputPath, x4, 4}}, x4
}

// upscale8x makes 8x the way upscale8xSteps says for the model's method.
func (a *AIService) upscale8x(ctx context.Context, jobID, inputPath, outputPath, model string) error {
	method := Upscale8xMethodFor(a.upscale8xMethod(), model)
	return a.upscaleSteps(ctx, jobID, model, "8x", method, outputPath, func(workDir string) ([]upscaleStep, string) {
		return upscale8xSteps(method, inputPath, outputPath, workDir)
	})
}

// upscale2xHalved makes 2x for a model with only 4x weights (MM235): 4x, then
// halved, so the result is exactly 2x the source with the source's framing.
func (a *AIService) upscale2xHalved(ctx context.Context, jobID, inputPath, outputPath, model string) error {
	return a.upscaleSteps(ctx, jobID, model, "2x", Upscale2xMethodX4Half, outputPath, func(workDir string) ([]upscaleStep, string) {
		return upscale2xSteps(inputPath, workDir)
	})
}

// upscaleSteps runs every GPU pass of a plan under one ai_upscale slot (each
// pass reads the previous one's PNG from the job's own temp dir), then, when
// the plan names a file to halve, halves it into outputPath on the CPU outside
// the slot, so the GPU is not held while the CPU works. plan builds the passes
// inside the job's temp dir, which is removed whatever happens. size ("2x",
// "8x") and method only label errors and the temp dir.
func (a *AIService) upscaleSteps(ctx context.Context, jobID, model, size, method, outputPath string, plan func(workDir string) ([]upscaleStep, string)) error {
	tempRoot := ""
	if a.cfg != nil {
		tempRoot = a.cfg.TempDir
	}
	if tempRoot == "" {
		tempRoot = os.TempDir()
	}
	if err := os.MkdirAll(tempRoot, 0o755); err != nil {
		return fmt.Errorf("create temp dir for %s: %w", size, err)
	}
	workDir, err := os.MkdirTemp(tempRoot, "upscale"+size+"-"+jobID+"-")
	if err != nil {
		return fmt.Errorf("create %s temp dir: %w", size, err)
	}
	defer os.RemoveAll(workDir)

	steps, halve := plan(workDir)
	if err := a.withToolGPU(ctx, jobID, aiGPUKeyUpscale, a.cfg.AIVulkanGPU, func(card int) error {
		for i, st := range steps {
			if err := a.realESRGAN(ctx, card, st.In, st.Out, model, st.Scale); err != nil {
				return fmt.Errorf("%s pass %d of %d (%s): %w", size, i+1, len(steps), method, err)
			}
			a.sendProgress(jobID, 30+(i+1)*50/len(steps))
		}
		return nil
	}); err != nil {
		return err
	}
	if halve != "" {
		if err := halvePNGLanczos(ctx, halve, outputPath, size); err != nil {
			return err
		}
	}
	a.sendProgress(jobID, 95)
	return nil
}
