package services

// The ffmpeg and ImageMagick halves of compress-to-a-target-size (MM185); the
// arithmetic lives in target_size.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/validation"
)

// TargetSizeOf reads options.targetSizeBytes from a raw options map (JSON
// numbers arrive as float64). ok=false when absent.
func TargetSizeOf(options map[string]interface{}) (int64, bool) {
	if options == nil {
		return 0, false
	}
	switch v := options["targetSizeBytes"].(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	}
	return 0, false
}

// validateVideoTargetSize is the request rule: in bounds, no fixed quality
// number or bitrate beside it, a container and codec the two-pass path
// supports, and none of the pipelines that bypass it (AI, GIF).
func validateVideoTargetSize(o *models.VideoConversionOptions) error {
	if o.TargetSizeBytes == nil {
		return nil
	}
	t := *o.TargetSizeBytes
	if t < MinVideoTargetBytes || t > MaxVideoTargetBytes {
		return fmt.Errorf("targetSizeBytes must be between %d and %d, got %d", MinVideoTargetBytes, MaxVideoTargetBytes, t)
	}
	if o.CRF != nil || o.VideoBitrateKbps != nil {
		return fmt.Errorf("targetSizeBytes cannot be combined with crf or videoBitrateKbps")
	}
	if o.AI != nil && o.AI.Enabled && isActiveAIOp(o.AI.Operation) {
		return fmt.Errorf("targetSizeBytes cannot be combined with an AI video operation")
	}
	if _, err := targetVideoCodec(o.Format, o.VideoCodec); err != nil {
		return err
	}
	return nil
}

// validateImageTargetSize: in bounds, JPG or WebP, and none of the pipelines
// that bypass the ImageMagick chain.
func validateImageTargetSize(o *models.ImageConversionOptions) error {
	if o.TargetSizeBytes == nil {
		return nil
	}
	t := *o.TargetSizeBytes
	if t < MinImageTargetBytes || t > MaxImageTargetBytes {
		return fmt.Errorf("targetSizeBytes must be between %d and %d, got %d", MinImageTargetBytes, MaxImageTargetBytes, t)
	}
	if !imageTargetFormat(o.Format) {
		return fmt.Errorf("a target size works with JPG or WebP output (PNG is lossless), not %s", strings.ToUpper(o.Format))
	}
	if o.AI != nil && o.AI.Enabled && isActiveAIOp(o.AI.Operation) {
		return fmt.Errorf("targetSizeBytes cannot be combined with an AI image operation")
	}
	return nil
}

// PrecheckVideoTarget runs the early refusal in the upload handler, before
// any encoding: the options must be valid for a target and the target large
// enough for the video's length. A nil report (the probe failed) skips the
// length check; the converter plans again with its own probe.
func PrecheckVideoTarget(options map[string]interface{}, report *validation.ProbeReport) error {
	target, ok := TargetSizeOf(options)
	if !ok {
		return nil
	}
	o, err := decodeVideoOptions(options)
	if err != nil {
		return err
	}
	if err := validateVideoTargetSize(o); err != nil {
		return err
	}
	if report == nil || report.DurationSeconds <= 0 {
		return nil
	}
	_, err = PlanVideoTarget(targetInputFor(o, target, report))
	return err
}

// PrecheckImageTarget is the image half of the early refusal: the options
// must be valid for a target (JPG or WebP, in bounds).
func PrecheckImageTarget(options map[string]interface{}) error {
	if _, ok := TargetSizeOf(options); !ok {
		return nil
	}
	raw, _ := json.Marshal(options)
	var o models.ImageConversionOptions
	if err := json.Unmarshal(raw, &o); err != nil {
		return fmt.Errorf("invalid image options: %v", err)
	}
	return validateImageTargetSize(&o)
}

