package services

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/cmdaudit"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// MM236: longer clips and the long-video mode.
//
// A clip that fits in one part (RESTORE_CHUNK_FRAMES, by default the old
// 450-frame cap) takes the old single-pass path unchanged. A longer clip is
// extracted with a key frame every chunk frames, split losslessly into parts
// at those key frames (-c copy), and each model runs part by part: extract
// the part's PNGs, run the model under its own GPU slot and timeout, encode
// the part without audio, delete the PNGs. The encoded parts are joined with
// the concat demuxer (-c:v copy) and the reference clip's audio is muxed in.
// The disk holds one part's frames at a time, and the GPU is free between
// parts for other work.

// restorePart is one losslessly split piece of the reference clip.
type restorePart struct {
	Path   string
	Frames int
}

// restoreModeOf is the request's mode, compare when unset.
func restoreModeOf(req RestoreRequest) string {
	if req.Mode == "" {
		return models.RestoreModeCompare
	}
	return req.Mode
}

// restorePartCount is the manifest's part count (1 = the whole clip at once).
func restorePartCount(multiPart bool, parts []restorePart) int {
	if !multiPart || len(parts) == 0 {
		return 1
	}
	return len(parts)
}

// requestFrameCap is the frame budget for this run: the plan's cap from the
// handler, or the operator cap when none was set.
func (s *RestoreService) requestFrameCap(req RestoreRequest) int {
	if req.FrameCap > 0 {
		return req.FrameCap
	}
	return s.cfg.RestoreMaxFrames
}

// chunkFrames is the part size in frames.
func (s *RestoreService) chunkFrames() int {
	if s.cfg.RestoreChunkFrames > 0 {
		return s.cfg.RestoreChunkFrames
	}
	if s.cfg.RestoreMaxFrames > 0 {
		return s.cfg.RestoreMaxFrames
	}
	return 450
}

// restoreEstimatedFrames is the frame count the deadline is sized for: the
// window at the operator's frames-per-second basis, never above the cap.
func (s *RestoreService) restoreEstimatedFrames(req RestoreRequest) int {
	window := req.ClipEndSeconds - req.ClipStartSeconds
	if window <= 0 {
		return 0
	}
	frames := int(math.Ceil(window * s.cfg.RestoreFramesPerSecondBasis()))
	if limit := s.requestFrameCap(req); limit > 0 && frames > limit {
		frames = limit
	}
	return frames
}

// restoreJobDeadline is the whole job's deadline, queue wait included. A run
// that fits in one part keeps the old CommandTimeout; a longer one gets twice
// its estimated GPU time on top, so a ten-minute run is not cut off by a
// deadline sized for fifteen seconds.
func (s *RestoreService) restoreJobDeadline(req RestoreRequest) time.Duration {
	base := s.cfg.CommandTimeout
	if base <= 0 {
		base = 6 * time.Hour
	}
	frames := s.restoreEstimatedFrames(req)
	if frames <= s.chunkFrames() {
		return base
	}
	perFrame := 0.0
	for _, id := range req.Models {
		perFrame += s.cfg.RestoreEstSecondsPerFrame[string(id)]
	}
	extra := time.Duration(2*perFrame*float64(frames)) * time.Second
	return base + extra
}

