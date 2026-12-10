package services

// Compress to a target size (MM185). A visitor says how big the result may be
// (`targetSizeBytes` on a video or image conversion) and the API plans the
// encode to land under it:
//
//   - Video: two-pass encoding at a planned average bitrate (H.264, H.265, VP9).
//     The budget is the target less a safety margin, the container's own
//     overhead and the audio; the audio steps down at small targets; the
//     resolution steps down (keep, 1080, 720, 480 on the short side) when the
//     bitrate per pixel is too low. If the encode still lands over the target it
//     is retried once with a scaled bitrate; if that is still over, the job
//     fails with a plain message (and the failed job refunds its allowance).
//   - Images (JPG, WebP): a search over the quality setting, then the
//     dimensions, in at most seven encodes.
//
// THE RESULT IS NEVER LARGER THAN THE TARGET: a video over it after the retry
// is deleted and the job fails; an image trial over it is never kept.
//
// The arithmetic here is pure so it can be tested without ffmpeg.

import (
	"fmt"
	"math"
	"strings"
)

// Bounds on targetSizeBytes (the request is refused outside them).
const (
	MinVideoTargetBytes int64 = 100 * 1000
	MaxVideoTargetBytes int64 = 50 * 1000 * 1000 * 1000
	MinImageTargetBytes int64 = 1000
	MaxImageTargetBytes int64 = 100 * 1000 * 1000
)

// Video planning constants.
const (
	// targetMarginFraction is kept free for rate-control drift: a two-pass
	// encode lands close to its average bitrate, not on it.
	targetMarginFraction = 0.04
	// targetFixedOverheadBytes is the container's header and index floor.
	targetFixedOverheadBytes = 64 * 1024
	// Per-frame and per-audio-packet index cost in MP4/WebM (sample size,
	// timing and offset tables), so a long video does not overshoot.
	targetIndexBytesPerVideoFrame  = 16
	targetIndexBytesPerAudioSecond = 400
	// minTargetVideoKbps is the lowest video bitrate worth producing; below
	// it the job is refused with the smallest size that would work.
	minTargetVideoKbps = 100
	// minTargetAudioKbps is the lowest audio step.
	minTargetAudioKbps = 32
	// defaultTargetFPS is assumed when the probe has no frame rate.
	defaultTargetFPS = 30.0
	// retryHeadroom aims the retry a little under the measured overshoot.
	retryHeadroom = 0.97
)

// targetAudioSteps: the audio bitrate for a total bitrate (kbps), highest
// first. Audio gives way first as the target shrinks.
var targetAudioSteps = []struct{ minTotalKbps, audioKbps int }{
	{2000, 128},
	{1000, 96},
	{500, 64},
	{250, 48},
	{0, minTargetAudioKbps},
}

// targetRungs are the short-side heights the resolution steps down through.
var targetRungs = []int{1080, 720, 480}

// minBitsPerPixel is the bits per pixel per frame under which the planner
// steps the resolution down. H.265 and VP9 need less than H.264.
func minBitsPerPixel(codec string) float64 {
	switch codec {
	case "h265", "vp9":
		return 0.035
	default:
		return 0.05
	}
}

// VideoTargetInput is what the planner needs to know about one encode.
type VideoTargetInput struct {
	TargetBytes int64
	// DurationSeconds is the OUTPUT length (after trim and speed).
	DurationSeconds float64
	// Width and Height are the frame size going into the encoder before any
	// step-down (after the visitor's own resize). Orientation does not matter.
	Width, Height int
	FPS           float64
	// HasAudio is true when the output keeps an audio track.
	HasAudio bool
	// Codec is h264, h265 or vp9.
	Codec string
}

// VideoTargetPlan is one planned two-pass encode.
type VideoTargetPlan struct {
	VideoKbps int
	AudioKbps int // 0 = no audio track
	// ShortSide is the short-side height to scale to; 0 = keep the size.
	ShortSide int
}

