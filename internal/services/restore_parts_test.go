package services

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

func TestRestoreAIJobs(t *testing.T) {
	cases := []struct {
		window, unit float64
		want         int
	}{
		{1, 15, 1},
		{15, 15, 1},
		{15.0000001, 15, 1}, // float noise does not start a unit
		{15.001, 15, 2},
		{30, 15, 2},
		{30.5, 15, 3},
		{300, 15, 20},
		{600, 15, 40},
		{0, 15, 1},
		{20, 0, 1},
	}
	for _, c := range cases {
		if got := RestoreAIJobs(c.window, c.unit); got != c.want {
			t.Errorf("RestoreAIJobs(%v, %v) = %d, want %d", c.window, c.unit, got, c.want)
		}
	}
}

func TestValidateRestoreLongModels(t *testing.T) {
	allowed := []string{"realesrgan", "basicvsrpp"}
	if err := ValidateRestoreLongModels([]models.RestoreModelID{models.RestoreModelRealESRGAN}, allowed); err != nil {
		t.Fatalf("realesrgan should pass: %v", err)
	}
	if err := ValidateRestoreLongModels([]models.RestoreModelID{models.RestoreModelBasicVSRPP}, allowed); err != nil {
		t.Fatalf("basicvsrpp should pass: %v", err)
	}
	if err := ValidateRestoreLongModels([]models.RestoreModelID{models.RestoreModelRealESRGAN, models.RestoreModelBasicVSRPP}, allowed); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("two models should fail with 'exactly one', got %v", err)
	}
	if err := ValidateRestoreLongModels(nil, allowed); err == nil {
		t.Fatal("no model should fail")
	}
	if err := ValidateRestoreLongModels([]models.RestoreModelID{models.RestoreModelVRT}, allowed); err == nil || !strings.Contains(err.Error(), "not available for long videos") {
		t.Fatalf("vrt should fail as not available, got %v", err)
	}
}

func restoreMM236Service(t *testing.T) *RestoreService {
	t.Helper()
	svc := restoreTestService(t, true)
	svc.cfg.RestoreAIJobSeconds = 15
	svc.cfg.RestoreChunkFrames = 450
	svc.cfg.RestoreLongModels = []string{"realesrgan", "basicvsrpp"}
	svc.cfg.RestoreLongMaxSourceWidth = 1280
	svc.cfg.RestoreLongMaxSourceHeight = 720
	svc.cfg.RestoreTiers = config.RestoreTierConfig{
		Anon:    config.RestoreTierRow{ClipSeconds: 15},
		Free:    config.RestoreTierRow{ClipSeconds: 30},
		Premium: config.RestoreTierRow{ClipSeconds: 30, LongSeconds: 300},
		Pro:     config.RestoreTierRow{ClipSeconds: 30, LongSeconds: 600},
	}
	return svc
}

func TestCapabilitiesForPlan(t *testing.T) {
	svc := restoreMM236Service(t)

	def := svc.Capabilities()
	if def.MaxClipSeconds != 15 || def.MaxFrames != 450 {
		t.Fatalf("default plan keeps today's limits, got %v s / %d frames", def.MaxClipSeconds, def.MaxFrames)
	}
	if def.Long.Allowed || !def.Long.Offered || def.Long.MaxSeconds != 600 {
		t.Fatalf("default plan: long offered (up to the best plan) but not allowed, got %+v", def.Long)
	}

	free := svc.CapabilitiesFor(RestorePlan{ClipSeconds: 30})
	if free.MaxClipSeconds != 30 || free.MaxFrames != 900 {
		t.Fatalf("free plan clip 30 s / 900 frames, got %v / %d", free.MaxClipSeconds, free.MaxFrames)
	}
	if free.AIJobSeconds != 15 || free.ChunkFrames != 450 {
		t.Fatalf("cost unit and part size, got %v / %d", free.AIJobSeconds, free.ChunkFrames)
	}

	pro := svc.CapabilitiesFor(RestorePlan{ClipSeconds: 30, LongSeconds: 600})
	if !pro.Long.Allowed || pro.Long.MaxSeconds != 600 || pro.Long.MaxFrames != 18000 {
		t.Fatalf("pro long 600 s / 18000 frames, got %+v", pro.Long)
	}
	if !reflect.DeepEqual(pro.Long.Models, []models.RestoreModelID{models.RestoreModelRealESRGAN, models.RestoreModelBasicVSRPP}) {
		t.Fatalf("long models, got %v", pro.Long.Models)
	}

	// No public plan has long mode: not offered at all.
	svc.cfg.RestoreTiers.Premium.LongSeconds = 0
	svc.cfg.RestoreTiers.Pro.LongSeconds = 0
	off := svc.CapabilitiesFor(RestorePlan{ClipSeconds: 15})
	if off.Long.Offered || off.Long.Allowed {
		t.Fatalf("long mode off everywhere, got %+v", off.Long)
	}
}