// restoreFreeBytes reports free space under dir (-1 when unknown). A
// variable so tests can pin it.
var restoreFreeBytes = func(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// diskGuard refuses a job when the output disk is below
// RESTORE_MIN_FREE_DISK_GB (0 = off). Returns the user-safe message, or "".
func (s *RestoreService) diskGuard() string {
	if s.cfg.RestoreMinFreeDiskGB <= 0 {
		return ""
	}
	free := restoreFreeBytes(s.cfg.OutputDir)
	if free < 0 {
		return "" // unknown: fail open, the per-part cleanup still bounds use
	}
	if free < int64(s.cfg.RestoreMinFreeDiskGB)<<30 {
		log.Printf("video-restore: refusing job, %d GB free under %s (minimum %d GB)", free>>30, s.cfg.OutputDir, s.cfg.RestoreMinFreeDiskGB)
		return "The server is short of space right now; try again later"
	}
	return ""
}

// buildRestoreClipArgsKeyed is buildRestoreClipArgs with a key frame forced
// every chunk frames, so the clip splits into parts losslessly.
func buildRestoreClipArgsKeyed(sourcePath string, startSeconds, windowSeconds float64, chunk int, outPath string) []string {
	args := buildRestoreClipArgs(sourcePath, startSeconds, windowSeconds, outPath)
	out := make([]string, 0, len(args)+2)
	out = append(out, args[:len(args)-1]...)
	out = append(out, "-force_key_frames", fmt.Sprintf("expr:eq(mod(n,%d),0)", chunk))
	return append(out, outPath)
}

// buildRestoreSplitArgs splits the keyed clip's video into parts of chunk
// frames each (stream copy). The list runs past maxFrames by one part so a
// clip slightly longer than the estimate still splits; anything beyond the
// list lands in the last part and is trimmed by the frame cap.
func buildRestoreSplitArgs(clipPath string, chunk, maxFrames int, pattern string) []string {
	if chunk <= 0 {
		chunk = 450
	}
	if maxFrames <= 0 {
		maxFrames = 64 * chunk
	}
	var marks []string
	for n := chunk; n < maxFrames+chunk; n += chunk {
		marks = append(marks, strconv.Itoa(n))
	}
	args := []string{"-y", "-i", clipPath, "-map", "0:v:0", "-c", "copy", "-f", "segment"}
	if len(marks) > 0 {
		args = append(args, "-segment_frames", strings.Join(marks, ","))
	}
	return append(args, "-reset_timestamps", "1", pattern)
}

// buildRestoreJoinArgs joins the encoded parts listed in listPath and muxes
// the reference clip's audio when it has any. No -shortest: the parts carry
// every frame, and -shortest drops the last one. maxSeconds > 0 cuts the
// output at the video's own length.
func buildRestoreJoinArgs(listPath, clipPath string, hasAudio bool, maxSeconds float64, outPath string) []string {
	args := []string{"-y", "-f", "concat", "-safe", "0", "-i", listPath}
	if hasAudio {
		args = append(args, "-i", clipPath, "-map", "0:v", "-map", "1:a?", "-c:a", "aac")
	} else {
		args = append(args, "-map", "0:v")
	}
	args = append(args, "-c:v", "copy")
	if maxSeconds > 0 {
		args = append(args, "-t", strconv.FormatFloat(maxSeconds, 'f', 3, 64))
	}
	return append(args, "-movflags", "+faststart", outPath)
}

// trimRestoreParts applies the frame cap across parts: the part that crosses
// it is shortened and later parts are dropped (their files deleted).
func trimRestoreParts(parts []restorePart, frameCap int) ([]restorePart, int) {
	total := 0
	for i, p := range parts {
		if frameCap > 0 && total+p.Frames > frameCap {
			keep := frameCap - total
			for _, extra := range parts[i+1:] {
				_ = os.Remove(extra.Path)
			}
			if keep <= 0 {
				_ = os.Remove(p.Path)
				return parts[:i], total
			}
			parts[i].Frames = keep
			return parts[:i+1], total + keep
		}
		total += p.Frames
	}
	return parts, total
}

// splitRestoreClip splits the keyed clip into parts and counts each part's
// frames. Returns the parts (after the frame cap) and the total frame count.
func (s *RestoreService) splitRestoreClip(ctx context.Context, req RestoreRequest, clipPath, partsDir string, chunk, frameCap int) ([]restorePart, int, error) {
	if err := os.MkdirAll(partsDir, 0o755); err != nil {
		return nil, 0, err
	}
	pattern := filepath.Join(partsDir, "%04d.mp4")
	if err := s.runRestoreFFmpeg(ctx, req, "split_parts", buildRestoreSplitArgs(clipPath, chunk, frameCap, pattern)); err != nil {
		return nil, 0, err
	}
	entries, err := os.ReadDir(partsDir)
	if err != nil {
		return nil, 0, err
	}
	var parts []restorePart
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".mp4") {
			continue
		}
		path := filepath.Join(partsDir, e.Name())
		n, err := s.countRestoreVideoFrames(ctx, req, path)
		if err != nil {
			return nil, 0, err
		}
		if n <= 0 {
			_ = os.Remove(path)
			continue
		}
		parts = append(parts, restorePart{Path: path, Frames: n})
	}
	parts, total := trimRestoreParts(parts, frameCap)
	return parts, total, nil
}