// TargetTooSmallError refuses a target below what the video's length allows.
type TargetTooSmallError struct {
	TargetBytes  int64
	MinimumBytes int64
}

func (e *TargetTooSmallError) Error() string {
	return fmt.Sprintf("The smallest this video can be made is about %s. Pick a larger size or trim the video.", describeMegabytes(e.MinimumBytes))
}

// TargetMissedError fails a job whose encode stayed over the target after the retry.
type TargetMissedError struct {
	TargetBytes int64
	ResultBytes int64
}

func (e *TargetMissedError) Error() string {
	return fmt.Sprintf("Could not get this file under %s. Try a larger size or trim the video.", describeMegabytes(e.TargetBytes))
}

// TargetImageMissedError fails an image job no trial could fit.
type TargetImageMissedError struct {
	TargetBytes int64
}

func (e *TargetImageMissedError) Error() string {
	return fmt.Sprintf("Could not get this image under %s. Try a larger size.", describeKilobytes(e.TargetBytes))
}

// describeMegabytes renders bytes as decimal megabytes with one decimal,
// rounded UP so a "smallest possible" figure is never an under-estimate.
func describeMegabytes(b int64) string {
	mb := math.Ceil(float64(b)/100000) / 10
	return fmt.Sprintf("%.1f MB", mb)
}

func describeKilobytes(b int64) string {
	return fmt.Sprintf("%d KB", int64(math.Ceil(float64(b)/1000)))
}

// targetOverheadBytes is the container cost the budget must leave room for.
func targetOverheadBytes(durationSeconds, fps float64, hasAudio bool) int64 {
	if fps <= 0 {
		fps = defaultTargetFPS
	}
	perSecond := fps * targetIndexBytesPerVideoFrame
	if hasAudio {
		perSecond += targetIndexBytesPerAudioSecond
	}
	return targetFixedOverheadBytes + int64(math.Ceil(durationSeconds*perSecond))
}

// targetBudgetBytes is what the streams may spend: the target less the safety
// margin and the container overhead.
func targetBudgetBytes(in VideoTargetInput) int64 {
	margin := int64(math.Ceil(float64(in.TargetBytes) * targetMarginFraction))
	return in.TargetBytes - margin - targetOverheadBytes(in.DurationSeconds, in.FPS, in.HasAudio)
}

// MinimumVideoTargetBytes is the smallest target that plans for a video of
// this length: the floor bitrates plus the overhead, grossed up by the margin.
func MinimumVideoTargetBytes(durationSeconds, fps float64, hasAudio bool) int64 {
	kbps := minTargetVideoKbps
	if hasAudio {
		kbps += minTargetAudioKbps
	}
	streams := float64(kbps) * 1000 / 8 * durationSeconds
	total := (streams + float64(targetOverheadBytes(durationSeconds, fps, hasAudio))) / (1 - targetMarginFraction)
	return int64(math.Ceil(total))
}

// PlanVideoTarget turns a target into bitrates and a size. It refuses (with
// the smallest size that would work) when the target cannot be met.
func PlanVideoTarget(in VideoTargetInput) (VideoTargetPlan, error) {
	if in.DurationSeconds <= 0 {
		return VideoTargetPlan{}, fmt.Errorf("the video's length could not be read, so a target size cannot be planned")
	}
	minimum := MinimumVideoTargetBytes(in.DurationSeconds, in.FPS, in.HasAudio)
	if in.TargetBytes < minimum {
		return VideoTargetPlan{}, &TargetTooSmallError{TargetBytes: in.TargetBytes, MinimumBytes: minimum}
	}
	totalKbps := int(float64(targetBudgetBytes(in)) * 8 / 1000 / in.DurationSeconds)

	plan := VideoTargetPlan{}
	if in.HasAudio {
		for _, step := range targetAudioSteps {
			if totalKbps >= step.minTotalKbps {
				plan.AudioKbps = step.audioKbps
				break
			}
		}
	}
	plan.VideoKbps = totalKbps - plan.AudioKbps
	if plan.VideoKbps < minTargetVideoKbps {
		// Rounding at the boundary: the minimum check above guarantees the
		// floor is affordable.
		plan.VideoKbps = minTargetVideoKbps
	}
	plan.ShortSide = targetShortSide(in, plan.VideoKbps)
	return plan, nil
}