func TestRestoreJobDeadlineScalesWithLength(t *testing.T) {
	svc := restoreMM236Service(t)
	svc.cfg.CommandTimeout = 6 * time.Hour

	short := RestoreRequest{ClipStartSeconds: 0, ClipEndSeconds: 15, Models: []models.RestoreModelID{models.RestoreModelVRT}}
	if got := svc.restoreJobDeadline(short); got != 6*time.Hour {
		t.Fatalf("a one-part run keeps the old deadline, got %v", got)
	}
	// 600 s at 30 fps = 18000 frames, basicvsrpp 1.0 s/frame: 2 x 18000 s on top.
	long := RestoreRequest{ClipStartSeconds: 0, ClipEndSeconds: 600, Mode: models.RestoreModeLong, FrameCap: 18000,
		Models: []models.RestoreModelID{models.RestoreModelBasicVSRPP}}
	if got, want := svc.restoreJobDeadline(long), 6*time.Hour+36000*time.Second; got != want {
		t.Fatalf("long deadline %v, want %v", got, want)
	}
}

func TestRestoreDiskGuard(t *testing.T) {
	svc := restoreMM236Service(t)
	orig := restoreFreeBytes
	t.Cleanup(func() { restoreFreeBytes = orig })

	restoreFreeBytes = func(string) int64 { return 10 << 30 }
	if msg := svc.diskGuard(); msg != "" {
		t.Fatalf("guard off by default, got %q", msg)
	}
	svc.cfg.RestoreMinFreeDiskGB = 40
	if msg := svc.diskGuard(); !strings.Contains(msg, "short of space") {
		t.Fatalf("10 GB free under a 40 GB floor should refuse, got %q", msg)
	}
	restoreFreeBytes = func(string) int64 { return 50 << 30 }
	if msg := svc.diskGuard(); msg != "" {
		t.Fatalf("50 GB free should pass, got %q", msg)
	}
	restoreFreeBytes = func(string) int64 { return -1 }
	if msg := svc.diskGuard(); msg != "" {
		t.Fatalf("unknown free space fails open, got %q", msg)
	}
}

func TestRestoreLanePermits(t *testing.T) {
	svc := restoreMM236Service(t)
	svc.permits = newPermits(1)
	svc.longPermits = newPermits(1)

	releaseLong, err := svc.acquireLanePermit(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLong()
	// A comparison still starts while a long run holds its lane.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	releaseShort, err := svc.acquireLanePermit(ctx, false)
	if err != nil {
		t.Fatalf("comparison blocked by a long run: %v", err)
	}
	releaseShort()
	// A second long run waits for the lane.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	if _, err := svc.acquireLanePermit(ctx2, true); err == nil {
		t.Fatal("second long run should wait for the lane")
	}
}

func TestRestoreGPURequestLongRunsAtStandard(t *testing.T) {
	svc := restoreMM236Service(t)
	premium := RestoreRequest{GPUPriority: GPUPriorityPremium}
	if got := svc.restoreGPURequest(premium, models.RestoreModelSwinIR).Priority; got != GPUPriorityPremium {
		t.Fatalf("comparison keeps the plan's priority, got %d", got)
	}
	premium.Mode = models.RestoreModeLong
	if got := svc.restoreGPURequest(premium, models.RestoreModelBasicVSRPP).Priority; got != GPUPriorityStandard {
		t.Fatalf("long runs at standard priority, got %d", got)
	}
}