func decodeVideoOptions(options map[string]interface{}) (*models.VideoConversionOptions, error) {
	raw, _ := json.Marshal(options)
	var o models.VideoConversionOptions
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil, fmt.Errorf("invalid video options: %v", err)
	}
	return &o, nil
}

// targetInputFor builds the planner's input from the options and a probe:
// the output length after trim and speed, the frame size after the
// visitor's own resize, the output frame rate.
func targetInputFor(o *models.VideoConversionOptions, target int64, p *validation.ProbeReport) VideoTargetInput {
	duration := p.DurationSeconds
	if o.Trim != nil && o.Trim.EndTime > o.Trim.StartTime {
		end := math.Min(o.Trim.EndTime, duration)
		if end <= o.Trim.StartTime {
			end = o.Trim.EndTime
		}
		duration = end - o.Trim.StartTime
	}
	if o.Speed > 0 && o.Speed != 1 {
		duration /= o.Speed
	}
	w, h := p.Width, p.Height
	switch {
	case o.Width != nil && o.Height != nil:
		w, h = *o.Width, *o.Height
	case o.Height != nil && h > 0:
		w, h = int(float64(w)*float64(*o.Height)/float64(h)), *o.Height
	case o.Width != nil && w > 0:
		w, h = *o.Width, int(float64(h)*float64(*o.Width)/float64(w))
	}
	fps := p.FPS
	if o.Temporal != nil && o.Temporal.FrameRate != nil && o.Temporal.FrameRate.Target != nil {
		fps = float64(*o.Temporal.FrameRate.Target)
	}
	codec, _ := targetVideoCodec(o.Format, o.VideoCodec)
	return VideoTargetInput{
		TargetBytes:     target,
		DurationSeconds: duration,
		Width:           w,
		Height:          h,
		FPS:             fps,
		HasAudio:        p.HasAudio && !o.StripAudio,
		Codec:           codec,
	}
}

// encodeVideoToTarget runs the two-pass encode. prefix is the command the
// caller built so far: the input, trim, and (when any) the -vf filter chain
// and -af audio filter. The planned scale joins the -vf chain.
func (c *Converter) encodeVideoToTarget(job *models.ConversionJob, o *models.VideoConversionOptions, inputPath, outputPath string, prefix []string) error {
	report, err := validation.Probe(context.Background(), "ffprobe", inputPath, c.commandTimeout())
	if err != nil || report == nil || report.DurationSeconds <= 0 {
		return fmt.Errorf("could not read the video's length, so it cannot be compressed to a target size")
	}
	in := targetInputFor(o, *o.TargetSizeBytes, report)
	plan, err := PlanVideoTarget(in)
	if err != nil {
		return err
	}
	webmVP9 := false
	if o.Format == "webm" {
		webmVP9 = ffmpegSupportsWebMVP9()
	}
	passDir := filepath.Join(filepath.Dir(outputPath), ".twopass")
	if err := os.MkdirAll(passDir, 0o755); err != nil {
		return fmt.Errorf("prepare two-pass log: %v", err)
	}
	defer os.RemoveAll(passDir)
	passlog := filepath.Join(passDir, "pass")

	encode := func(p VideoTargetPlan) (int64, error) {
		base := withTargetScale(prefix, p.ShortSide)
		pass1 := append(append([]string{}, base...), targetPassArgs(o.Format, in.Codec, webmVP9, o.Preset, p, 1, passlog)...)
		pass1 = append(pass1, "-f", "null", "-y", os.DevNull)
		if err := c.runFFmpegWithProgress(job.ID, "ffmpeg", pass1...); err != nil {
			return 0, err
		}
		pass2 := append(append([]string{}, base...), targetPassArgs(o.Format, in.Codec, webmVP9, o.Preset, p, 2, passlog)...)
		pass2 = append(pass2, metadataStripArgs(o.MetadataMode)...)
		pass2 = append(pass2, "-y", outputPath)
		if err := c.runFFmpegWithProgress(job.ID, "ffmpeg", pass2...); err != nil {
			return 0, err
		}
		stripAVContainerMetadata(job.ID, o.MetadataMode, outputPath)
		info, err := os.Stat(outputPath)
		if err != nil {
			return 0, err
		}
		return info.Size(), nil
	}
	fmt.Printf("[DEBUG] Target size plan for job %s: %+v (input %+v)\n", job.ID, plan, in)
	if _, _, err := EncodeToTarget(plan, in, encode); err != nil {
		var missed *TargetMissedError
		if errors.As(err, &missed) {
			// Never leave a result larger than the target behind.
			_ = os.Remove(outputPath)
		}
		return err
	}
	return nil
}