// targetShortSide picks the resolution rung: the source size when its bits
// per pixel are enough, else the highest rung below it that is, else 480.
// Never upscales: a source already at or under a rung keeps its size.
func targetShortSide(in VideoTargetInput, videoKbps int) int {
	w, h := in.Width, in.Height
	if w <= 0 || h <= 0 {
		return 0 // size unknown: keep it
	}
	short, long := w, h
	if short > long {
		short, long = long, short
	}
	fps := in.FPS
	if fps <= 0 {
		fps = defaultTargetFPS
	}
	threshold := minBitsPerPixel(in.Codec)
	bpp := func(s int) float64 {
		pixels := float64(s) * float64(s) * float64(long) / float64(short)
		return float64(videoKbps) * 1000 / (pixels * fps)
	}
	if bpp(short) >= threshold {
		return 0
	}
	lowest := 0
	for _, rung := range targetRungs {
		if rung >= short {
			continue
		}
		lowest = rung
		if bpp(rung) >= threshold {
			return rung
		}
	}
	return lowest // 0 when the source is already at or under every rung
}

// RetryPlan scales the video bitrate for the one retry after an encode
// landed at resultBytes over the target. ok=false when the floor is reached
// and a retry could not be smaller.
func RetryPlan(plan VideoTargetPlan, in VideoTargetInput, resultBytes int64) (VideoTargetPlan, bool) {
	if resultBytes <= 0 || plan.VideoKbps <= minTargetVideoKbps {
		return plan, false
	}
	audioBytes := float64(plan.AudioKbps) * 1000 / 8 * in.DurationSeconds
	fixed := float64(targetOverheadBytes(in.DurationSeconds, in.FPS, in.HasAudio))
	videoNow := float64(resultBytes) - audioBytes - fixed
	videoRoom := float64(targetBudgetBytes(in)) - audioBytes
	next := plan
	if videoNow <= 0 || videoRoom <= 0 {
		next.VideoKbps = minTargetVideoKbps
	} else {
		next.VideoKbps = int(float64(plan.VideoKbps) * videoRoom / videoNow * retryHeadroom)
	}
	if next.VideoKbps >= plan.VideoKbps {
		next.VideoKbps = int(float64(plan.VideoKbps) * float64(in.TargetBytes) / float64(resultBytes) * retryHeadroom)
	}
	if next.VideoKbps < minTargetVideoKbps {
		next.VideoKbps = minTargetVideoKbps
	}
	return next, next.VideoKbps < plan.VideoKbps
}

// EncodeToTarget runs encode with the plan, and once more with a scaled plan
// when the first result is over the target. It returns the plan that fit and
// its size, or a *TargetMissedError. encode must leave its result in place
// for the caller to keep or delete.
func EncodeToTarget(plan VideoTargetPlan, in VideoTargetInput, encode func(VideoTargetPlan) (int64, error)) (VideoTargetPlan, int64, error) {
	size, err := encode(plan)
	if err != nil {
		return plan, 0, err
	}
	if size <= in.TargetBytes {
		return plan, size, nil
	}
	next, ok := RetryPlan(plan, in, size)
	if !ok {
		return plan, size, &TargetMissedError{TargetBytes: in.TargetBytes, ResultBytes: size}
	}
	size, err = encode(next)
	if err != nil {
		return next, 0, err
	}
	if size > in.TargetBytes {
		return next, size, &TargetMissedError{TargetBytes: in.TargetBytes, ResultBytes: size}
	}
	return next, size, nil
}

