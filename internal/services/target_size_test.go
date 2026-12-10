package services

import (
	"errors"
	"math"
	"strings"
	"testing"
)

const mb = 1000 * 1000

// The bitrate arithmetic: the planned streams plus the container overhead
// never exceed the target less the safety margin.
func TestPlanVideoTargetBitrateArithmetic(t *testing.T) {
	cases := []struct {
		name string
		in   VideoTargetInput
	}{
		{"90 s 1080p to 10 MB", VideoTargetInput{TargetBytes: 10 * mb, DurationSeconds: 90, Width: 1920, Height: 1080, FPS: 30, HasAudio: true, Codec: "h264"}},
		{"5 min 1080p to 25 MB", VideoTargetInput{TargetBytes: 25 * mb, DurationSeconds: 300, Width: 1920, Height: 1080, FPS: 30, HasAudio: true, Codec: "h264"}},
		{"30 s portrait to 64 MB", VideoTargetInput{TargetBytes: 64 * mb, DurationSeconds: 30, Width: 1080, Height: 1920, FPS: 60, HasAudio: true, Codec: "h265"}},
		{"no audio webm", VideoTargetInput{TargetBytes: 8 * mb, DurationSeconds: 60, Width: 1280, Height: 720, FPS: 25, HasAudio: false, Codec: "vp9"}},
	}
	for _, c := range cases {
		plan, err := PlanVideoTarget(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		streams := float64(plan.VideoKbps+plan.AudioKbps) * 1000 / 8 * c.in.DurationSeconds
		total := streams + float64(targetOverheadBytes(c.in.DurationSeconds, c.in.FPS, c.in.HasAudio))
		limit := float64(c.in.TargetBytes) * (1 - targetMarginFraction)
		if total > limit {
			t.Errorf("%s: planned %0.f bytes > %0.f (target less margin)", c.name, total, limit)
		}
		if total < limit*0.97 {
			t.Errorf("%s: planned %0.f bytes wastes the budget (%0.f)", c.name, total, limit)
		}
		if c.in.HasAudio && plan.AudioKbps == 0 || !c.in.HasAudio && plan.AudioKbps != 0 {
			t.Errorf("%s: audio %d kbps with HasAudio=%v", c.name, plan.AudioKbps, c.in.HasAudio)
		}
		if plan.VideoKbps < minTargetVideoKbps {
			t.Errorf("%s: video %d kbps under the floor", c.name, plan.VideoKbps)
		}
	}
}

// Audio steps down as the target shrinks; it is never more than the video.
func TestPlanVideoTargetAudioStepsDown(t *testing.T) {
	in := VideoTargetInput{DurationSeconds: 120, Width: 1280, Height: 720, FPS: 30, HasAudio: true, Codec: "h264"}
	prev := math.MaxInt
	for _, target := range []int64{100 * mb, 25 * mb, 10 * mb, 5 * mb, 3 * mb} {
		in.TargetBytes = target
		plan, err := PlanVideoTarget(in)
		if err != nil {
			t.Fatalf("%d: %v", target, err)
		}
		if plan.AudioKbps > prev {
			t.Errorf("target %d: audio rose to %d from %d", target, plan.AudioKbps, prev)
		}
		prev = plan.AudioKbps
	}
	if prev != minTargetAudioKbps {
		t.Errorf("a 3 MB, 2 minute target should reach the lowest audio step, got %d", prev)
	}
	in.TargetBytes = 100 * mb
	if plan, _ := PlanVideoTarget(in); plan.AudioKbps != 128 {
		t.Errorf("a roomy target keeps 128k audio, got %d", plan.AudioKbps)
	}
}

// Resolution steps down when the bits per pixel are too low; never up.
func TestPlanVideoTargetResolutionSteps(t *testing.T) {
	base := VideoTargetInput{DurationSeconds: 60, Width: 3840, Height: 2160, FPS: 30, HasAudio: true, Codec: "h264"}
	check := func(target int64, want int) {
		t.Helper()
		in := base
		in.TargetBytes = target
		plan, err := PlanVideoTarget(in)
		if err != nil {
			t.Fatalf("%d: %v", target, err)
		}
		if plan.ShortSide != want {
			t.Errorf("4K 60 s to %d bytes: short side %d, want %d (video %d kbps)", target, plan.ShortSide, want, plan.VideoKbps)
		}
	}
	check(200*mb, 0)   // ~25 Mbps: enough for 2160
	check(60*mb, 1080) // ~7.6 Mbps: too thin for 2160, fine at 1080
	check(20*mb, 720)  // ~2.4 Mbps
	check(10*mb, 480)  // ~1.2 Mbps
	check(2*mb, 480)   // the floor rung

	// A 480p source is never upscaled and has no lower rung.
	small := VideoTargetInput{TargetBytes: 2 * mb, DurationSeconds: 60, Width: 854, Height: 480, FPS: 30, HasAudio: true, Codec: "h264"}
	if plan, _ := PlanVideoTarget(small); plan.ShortSide != 0 {
		t.Errorf("480p source: short side %d, want 0 (keep)", plan.ShortSide)
	}
	// Portrait: the short side is the width.
	portrait := VideoTargetInput{TargetBytes: 10 * mb, DurationSeconds: 60, Width: 1080, Height: 1920, FPS: 30, HasAudio: true, Codec: "h264"}
	if plan, _ := PlanVideoTarget(portrait); plan.ShortSide != 480 && plan.ShortSide != 720 {
		t.Errorf("portrait 1080x1920 at 10 MB/min: short side %d, want a lower rung", plan.ShortSide)
	}
	// H.265 needs fewer bits per pixel, so it keeps a higher rung than H.264.
	h264 := VideoTargetInput{TargetBytes: 40 * mb, DurationSeconds: 60, Width: 1920, Height: 1080, FPS: 30, HasAudio: true, Codec: "h264"}
	h265 := h264
	h265.Codec = "h265"
	p4, _ := PlanVideoTarget(h264)
	p5, _ := PlanVideoTarget(h265)
	if p5.ShortSide != 0 && (p4.ShortSide == 0 || p5.ShortSide < p4.ShortSide) {
		t.Errorf("h265 should keep at least the rung h264 keeps: h264 %d, h265 %d", p4.ShortSide, p5.ShortSide)
	}
}

// The early refusal carries the smallest size that would work, and that size
// itself plans.
func TestPlanVideoTargetRefusesWithSmallestSize(t *testing.T) {
	in := VideoTargetInput{TargetBytes: 5 * mb, DurationSeconds: 600, Width: 1920, Height: 1080, FPS: 30, HasAudio: true, Codec: "h264"}
	_, err := PlanVideoTarget(in)
	var small *TargetTooSmallError
	if !errors.As(err, &small) {
		t.Fatalf("10 minutes into 5 MB must be refused, got %v", err)
	}
	if small.MinimumBytes <= in.TargetBytes {
		t.Errorf("minimum %d should exceed the refused target %d", small.MinimumBytes, in.TargetBytes)
	}
	if !strings.Contains(small.Error(), "MB") || !strings.Contains(small.Error(), "trim") {
		t.Errorf("message should name the size and suggest trimming: %q", small.Error())
	}
	in.TargetBytes = small.MinimumBytes
	if _, err := PlanVideoTarget(in); err != nil {
		t.Errorf("the suggested minimum %d must itself plan: %v", small.MinimumBytes, err)
	}
	in.TargetBytes = small.MinimumBytes - 1
	if _, err := PlanVideoTarget(in); !errors.As(err, &small) {
		t.Errorf("one byte under the minimum must be refused")
	}
	// Unknown length cannot be planned.
	if _, err := PlanVideoTarget(VideoTargetInput{TargetBytes: 10 * mb, Codec: "h264"}); err == nil {
		t.Error("an unknown duration must not plan")
	}
	// The message rounds up, never down.
	if got := describeMegabytes(10_010_001); got != "10.1 MB" {
		t.Errorf("describeMegabytes rounds up: got %s", got)
	}
}

// The retry: an over-target first encode is retried once with a lower
// bitrate; a second miss fails; an encode under target is kept at once.
func TestEncodeToTargetRetry(t *testing.T) {
	in := VideoTargetInput{TargetBytes: 10 * mb, DurationSeconds: 90, Width: 1920, Height: 1080, FPS: 30, HasAudio: true, Codec: "h264"}
	plan, _ := PlanVideoTarget(in)

	// Under on the first try: one encode.
	calls := 0
	_, size, err := EncodeToTarget(plan, in, func(VideoTargetPlan) (int64, error) { calls++; return 9 * mb, nil })
	if err != nil || calls != 1 || size != 9*mb {
		t.Fatalf("first fit: calls %d size %d err %v", calls, size, err)
	}

	// Over, then under: two encodes, the second with a lower bitrate.
	var seen []VideoTargetPlan
	got, size, err := EncodeToTarget(plan, in, func(p VideoTargetPlan) (int64, error) {
		seen = append(seen, p)
		if len(seen) == 1 {
			return 11 * mb, nil
		}
		return 9_800_000, nil
	})
	if err != nil || len(seen) != 2 || size != 9_800_000 {
		t.Fatalf("retry: calls %d size %d err %v", len(seen), size, err)
	}
	if seen[1].VideoKbps >= seen[0].VideoKbps || got.VideoKbps != seen[1].VideoKbps {
		t.Errorf("retry must lower the video bitrate: %d then %d", seen[0].VideoKbps, seen[1].VideoKbps)
	}
	if seen[1].AudioKbps != seen[0].AudioKbps || seen[1].ShortSide != seen[0].ShortSide {
		t.Errorf("retry changes only the video bitrate: %+v then %+v", seen[0], seen[1])
	}

	// Over twice: TargetMissedError, never a third encode.
	calls = 0
	_, _, err = EncodeToTarget(plan, in, func(VideoTargetPlan) (int64, error) { calls++; return 10*mb + 1, nil })
	var missed *TargetMissedError
	if !errors.As(err, &missed) || calls != 2 {
		t.Fatalf("two misses: calls %d err %v", calls, err)
	}
	if !strings.Contains(missed.Error(), "10.0 MB") {
		t.Errorf("message names the target: %q", missed.Error())
	}

	// An encoder error is returned as is.
	boom := errors.New("boom")
	if _, _, err := EncodeToTarget(plan, in, func(VideoTargetPlan) (int64, error) { return 0, boom }); !errors.Is(err, boom) {
		t.Errorf("encode error: got %v", err)
	}

	// At the floor there is nothing to retry with.
	floor := VideoTargetPlan{VideoKbps: minTargetVideoKbps, AudioKbps: 32}
	if _, ok := RetryPlan(floor, in, 11*mb); ok {
		t.Error("a plan at the floor bitrate cannot retry lower")
	}
}

// The argument builder for each codec.
func TestTargetPassArgsPerCodec(t *testing.T) {
	plan := VideoTargetPlan{VideoKbps: 800, AudioKbps: 64}
	join := func(a []string) string { return strings.Join(a, " ") }
	has := func(t *testing.T, name string, args []string, want ...string) {
		t.Helper()
		s := " " + join(args) + " "
		for _, w := range want {
			if !strings.Contains(s, " "+w+" ") {
				t.Errorf("%s: %q lacks %q", name, join(args), w)
			}
		}
	}
	lacks := func(t *testing.T, name string, args []string, bad ...string) {
		t.Helper()
		s := " " + join(args) + " "
		for _, b := range bad {
			if strings.Contains(s, " "+b+" ") {
				t.Errorf("%s: %q must not carry %q", name, join(args), b)
			}
		}
	}

	h264p1 := targetPassArgs("mp4", "h264", true, "", plan, 1, "/tmp/j/pass")
	has(t, "h264 pass 1", h264p1, "-c:v libx264", "-b:v 800k", "-pass 1", "-passlogfile /tmp/j/pass", "-an")
	lacks(t, "h264 pass 1", h264p1, "-crf", "-c:a")
	h264p2 := targetPassArgs("mp4", "h264", true, "medium", plan, 2, "/tmp/j/pass")
	has(t, "h264 pass 2", h264p2, "-pass 2", "-c:a aac", "-b:a 64k", "-movflags +faststart", "-preset medium", "-pix_fmt yuv420p")
	lacks(t, "h264 pass 2", h264p2, "-crf", "-an")

	h265p1 := targetPassArgs("mp4", "h265", true, "", plan, 1, "/tmp/j/pass")
	has(t, "h265 pass 1", h265p1, "-c:v libx265", "-b:v 800k", "-x265-params pass=1:stats=/tmp/j/pass:log-level=error", "-tag:v hvc1", "-an")
	lacks(t, "h265 pass 1", h265p1, "-pass", "-crf")
	h265p2 := targetPassArgs("mkv", "h265", true, "", plan, 2, "/tmp/j/pass")
	has(t, "h265 pass 2", h265p2, "-x265-params pass=2:stats=/tmp/j/pass:log-level=error", "-c:a aac")
	lacks(t, "h265 mkv", h265p2, "-tag:v", "-movflags")

	vp9p1 := targetPassArgs("webm", "vp9", true, "", plan, 1, "/tmp/j/pass")
	has(t, "vp9 pass 1", vp9p1, "-c:v libvpx-vp9", "-b:v 800k", "-pass 1", "-passlogfile /tmp/j/pass", "-deadline good", "-cpu-used 4", "-row-mt 1", "-an")
	vp9p2 := targetPassArgs("webm", "vp9", true, "", plan, 2, "/tmp/j/pass")
	has(t, "vp9 pass 2", vp9p2, "-pass 2", "-cpu-used 2", "-c:a libopus", "-b:a 64k")
	lacks(t, "vp9 pass 2", vp9p2, "-crf", "-movflags", "-pix_fmt")
	vp8 := targetPassArgs("webm", "vp9", false, "", plan, 2, "/tmp/j/pass")
	has(t, "vp8 fallback", vp8, "-c:v libvpx", "-c:a libvorbis")

	silent := targetPassArgs("mp4", "h264", true, "", VideoTargetPlan{VideoKbps: 500}, 2, "/tmp/j/pass")
	has(t, "no audio", silent, "-an")
	lacks(t, "no audio", silent, "-c:a")
}

func TestTargetVideoCodecAndScale(t *testing.T) {
	ok := map[[2]string]string{
		{"mp4", ""}: "h264", {"mp4", "h264"}: "h264", {"mp4", "h265"}: "h265", {"mov", "h265"}: "h265",
		{"webm", ""}: "vp9", {"webm", "vp9"}: "vp9", {"mkv", "vp9"}: "vp9",
	}
	for k, want := range ok {
		if got, err := targetVideoCodec(k[0], k[1]); err != nil || got != want {
			t.Errorf("%v: got %q %v, want %q", k, got, err, want)
		}
	}
	for _, k := range [][2]string{{"mp4", "av1"}, {"webm", "h264"}, {"avi", ""}, {"gif", ""}, {"mp4", "vp9"}} {
		if _, err := targetVideoCodec(k[0], k[1]); err == nil {
			t.Errorf("%v must be refused for a target size", k)
		}
	}
	if f := targetScaleFilter(720); f != "scale=w='if(gte(iw,ih),-2,720)':h='if(gte(iw,ih),720,-2)'" {
		t.Errorf("scale filter: %s", f)
	}
	if targetScaleFilter(0) != "" {
		t.Error("no rung, no filter")
	}
}

// fakeImage models a JPEG: size grows with quality and with the pixel count.
func fakeImage(fullSize int64) func(ImageTrial) (int64, error) {
	return func(tr ImageTrial) (int64, error) {
		q := 0.25 + 0.75*math.Pow(float64(tr.Quality)/100, 2)
		return int64(float64(fullSize) * q * tr.Scale * tr.Scale), nil
	}
}

// The image search converges in at most seven encodes and the kept trial is
// under the target.
func TestSearchImageTargetConvergesInSevenEncodes(t *testing.T) {
	cases := []struct {
		name     string
		full     int64
		target   int64
		wantFull bool // quality alone reaches it
	}{
		{"already small", 80_000, 200_000, true},
		{"quality reaches it", 400_000, 200_000, true},
		{"needs a smaller size", 4_000_000, 100_000, false},
		{"far too big", 30_000_000, 20_000, false},
		{"just over at high quality", 210_000, 200_000, true},
	}
	for _, c := range cases {
		calls := 0
		enc := fakeImage(c.full)
		best, size, n, err := SearchImageTarget(c.target, func(tr ImageTrial) (int64, error) { calls++; return enc(tr) })
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if n != calls || n > MaxImageTargetEncodes {
			t.Errorf("%s: %d encodes (reported %d), max %d", c.name, calls, n, MaxImageTargetEncodes)
		}
		if size > c.target || size <= 0 {
			t.Errorf("%s: kept %d bytes for a %d target", c.name, size, c.target)
		}
		if c.wantFull && best.Scale != 1 {
			t.Errorf("%s: quality alone reaches it, but scale %v was kept", c.name, best.Scale)
		}
		if !c.wantFull && best.Scale >= 1 {
			t.Errorf("%s: should have stepped the size down, kept %+v", c.name, best)
		}
		if size < c.target/3 && c.name != "already small" {
			t.Errorf("%s: kept %d, wastefully far under %d", c.name, size, c.target)
		}
	}
	// The first trial is the highest quality at full size: an image that
	// already fits takes one encode.
	n := 0
	if _, _, _, err := SearchImageTarget(1_000_000, func(tr ImageTrial) (int64, error) { n++; return 100, nil }); err != nil || n != 1 {
		t.Errorf("an image that fits at once: %d encodes, err %v", n, err)
	}
	// Nothing fits (an encoder that never shrinks): a plain failure.
	_, _, n, err := SearchImageTarget(10, func(ImageTrial) (int64, error) { return 1_000_000, nil })
	var missed *TargetImageMissedError
	if !errors.As(err, &missed) || n > MaxImageTargetEncodes {
		t.Errorf("nothing fits: err %v after %d encodes", err, n)
	}
	if !imageTargetFormat("JPG") || !imageTargetFormat("webp") || imageTargetFormat("png") || imageTargetFormat("avif") {
		t.Error("a target size is JPG and WebP only")
	}
}