func TestBuildRestoreClipArgsKeyed(t *testing.T) {
	args := buildRestoreClipArgsKeyed("/in/source.mp4", 2, 20, 450, "/out/clip.mp4")
	if args[len(args)-1] != "/out/clip.mp4" {
		t.Fatalf("output path last, got %v", args)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-force_key_frames expr:eq(mod(n,450),0)") {
		t.Fatalf("missing keyed frames: %s", joined)
	}
	if !strings.HasPrefix(joined, strings.Join(buildRestoreClipArgs("/in/source.mp4", 2, 20, "/out/clip.mp4")[:len(args)-3], " ")) {
		t.Fatalf("keyed args should extend the plain clip args: %s", joined)
	}
}

func TestBuildRestoreSplitAndJoinArgs(t *testing.T) {
	split := strings.Join(buildRestoreSplitArgs("/w/clip.mp4", 450, 1350, "/w/parts/%04d.mp4"), " ")
	if !strings.Contains(split, "-segment_frames 450,900,1350") || !strings.Contains(split, "-c copy") || !strings.Contains(split, "-map 0:v:0") {
		t.Fatalf("split args: %s", split)
	}
	join := strings.Join(buildRestoreJoinArgs("/w/list.txt", "/w/clip.mp4", true, 45.045, "/r/out.mp4"), " ")
	if strings.Contains(join, "-shortest") {
		t.Fatalf("join must not use -shortest (drops the last frame): %s", join)
	}
	for _, want := range []string{"-f concat -safe 0 -i /w/list.txt", "-map 1:a?", "-c:v copy", "-t 45.045"} {
		if !strings.Contains(join, want) {
			t.Fatalf("join args missing %q: %s", want, join)
		}
	}
	silent := strings.Join(buildRestoreJoinArgs("/w/list.txt", "/w/clip.mp4", false, 0, "/r/out.mp4"), " ")
	if strings.Contains(silent, "clip.mp4") || strings.Contains(silent, " -t ") {
		t.Fatalf("no audio input and no cut when not needed: %s", silent)
	}
}

func TestTrimRestoreParts(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string, frames int) restorePart {
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, []byte("x"), 0o644)
		return restorePart{Path: p, Frames: frames}
	}
	parts := []restorePart{mk("0", 450), mk("1", 450), mk("2", 450)}
	got, total := trimRestoreParts(parts, 600)
	if len(got) != 2 || total != 600 || got[1].Frames != 150 {
		t.Fatalf("trim to 600: %+v total %d", got, total)
	}
	if _, err := os.Stat(filepath.Join(dir, "2")); !os.IsNotExist(err) {
		t.Fatal("the dropped part's file should be deleted")
	}
	all, total := trimRestoreParts([]restorePart{{Frames: 10}, {Frames: 5}}, 0)
	if len(all) != 2 || total != 15 {
		t.Fatalf("no cap keeps everything: %+v %d", all, total)
	}
}

func TestRestoreFramesToSeconds(t *testing.T) {
	if got := restoreFramesToSeconds(30000, "30000/1001"); got < 1000.99 || got > 1001.01 {
		t.Fatalf("30000 frames at 29.97 = 1001 s, got %v", got)
	}
	if got := restoreFramesToSeconds(50, "25"); got != 2 {
		t.Fatalf("50 frames at 25 = 2 s, got %v", got)
	}
	if got := restoreFramesToSeconds(50, "bad"); got != 0 {
		t.Fatalf("unreadable fraction = 0, got %v", got)
	}
}

func TestRestoreModeAndPartCount(t *testing.T) {
	if restoreModeOf(RestoreRequest{}) != models.RestoreModeCompare {
		t.Fatal("empty mode reads as compare")
	}
	if restoreModeOf(RestoreRequest{Mode: models.RestoreModeLong}) != models.RestoreModeLong {
		t.Fatal("long stays long")
	}
	if restorePartCount(false, []restorePart{{}, {}}) != 1 || restorePartCount(true, []restorePart{{}, {}, {}}) != 3 {
		t.Fatal("part counts")
	}
}