// targetScaleFilter scales the SHORT side to s with an even long side. An
// expression rather than numbers: ffmpeg autorotates phone video before the
// filter, so the probed (coded) width and height may be the other way round.
func targetScaleFilter(s int) string {
	if s <= 0 {
		return ""
	}
	return fmt.Sprintf("scale=w='if(gte(iw,ih),-2,%d)':h='if(gte(iw,ih),%d,-2)'", s, s)
}

// targetVideoCodec resolves the encoder family a target-size job uses for a
// container and requested codec: h264, h265 or vp9. An error names what is
// not supported.
func targetVideoCodec(format, codec string) (string, error) {
	switch format {
	case "webm":
		if codec == "" || codec == "vp9" {
			return "vp9", nil
		}
	case "mp4", "mov", "mkv":
		switch codec {
		case "", "h264":
			return "h264", nil
		case "h265":
			return "h265", nil
		case "vp9":
			if format == "mkv" {
				return "vp9", nil
			}
		}
	default:
		return "", fmt.Errorf("a target size works with MP4, MOV, MKV or WebM output, not %s", strings.ToUpper(format))
	}
	return "", fmt.Errorf("a target size works with H.264, H.265 or VP9, not %s in %s", codec, strings.ToUpper(format))
}

// targetPassArgs are the codec flags for one pass of a two-pass encode.
// pass is 1 or 2; passlog is the stats file prefix (unique per job). Pass 1
// writes no audio and no file (the caller adds `-an -f null`); pass 2 adds
// the audio and the container flags.
func targetPassArgs(format, codec string, webmVP9 bool, preset string, plan VideoTargetPlan, pass int, passlog string) []string {
	bitrate := fmt.Sprintf("%dk", plan.VideoKbps)
	var args []string
	switch codec {
	case "h265":
		args = []string{"-c:v", "libx265", "-b:v", bitrate, "-pix_fmt", "yuv420p",
			"-x265-params", fmt.Sprintf("pass=%d:stats=%s:log-level=error", pass, passlog)}
		if preset != "" {
			args = append(args, "-preset", preset)
		}
		if format == "mp4" || format == "mov" {
			args = append(args, "-tag:v", "hvc1")
		}
	case "vp9":
		encoder := "libvpx-vp9"
		if format == "webm" && !webmVP9 {
			encoder = "libvpx" // VP8 when this ffmpeg build lacks VP9 (same rate control)
		}
		cpuUsed := "2"
		if pass == 1 {
			cpuUsed = "4"
		}
		args = []string{"-c:v", encoder, "-b:v", bitrate, "-pass", fmt.Sprint(pass), "-passlogfile", passlog,
			"-deadline", "good", "-cpu-used", cpuUsed}
		if encoder == "libvpx-vp9" {
			args = append(args, "-row-mt", "1")
		}
	default: // h264
		args = []string{"-c:v", "libx264", "-b:v", bitrate, "-pix_fmt", "yuv420p",
			"-pass", fmt.Sprint(pass), "-passlogfile", passlog}
		if preset != "" {
			args = append(args, "-preset", preset)
		}
	}
	if pass == 1 {
		return append(args, "-an")
	}
	if plan.AudioKbps <= 0 {
		args = append(args, "-an")
	} else {
		audio := "aac"
		if format == "webm" {
			audio = "libopus"
			if !webmVP9 {
				audio = "libvorbis"
			}
		}
		args = append(args, "-c:a", audio, "-b:a", fmt.Sprintf("%dk", plan.AudioKbps))
	}
	if format == "mp4" || format == "mov" {
		args = append(args, "-movflags", "+faststart")
	}
	return args
}

// --- Images ----------------------------------------------------------------

// Image search constants.
const (
	MaxImageTargetEncodes = 7
	imageQualityHigh      = 92
	imageQualityLow       = 20
	// imageScaleHeadroom aims a dimension step a little under the estimate
	// (size grows roughly with the pixel count at a fixed quality).
	imageScaleHeadroom = 0.92
	minImageScale      = 0.02
)

