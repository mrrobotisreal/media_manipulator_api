package services

import (
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/cmdaudit"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
)

// writeScanPage writes a w x h page PNG whose outermost column and row are
// black and the rest white, so a crop or zoom of the page would lose them.
func writeScanPage(t *testing.T, dir, name string, w, h int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{255, 255, 255, 255}
			if x == 0 || y == 0 || x == w-1 || y == h-1 {
				c = color.RGBA{0, 0, 0, 255}
			}
			img.Set(x, y, c)
		}
	}
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeScanESRGAN stands in for realesrgan-ncnn-vulkan through the audited
// runner: it records each spec and writes the input scaled by -s with nearest
// neighbour, edges included, so the test can see the whole page survive.
func fakeScanESRGAN(t *testing.T, specs *[]cmdaudit.Spec, held func() int, heldDuring *[]int) func(context.Context, cmdaudit.Spec) (cmdaudit.Result, error) {
	t.Helper()
	return func(_ context.Context, spec cmdaudit.Spec) (cmdaudit.Result, error) {
		*specs = append(*specs, spec)
		*heldDuring = append(*heldDuring, held())
		f, err := os.Open(argAfter(spec.Args, "-i"))
		if err != nil {
			return cmdaudit.Result{ExitCode: 1}, err
		}
		src, err := png.Decode(f)
		_ = f.Close()
		if err != nil {
			return cmdaudit.Result{ExitCode: 1}, err
		}
		s, _ := strconv.Atoi(argAfter(spec.Args, "-s"))
		b := src.Bounds()
		dst := image.NewRGBA(image.Rect(0, 0, b.Dx()*s, b.Dy()*s))
		for y := 0; y < b.Dy()*s; y++ {
			for x := 0; x < b.Dx()*s; x++ {
				dst.Set(x, y, src.At(b.Min.X+x/s, b.Min.Y+y/s))
			}
		}
		out, err := os.Create(argAfter(spec.Args, "-o"))
		if err != nil {
			return cmdaudit.Result{ExitCode: 1}, err
		}
		defer out.Close()
		return cmdaudit.Result{}, png.Encode(out, dst)
	}
}

func precleanTestService(t *testing.T) (*DocumentScanService, *aiGPURecorder, *[]cmdaudit.Spec, *[]int) {
	t.Helper()
	cfg := &config.Config{
		RealESRGANBin:            "/opt/media-manipulator-ai/bin/realesrgan-ncnn-vulkan",
		AIRestoreVulkanGPU:       1,
		AIRestoreCUDAGPU:         0,
		DocumentScanModelTimeout: time.Minute,
	}
	s := NewDocumentScanService(cfg, nil, nil, nil, nil)
	rec := &aiGPURecorder{}
	s.acquire = rec.acquire
	specs, heldDuring := &[]cmdaudit.Spec{}, &[]int{}
	s.run = fakeScanESRGAN(t, specs, func() int { rec.mu.Lock(); defer rec.mu.Unlock(); return rec.held }, heldDuring)
	return s, rec, specs, heldDuring
}

