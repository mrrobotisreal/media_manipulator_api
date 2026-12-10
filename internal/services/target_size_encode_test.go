package services

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/validation"
)

func needTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
}

func targetTestConverter(t *testing.T) *Converter {
	return NewConverter(&config.Config{CommandTimeout: 2 * time.Minute, TempDir: t.TempDir()})
}

// noisyClip makes a short clip that compresses badly (noise), so a small
// target really has to work.
func noisyClip(t *testing.T, seconds string, size string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "src.mp4")
	out, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size="+size+":rate=30:duration="+seconds,
		"-f", "lavfi", "-i", "sine=f=330:d="+seconds,
		"-vf", "noise=alls=40:allf=t", "-c:v", "libx264", "-crf", "12", "-preset", "ultrafast",
		"-c:a", "aac", "-b:a", "192k", "-shortest", path).CombinedOutput()
	if err != nil {
		t.Skipf("cannot generate a clip: %v: %s", err, out)
	}
	return path
}

func targetJob(options map[string]interface{}) *models.ConversionJob {
	return &models.ConversionJob{ID: "mm185-test", Options: options, OriginalFile: models.OriginalFileInfo{Type: "video/mp4"}}
}

// Each codec's two-pass encode lands under its target with real ffmpeg.
func TestConvertVideoToTargetLandsUnderTarget(t *testing.T) {
	needTools(t, "ffmpeg", "ffprobe")
	src := noisyClip(t, "4", "640x360")
	srcInfo, _ := os.Stat(src)
	target := int64(400 * 1000)
	if srcInfo.Size() <= target {
		t.Fatalf("fixture is already under the target (%d bytes)", srcInfo.Size())
	}
	for _, c := range []struct{ format, codec string }{{"mp4", "h264"}, {"mp4", "h265"}, {"webm", ""}} {
		out := filepath.Join(t.TempDir(), "out."+c.format)
		opts := map[string]interface{}{"format": c.format, "quality": "medium", "speed": float64(1), "preserveAspectRatio": true, "targetSizeBytes": float64(target)}
		if c.codec != "" {
			opts["videoCodec"] = c.codec
		}
		if err := targetTestConverter(t).ConvertFile(targetJob(opts), src, out); err != nil {
			if strings.Contains(err.Error(), "Unknown encoder") || strings.Contains(err.Error(), "not found") {
				t.Skipf("%s/%s encoder missing: %v", c.format, c.codec, err)
			}
			t.Fatalf("%s/%s: %v", c.format, c.codec, err)
		}
		info, err := os.Stat(out)
		if err != nil {
			t.Fatalf("%s/%s: no output: %v", c.format, c.codec, err)
		}
		if info.Size() > target {
			t.Errorf("%s/%s: %d bytes over the %d target", c.format, c.codec, info.Size(), target)
		}
		if info.Size() < target/4 {
			t.Errorf("%s/%s: %d bytes, far under the %d target (wasted quality)", c.format, c.codec, info.Size(), target)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(out), ".twopass")); !os.IsNotExist(err) {
			t.Errorf("%s/%s: the two-pass log directory was left behind", c.format, c.codec)
		}
	}
}