// ImageTrial is one encode the search asks for: a quality and a linear
// scale (1 = the size the rest of the pipeline produced).
type ImageTrial struct {
	Quality int
	Scale   float64
}

// SearchImageTarget finds the best trial under target in at most
// MaxImageTargetEncodes encodes: the highest quality at full size when
// quality alone can reach the target, else the largest size (at the low
// quality, then the highest quality that size allows). encode returns the
// size of the trial's file (after metadata). The returned trial is the
// one to keep; ok=false when nothing fit. Encodes is the number made.
func SearchImageTarget(target int64, encode func(ImageTrial) (int64, error)) (best ImageTrial, bestSize int64, encodes int, err error) {
	found := false
	try := func(tr ImageTrial) (int64, bool, error) {
		encodes++
		size, e := encode(tr)
		if e != nil {
			return 0, false, e
		}
		fits := size <= target
		if fits && (!found || better(tr, best)) {
			best, bestSize, found = tr, size, true
		}
		return size, fits, nil
	}
	left := func() int { return MaxImageTargetEncodes - encodes }

	// 1. Highest quality, full size.
	if _, fits, e := try(ImageTrial{Quality: imageQualityHigh, Scale: 1}); e != nil || fits {
		return finish(best, bestSize, encodes, found, target, e)
	}
	// 2. Lowest quality, full size.
	lowSize, fits, e := try(ImageTrial{Quality: imageQualityLow, Scale: 1})
	if e != nil {
		return finish(best, bestSize, encodes, found, target, e)
	}
	if fits {
		// Quality alone reaches it: binary search between the two.
		lo, hi := imageQualityLow, imageQualityHigh
		for left() > 0 && hi-lo > 1 {
			mid := (lo + hi) / 2
			_, ok, e := try(ImageTrial{Quality: mid, Scale: 1})
			if e != nil {
				return finish(best, bestSize, encodes, found, target, e)
			}
			if ok {
				lo = mid
			} else {
				hi = mid
			}
		}
		return finish(best, bestSize, encodes, found, target, nil)
	}
	// 3. Step the dimensions down at the low quality until a size fits.
	scale, size := 1.0, lowSize
	for left() > 0 && !found {
		scale *= math.Sqrt(float64(target)/float64(size)) * imageScaleHeadroom
		if scale < minImageScale {
			scale = minImageScale
		}
		s, _, e := try(ImageTrial{Quality: imageQualityLow, Scale: scale})
		if e != nil {
			return finish(best, bestSize, encodes, found, target, e)
		}
		size = s
		if scale == minImageScale {
			break
		}
	}
	// 4. With what is left, raise the quality at the size that fit.
	if found {
		lo, hi := imageQualityLow, imageQualityHigh
		for left() > 0 && hi-lo > 1 {
			mid := (lo + hi) / 2
			_, ok, e := try(ImageTrial{Quality: mid, Scale: best.Scale})
			if e != nil {
				return finish(best, bestSize, encodes, found, target, e)
			}
			if ok {
				lo = mid
			} else {
				hi = mid
			}
		}
	}
	return finish(best, bestSize, encodes, found, target, nil)
}

// better prefers the larger image, then the higher quality.
func better(a, b ImageTrial) bool {
	if a.Scale != b.Scale {
		return a.Scale > b.Scale
	}
	return a.Quality > b.Quality
}

func finish(best ImageTrial, size int64, encodes int, found bool, target int64, err error) (ImageTrial, int64, int, error) {
	if err != nil {
		return best, size, encodes, err
	}
	if !found {
		return best, 0, encodes, &TargetImageMissedError{TargetBytes: target}
	}
	return best, size, encodes, nil
}

// imageTargetFormat reports whether a target size is offered for an image
// output: JPG and WebP only (PNG is lossless; the UI says to pick JPG or WebP).
func imageTargetFormat(format string) bool {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "jpg", "jpeg", "webp":
		return true
	}
	return false
}