// countRestoreVideoFrames counts the video packets of a stream-copied part
// (one packet per frame for H.264).
func (s *RestoreService) countRestoreVideoFrames(ctx context.Context, req RestoreRequest, path string) (int, error) {
	res, err := s.runner.Run(ctx, cmdaudit.Spec{
		Tool:       "video_restore",
		Stage:      "count_frames",
		Executable: "ffprobe",
		Args: []string{"-v", "error", "-select_streams", "v:0", "-count_packets",
			"-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", path},
		RequestID: req.RequestID,
		JobID:     req.JobID,
	})
	if err != nil {
		return 0, fmt.Errorf("ffprobe count_frames failed (exit %d): %s", res.ExitCode, commandTail(res.Stderr, 500))
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.Split(strings.TrimSpace(res.Stdout), "\n")[0]))
	if err != nil {
		return 0, fmt.Errorf("ffprobe count_frames: unexpected output %q", commandTail(res.Stdout, 100))
	}
	return n, nil
}

// runRestoreModelParts runs one model over every part and joins the result.
// Any part failing fails the model (a video with a hole is not a result).
func (s *RestoreService) runRestoreModelParts(ctx context.Context, req RestoreRequest, run restoreModelRun, parts []restorePart) restoreModelOutcome {
	id := run.ID
	started := time.Now()
	outcome := restoreModelOutcome{ID: string(id), Group: models.RestoreModelGroup(id)}
	finishFailed := func(userMsg string, err error) restoreModelOutcome {
		if err != nil {
			log.Printf("video-restore job %s model %s: %s: %v", req.JobID, id, userMsg, err)
		} else {
			log.Printf("video-restore job %s model %s: %s", req.JobID, id, userMsg)
		}
		outcome.Status = "failed"
		outcome.Error = userMsg
		outcome.DurationSeconds = time.Since(started).Seconds()
		writeRestoreFailedMarker(filepath.Join(run.ResultsDir, string(id)), userMsg)
		return outcome
	}

	modelDir := filepath.Join(run.ResultsDir, string(id))
	modelWork := filepath.Join(run.WorkDir, "out", string(id))
	encodedDir := filepath.Join(modelWork, "encoded")
	for _, dir := range []string{modelDir, encodedDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return finishFailed("Could not prepare the model workspace", err)
		}
	}
	defer func() { _ = os.RemoveAll(modelWork) }()

	progress := s.modelProgressFunc(req.JobID, run)
	downscale := run.Scale == 2
	var list strings.Builder
	doneFrames := 0
	for i, part := range parts {
		label := fmt.Sprintf("part %d of %d", i+1, len(parts))
		inFrames := filepath.Join(modelWork, "in")
		outDir := filepath.Join(modelWork, "run")
		outFrames := filepath.Join(outDir, "frames")
		_ = os.RemoveAll(inFrames)
		_ = os.RemoveAll(outDir)
		for _, dir := range []string{inFrames, outFrames} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return finishFailed("Could not prepare the model workspace", err)
			}
		}
		extract := []string{"-y", "-i", part.Path, "-fps_mode", "passthrough", "-frames:v", strconv.Itoa(part.Frames), filepath.Join(inFrames, "%06d.png")}
		if err := s.runRestoreFFmpeg(ctx, req, "extract_frames_part", extract); err != nil {
			return finishFailed("Failed to extract frames from the selected clip", err)
		}
		inCount := countRestorePNGs(inFrames)
		if inCount == 0 {
			return finishFailed("Failed to extract frames from the selected clip", fmt.Errorf("%s: no frames", label))
		}
		base := doneFrames
		partProgress := func(done, _ int) { progress(base+done, run.FrameCount) }
		if msg, err := s.execRestoreModel(ctx, req, id, inFrames, outFrames, outDir, inCount, partProgress); err != nil {
			return finishFailed(msg, fmt.Errorf("%s: %w", label, err))
		}
		if outCount := countRestorePNGs(outFrames); outCount != inCount {
			return finishFailed("Model produced incomplete output", fmt.Errorf("%s: expected %d frames, found %d", label, inCount, outCount))
		}
		encoded := filepath.Join(encodedDir, fmt.Sprintf("%04d.mp4", i))
		if err := s.runRestoreFFmpeg(ctx, req, "stitch_"+string(id), buildRestoreStitchArgs(run.FPSFraction, outFrames, "", false, downscale, encoded)); err != nil {
			return finishFailed("Failed to encode the enhanced video", fmt.Errorf("%s: %w", label, err))
		}
		_ = os.RemoveAll(inFrames)
		_ = os.RemoveAll(outDir)
		fmt.Fprintf(&list, "file '%s'\n", encoded)
		doneFrames += inCount
		progress(doneFrames, run.FrameCount)
	}

	listPath := filepath.Join(modelWork, "parts.txt")
	if err := os.WriteFile(listPath, []byte(list.String()), 0o644); err != nil {
		return finishFailed("Failed to encode the enhanced video", err)
	}
	outName := fmt.Sprintf("%s_x%d.mp4", id, run.Scale)
	outPath := filepath.Join(modelDir, outName)
	// The parts carry exactly doneFrames frames; cutting the output at that
	// length keeps the audio from running past the video when the frame cap
	// trimmed the tail.
	maxSeconds := restoreFramesToSeconds(doneFrames, run.FPSFraction)
	if err := s.runRestoreFFmpeg(ctx, req, "join_"+string(id), buildRestoreJoinArgs(listPath, run.ClipPath, run.HasAudio, maxSeconds, outPath)); err != nil {
		return finishFailed("Failed to encode the enhanced video", err)
	}

	outcome.Status = "completed"
	outcome.DurationSeconds = time.Since(started).Seconds()
	outcome.OutputWidth = run.SourceWidth * run.Scale
	outcome.OutputHeight = run.SourceHeight * run.Scale
	outcome.OutputFile = restoreResultBaseName + "/" + string(id) + "/" + outName
	var notes []string
	if run.IncludeFrames && models.RestoreModelGroup(id) == models.RestoreGroupFrame {
		notes = append(notes, fmt.Sprintf("Enhanced frames are only included for clips of %d frames or fewer", s.chunkFrames()))
	}
	if downscale {
		notes = append(notes, "Ran the native x4 network, downscaled to x2 during stitching")
	}
	outcome.Note = strings.Join(notes, "; ")
	return outcome
}

// restoreFramesToSeconds converts a frame count at an fps fraction
// ("30000/1001" or "25") to seconds; 0 when the fraction is unreadable.
func restoreFramesToSeconds(frames int, fpsFraction string) float64 {
	num, den := fpsFraction, "1"
	if i := strings.Index(fpsFraction, "/"); i >= 0 {
		num, den = fpsFraction[:i], fpsFraction[i+1:]
	}
	n, err1 := strconv.ParseFloat(num, 64)
	d, err2 := strconv.ParseFloat(den, 64)
	if err1 != nil || err2 != nil || n <= 0 || d <= 0 {
		return 0
	}
	return float64(frames) * d / n
}