// TestRunRestoreModelPartsEndToEnd runs the real ffmpeg split, per-part
// extract, encode and join with a stub model that copies frames, and checks
// that every frame and the audio survive.
func TestRunRestoreModelPartsEndToEnd(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	svc := restoreMM236Service(t)
	work := t.TempDir()
	stub := filepath.Join(work, "stub-realesrgan")
	// The stub takes -i <in> -o <out> like the realesrgan binary and copies.
	script := "#!/bin/sh\nwhile [ $# -gt 0 ]; do case \"$1\" in -i) in=\"$2\"; shift;; -o) out=\"$2\"; shift;; esac; shift; done\ncp \"$in\"/*.png \"$out\"/\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	svc.cfg.RealESRGANBin = stub

	source := filepath.Join(work, "source.mp4")
	gen := exec.Command("ffmpeg", "-y", "-f", "lavfi", "-i", "testsrc=duration=4:size=160x120:rate=30000/1001",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", source)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("make source: %v\n%s", err, out)
	}

	req := RestoreRequest{JobID: "parts-job", ClipStartSeconds: 0, ClipEndSeconds: 3, Mode: models.RestoreModeLong}
	clip := filepath.Join(work, "clip.mp4")
	if err := svc.runRestoreFFmpeg(context.Background(), req, "extract_clip", buildRestoreClipArgsKeyed(source, 0, 3, 30, clip)); err != nil {
		t.Fatal(err)
	}
	parts, frames, err := svc.splitRestoreClip(context.Background(), req, clip, filepath.Join(work, "parts"), 30, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) < 3 || frames < 89 || frames > 91 {
		t.Fatalf("expected about 90 frames in 3 parts, got %d frames in %d parts", frames, len(parts))
	}
	for _, p := range parts[:len(parts)-1] {
		if p.Frames != 30 {
			t.Fatalf("every part but the last has exactly 30 frames: %+v", parts)
		}
	}

	results := filepath.Join(work, "results")
	_ = os.MkdirAll(results, 0o755)
	outcome := svc.runRestoreModelParts(context.Background(), req, restoreModelRun{
		ID: models.RestoreModelRealESRGAN, Scale: 4, WorkDir: work, ResultsDir: results, ClipPath: clip,
		FPSFraction: "30000/1001", HasAudio: true, FrameCount: frames, SourceWidth: 160, SourceHeight: 120,
		ProgressFloor: 15, ProgressCeil: 90,
	}, parts)
	if outcome.Status != "completed" {
		t.Fatalf("parts run failed: %+v", outcome)
	}
	out := filepath.Join(results, "realesrgan", "realesrgan_x4.mp4")
	count := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-count_frames", "-show_entries", "stream=nb_read_frames", "-of", "csv=p=0", out)
	got, err := count.Output()
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := strconv.Atoi(strings.TrimSpace(string(got))); n != frames {
		t.Fatalf("joined video has %d frames, want %d", n, frames)
	}
	audio, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a", "-show_entries", "stream=codec_type", "-of", "csv=p=0", out).Output()
	if err != nil || !strings.Contains(string(audio), "audio") {
		t.Fatalf("joined video lost the audio: %q %v", audio, err)
	}
	if _, err := os.Stat(filepath.Join(work, "out", "realesrgan")); !os.IsNotExist(err) {
		t.Fatal("the model's work dir should be removed")
	}
}

// TestRunRestoreModelPartsFailsWhenAPartFails: a part whose model fails fails
// the whole model, with a user-safe message.
func TestRunRestoreModelPartsFailsWhenAPartFails(t *testing.T) {
	svc := restoreMM236Service(t)
	svc.cfg.RealESRGANBin = filepath.Join(t.TempDir(), "missing-bin")
	work := t.TempDir()
	results := filepath.Join(work, "results")
	_ = os.MkdirAll(results, 0o755)
	outcome := svc.runRestoreModelParts(context.Background(), RestoreRequest{JobID: "j"}, restoreModelRun{
		ID: models.RestoreModelRealESRGAN, Scale: 4, WorkDir: work, ResultsDir: results, FPSFraction: "30/1", FrameCount: 30,
	}, []restorePart{{Path: filepath.Join(work, "missing.mp4"), Frames: 30}})
	if outcome.Status != "failed" || outcome.Error == "" || strings.Contains(outcome.Error, "missing") {
		t.Fatalf("expected a user-safe failure, got %+v", outcome)
	}
	if _, err := os.Stat(filepath.Join(results, "realesrgan", "FAILED.txt")); err != nil {
		t.Fatalf("FAILED.txt marker: %v", err)
	}
}