// withTargetScale returns a copy of the command prefix with the planned
// short-side scale appended to its -vf chain (or a new -vf).
func withTargetScale(prefix []string, shortSide int) []string {
	out := append([]string{}, prefix...)
	scale := targetScaleFilter(shortSide)
	if scale == "" {
		return out
	}
	for i := 0; i < len(out)-1; i++ {
		if out[i] == "-vf" {
			out[i+1] = out[i+1] + "," + scale
			return out
		}
	}
	return append(out, "-vf", scale)
}

func (c *Converter) commandTimeout() time.Duration {
	if c.cfg != nil && c.cfg.CommandTimeout > 0 {
		return c.cfg.CommandTimeout
	}
	return 0
}

// encodeImageToTarget searches the quality, then the dimensions, until the
// image (with its metadata handled) is at or under the target, in at most
// MaxImageTargetEncodes encodes. args is the ImageMagick chain so far,
// without -quality and without the output path. Each trial writes a temp
// file beside the output; the best one becomes the output.
func (c *Converter) encodeImageToTarget(job *models.ConversionJob, o *models.ImageConversionOptions, inputPath, outputPath string, args []string) error {
	target := *o.TargetSizeBytes
	dir := filepath.Dir(outputPath)
	ext := filepath.Ext(outputPath)
	trialPath := func(tr ImageTrial) string {
		return filepath.Join(dir, fmt.Sprintf(".target_q%d_s%d%s", tr.Quality, int(math.Round(tr.Scale*10000)), ext))
	}
	var trials []string
	defer func() {
		for _, p := range trials {
			_ = os.Remove(p)
		}
	}()
	step := 0
	encode := func(tr ImageTrial) (int64, error) {
		step++
		if c.jobManager != nil {
			c.jobManager.SendProgressUpdate(job.ID, 30+step*60/MaxImageTargetEncodes)
		}
		path := trialPath(tr)
		trials = append(trials, path)
		trialArgs := append([]string{}, args...)
		if tr.Scale < 1 {
			trialArgs = append(trialArgs, "-resize", strconv.FormatFloat(tr.Scale*100, 'f', 2, 64)+"%")
		}
		trialArgs = append(trialArgs, "-quality", strconv.Itoa(tr.Quality), path)
		if err := c.runImageMagickWithProgress(job.ID, "convert", trialArgs...); err != nil {
			return 0, fmt.Errorf("ImageMagick conversion failed: %v", err)
		}
		// The size that counts is the file the visitor downloads, metadata included.
		if err := applyImageMetadataOptions(inputPath, path, o); err != nil {
			return 0, fmt.Errorf("image metadata update failed: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			return 0, err
		}
		return info.Size(), nil
	}
	best, size, n, err := SearchImageTarget(target, encode)
	fmt.Printf("[DEBUG] Target size search for job %s: %d encodes, kept %+v at %d bytes (target %d)\n", job.ID, n, best, size, target)
	if err != nil {
		return err
	}
	if err := os.Rename(trialPath(best), outputPath); err != nil {
		return fmt.Errorf("keep the image under the target: %v", err)
	}
	if c.jobManager != nil {
		c.jobManager.SendProgressUpdate(job.ID, 100)
	}
	return nil
}