// The converter refuses a target too small for the length with the smallest
// size, and never writes a result.
func TestConvertVideoToTargetTooSmall(t *testing.T) {
	needTools(t, "ffmpeg", "ffprobe")
	src := noisyClip(t, "3", "320x180")
	out := filepath.Join(t.TempDir(), "out.mp4")
	opts := map[string]interface{}{"format": "mp4", "quality": "medium", "speed": float64(1), "targetSizeBytes": float64(MinVideoTargetBytes)}
	err := targetTestConverter(t).ConvertFile(targetJob(opts), src, out)
	var small *TargetTooSmallError
	if !errors.As(err, &small) || small.MinimumBytes <= MinVideoTargetBytes {
		t.Fatalf("a 3 s clip into %d bytes: got %v", MinVideoTargetBytes, err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("a refused target must not write a result")
	}
}

func TestValidateVideoTargetSize(t *testing.T) {
	ten := int64(10 * mb)
	crf := 23
	kbps := 900
	cases := []struct {
		name string
		o    models.VideoConversionOptions
		ok   bool
	}{
		{"mp4 default", models.VideoConversionOptions{Format: "mp4", TargetSizeBytes: &ten}, true},
		{"webm", models.VideoConversionOptions{Format: "webm", TargetSizeBytes: &ten}, true},
		{"with crf", models.VideoConversionOptions{Format: "mp4", CRF: &crf, TargetSizeBytes: &ten}, false},
		{"with bitrate", models.VideoConversionOptions{Format: "mp4", VideoBitrateKbps: &kbps, TargetSizeBytes: &ten}, false},
		{"gif", models.VideoConversionOptions{Format: "gif", TargetSizeBytes: &ten}, false},
		{"av1", models.VideoConversionOptions{Format: "mp4", VideoCodec: "av1", TargetSizeBytes: &ten}, false},
		{"none", models.VideoConversionOptions{Format: "gif", CRF: &crf}, true},
	}
	for _, c := range cases {
		if err := validateVideoTargetSize(&c.o); (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok=%v", c.name, err, c.ok)
		}
	}
	tiny := MinVideoTargetBytes - 1
	if err := validateVideoTargetSize(&models.VideoConversionOptions{Format: "mp4", TargetSizeBytes: &tiny}); err == nil {
		t.Error("a target under the minimum must be refused")
	}
}

// PrecheckVideoTarget: the handler's early refusal from a probe report.
func TestPrecheckVideoTarget(t *testing.T) {
	long := &validation.ProbeReport{DurationSeconds: 600, Width: 1920, Height: 1080, FPS: 30, HasVideo: true, HasAudio: true}
	err := PrecheckVideoTarget(map[string]interface{}{"format": "mp4", "targetSizeBytes": float64(5 * mb)}, long)
	var small *TargetTooSmallError
	if !errors.As(err, &small) {
		t.Fatalf("10 minutes into 5 MB: got %v", err)
	}
	// Trim shortens the output, so the same target may fit.
	trimmed := map[string]interface{}{"format": "mp4", "targetSizeBytes": float64(5 * mb), "trim": map[string]interface{}{"startTime": float64(0), "endTime": float64(60)}}
	if err := PrecheckVideoTarget(trimmed, long); err != nil {
		t.Errorf("a 60 s trim into 5 MB should plan: %v", err)
	}
	// Removing the audio lowers the floor.
	if err := PrecheckVideoTarget(map[string]interface{}{"format": "mp4", "targetSizeBytes": float64(small.MinimumBytes)}, long); err != nil {
		t.Errorf("the suggested minimum must pass: %v", err)
	}
	// No target: nothing to check. No probe: options only.
	if err := PrecheckVideoTarget(map[string]interface{}{"format": "mp4"}, long); err != nil {
		t.Errorf("no target: %v", err)
	}
	if err := PrecheckVideoTarget(map[string]interface{}{"format": "mp4", "targetSizeBytes": float64(5 * mb)}, nil); err != nil {
		t.Errorf("no probe: %v", err)
	}
	if err := PrecheckVideoTarget(map[string]interface{}{"format": "mp4", "crf": float64(23), "targetSizeBytes": float64(5 * mb)}, nil); err == nil {
		t.Error("crf beside a target must be refused before the probe matters")
	}
}

// A real photo lands under its target in at most seven encodes, as JPG and
// WebP; PNG is refused.
func TestConvertImageToTarget(t *testing.T) {
	needTools(t, "convert")
	dir := t.TempDir()
	src := filepath.Join(dir, "photo.png")
	if out, err := exec.Command("convert", "-size", "1600x1200", "plasma:fractal", "+noise", "Gaussian", src).CombinedOutput(); err != nil {
		t.Skipf("cannot generate an image: %v: %s", err, out)
	}
	for _, format := range []string{"jpg", "webp"} {
		for _, target := range []int64{200 * 1000, 30 * 1000} {
			out := filepath.Join(t.TempDir(), "out."+format)
			job := &models.ConversionJob{ID: "img", OriginalFile: models.OriginalFileInfo{Type: "image/png"},
				Options: map[string]interface{}{"format": format, "quality": float64(85), "filter": "none", "targetSizeBytes": float64(target)}}
			if err := targetTestConverter(t).ConvertFile(job, src, out); err != nil {
				if strings.Contains(err.Error(), "no encode delegate") || strings.Contains(err.Error(), "NoEncodeDelegate") {
					t.Skipf("%s delegate missing: %v", format, err)
				}
				t.Fatalf("%s to %d: %v", format, target, err)
			}
			info, err := os.Stat(out)
			if err != nil {
				t.Fatalf("%s to %d: no output", format, target)
			}
			if info.Size() > target {
				t.Errorf("%s to %d: %d bytes over the target", format, target, info.Size())
			}
			left, _ := filepath.Glob(filepath.Join(filepath.Dir(out), ".target_*"))
			if len(left) > 0 {
				t.Errorf("%s to %d: trial files left behind: %v", format, target, left)
			}
		}
	}
	png := &models.ConversionJob{ID: "png", OriginalFile: models.OriginalFileInfo{Type: "image/png"},
		Options: map[string]interface{}{"format": "png", "quality": float64(85), "filter": "none", "targetSizeBytes": float64(100000)}}
	if err := targetTestConverter(t).ConvertFile(png, src, filepath.Join(dir, "out.png")); err == nil || !strings.Contains(err.Error(), "JPG or WebP") {
		t.Errorf("PNG with a target must be refused, got %v", err)
	}
}