func pngAt(t *testing.T, p string) image.Image {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func dark(c color.Color) bool { r, _, _, _ := c.RGBA(); return r < 0x4000 }

// MM235 follow-up: realesrgan-x4plus has only 4x weights, so the pre-clean
// never asks it for -s 2 (the crop or zoom that could lose text at the page
// edges). Each page is one -s 4 pass into a temp file under the pre-clean's
// own document-scan-preclean slot, then halved outside the slot, exactly 2x of
// the page with its edges intact; the temp dirs are gone afterwards.
func TestDocumentScanPreclean_Runs4xThenHalvesEveryPage(t *testing.T) {
	s, rec, specs, heldDuring := precleanTestService(t)
	work := t.TempDir()
	pagesDir := filepath.Join(work, "pages")
	if err := os.MkdirAll(pagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p1 := writeScanPage(t, pagesDir, "page-001.png", 13, 7) // odd on both sides
	p2 := writeScanPage(t, pagesDir, "page-002.png", 20, 12)

	req := DocumentScanRequest{JobID: "scan1", RequestID: "req1", GPUPriority: 3}
	if err := s.precleanDocumentPages(context.Background(), req, pagesDir); err != nil {
		t.Fatal(err)
	}

	if len(*specs) != 2 {
		t.Fatalf("%d realesrgan passes, want 1 per page (2)", len(*specs))
	}
	for i, spec := range *specs {
		a := spec.Args
		if argAfter(a, "-s") != "4" || argAfter(a, "-n") != "realesrgan-x4plus" || argAfter(a, "-g") != "1" || argAfter(a, "-f") != "png" {
			t.Errorf("pass %d args %v, want -s 4 -n realesrgan-x4plus -g 1 -f png", i+1, a)
		}
		if spec.Executable != s.cfg.RealESRGANBin || spec.Tool != "document_scan" || spec.Stage != "prepare" || spec.JobID != "scan1" || spec.RequestID != "req1" {
			t.Errorf("pass %d audit spec %+v", i+1, spec)
		}
		if out := argAfter(a, "-o"); filepath.Dir(out) == pagesDir || filepath.Base(out) != "pass1-x4.png" {
			t.Errorf("pass %d must write the 4x into its temp dir, wrote %s", i+1, out)
		}
		if (*heldDuring)[i] != 1 {
			t.Errorf("pass %d ran with %d slots held, want 1", i+1, (*heldDuring)[i])
		}
	}
	if len(rec.reqs) != 2 {
		t.Fatalf("%d slots, want one per page (2)", len(rec.reqs))
	}
	for _, r := range rec.reqs {
		if r.Kind != "document-scan-preclean" || r.Priority != 3 || len(r.PreferredOrder) != 2 || r.PreferredOrder[0] != 1 || r.PreferredOrder[1] != 0 {
			t.Errorf("slot %+v, want document-scan-preclean, priority 3, Vulkan card first", r)
		}
	}
	if rec.held != 0 {
		t.Errorf("a slot is still held: %d", rec.held)
	}

	for _, c := range []struct {
		path string
		w, h int
	}{{p1, 26, 14}, {p2, 40, 24}} {
		img := pngAt(t, c.path)
		b := img.Bounds()
		if b.Dx() != c.w || b.Dy() != c.h {
			t.Fatalf("%s is %d x %d, want exactly 2x: %d x %d", filepath.Base(c.path), b.Dx(), b.Dy(), c.w, c.h)
		}
		// The whole page: the black border is still on every edge.
		for _, pt := range []image.Point{{0, c.h / 2}, {c.w - 1, c.h / 2}, {c.w / 2, 0}, {c.w / 2, c.h - 1}} {
			if !dark(img.At(pt.X, pt.Y)) {
				t.Errorf("%s lost its edge at %v (the page was cropped or zoomed)", filepath.Base(c.path), pt)
			}
		}
		if dark(img.At(c.w/2, c.h/2)) {
			t.Errorf("%s centre is dark: the page was not scaled as a whole", filepath.Base(c.path))
		}
	}

	left, err := os.ReadDir(work)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].Name() != "pages" {
		names := []string{}
		for _, e := range left {
			names = append(names, e.Name())
		}
		t.Errorf("the pre-clean left %v next to pages/ (temp dirs and the staging dir must be gone)", names)
	}
}

// A page whose 2x would be over the upscale result limit is kept as it is,
// before any slot or pass; the other pages are still pre-cleaned.
func TestDocumentScanPreclean_KeepsAPageOverTheLimit(t *testing.T) {
	s, rec, specs, _ := precleanTestService(t)
	s.cfg.AIUpscaleMaxOutputPixels = 1000 // 2x of 20 x 12 is 960; 2x of 30 x 20 is 2400
	pagesDir := filepath.Join(t.TempDir(), "pages")
	if err := os.MkdirAll(pagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	small := writeScanPage(t, pagesDir, "page-001.png", 20, 12)
	big := writeScanPage(t, pagesDir, "page-002.png", 30, 20)
	if err := s.precleanDocumentPages(context.Background(), DocumentScanRequest{JobID: "scan2"}, pagesDir); err != nil {
		t.Fatal(err)
	}
	if len(*specs) != 1 || len(rec.reqs) != 1 || argAfter((*specs)[0].Args, "-i") != small {
		t.Fatalf("%d passes under %d slots, want only the small page", len(*specs), len(rec.reqs))
	}
	if b := pngAt(t, small).Bounds(); b.Dx() != 40 || b.Dy() != 24 {
		t.Errorf("small page %v, want 40 x 24", b)
	}
	if b := pngAt(t, big).Bounds(); b.Dx() != 30 || b.Dy() != 20 {
		t.Errorf("the page over the limit changed: %v", b)
	}
}

// Best effort: when a pass fails, every original page is kept and nothing is
// left behind; the caller logs and goes on.
func TestDocumentScanPreclean_FailureKeepsTheOriginals(t *testing.T) {
	s, rec, _, _ := precleanTestService(t)
	ok := s.run // the first page's pass works
	calls := 0
	s.run = func(ctx context.Context, spec cmdaudit.Spec) (cmdaudit.Result, error) {
		calls++
		if calls == 2 {
			return cmdaudit.Result{ExitCode: 3, Stderr: "vkCreateDevice failed"}, errors.New("exit status 3")
		}
		return ok(ctx, spec)
	}
	work := t.TempDir()
	pagesDir := filepath.Join(work, "pages")
	if err := os.MkdirAll(pagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeScanPage(t, pagesDir, "page-001.png", 10, 6)
	writeScanPage(t, pagesDir, "page-002.png", 10, 6)
	err := s.precleanDocumentPages(context.Background(), DocumentScanRequest{JobID: "scan3"}, pagesDir)
	if err == nil || calls != 2 {
		t.Fatalf("err %v after %d passes, want the second page's failure", err, calls)
	}
	for _, n := range []string{"page-001.png", "page-002.png"} {
		if b := pngAt(t, filepath.Join(pagesDir, n)).Bounds(); b.Dx() != 10 || b.Dy() != 6 {
			t.Errorf("%s changed to %v after a failed pre-clean", n, b)
		}
	}
	if rec.held != 0 {
		t.Errorf("a slot is still held: %d", rec.held)
	}
	if left, _ := os.ReadDir(work); len(left) != 1 {
		t.Errorf("left behind: %d entries next to pages/", len(left))
	}
}

// The pre-clean asks upscale2xPlan for the same plan the AI upscaler uses: a
// model with 2x weights of its own would run them straight to the output.
func TestUpscale2xPlan(t *testing.T) {
	steps, halve := upscale2xPlan("realesrgan-x4plus", "in.png", "out.png", "/w")
	if len(steps) != 1 || steps[0].Scale != 4 || steps[0].Out != filepath.Join("/w", "pass1-x4.png") || halve != steps[0].Out {
		t.Errorf("x4plus plan %+v halve %q", steps, halve)
	}
	steps, halve = upscale2xPlan("realesr-animevideov3", "in.png", "out.png", "/w")
	if len(steps) != 1 || steps[0].Scale != 2 || steps[0].Out != "out.png" || halve != "" {
		t.Errorf("animevideov3 plan %+v halve %q", steps, halve)
	}
}
