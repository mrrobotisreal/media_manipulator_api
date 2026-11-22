package services

import (
	"reflect"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
)

// Every JobFacts.Tool value the handlers set today (AA09 decision 3), plus the
// /upload modes conversionToolFor derives. A new tool missing here shows up as
// a reviewer-visible gap.
func TestJobFamilyTable(t *testing.T) {
	cases := []struct{ tool, kind, want string }{
		{"caption_translator", "video", FamilyAI},
		{"document_scan", "", FamilyAI},
		{"image_restore", "image", FamilyAI},
		{"video_restore", "video", FamilyAI},
		{"transcribe", "audio", FamilyAI},
		{"ai_upscale", "image", FamilyAI},
		{"ai_denoise", "audio", FamilyAI},
		{"lab_fish_s2", "audio", FamilyAI},
		{"lab_codeformer", "image", FamilyAI},
		{"stitch_audio_to_video", "video", FamilyVideo},
		{"studio_captions", "video", FamilyStudio},
		{"studio_derive", "video", FamilyStudio},
		{"studio_proxy_rebuild", "video", FamilyStudio},
		{"studio_reverse_proxy", "video", FamilyStudio},
		{"studio_export", "video", FamilyStudio},
		{"vector_vectorize", "image", FamilyVector},
		{"video_transcode", "video", FamilyVideo},
		{"photo_export", "image", FamilyPhoto},
		{"photo_heal", "image", FamilyPhoto},
		{"video_summary", "video", FamilySummary},
		{VoiceToolTTS, "audio", FamilyVoices},
		{VoiceToolConvert, "audio", FamilyVoices},
		{VoiceToolShift, "audio", FamilyVoices},
		{"convert", "image", FamilyImage},
		{"convert", "video", FamilyVideo},
		{"convert", "audio", FamilyAudio},
		{"convert", "unknown", FamilyOther},
		{"convert", "", FamilyOther},
		{SpecializedModeAudioWaveform, "audio", FamilyAudio},
		{SpecializedModeExtractAudio, "video", FamilyVideo},
		{SpecializedModeExtractFrames, "video", FamilyVideo},
		{SpecializedModeTrimVideo, "video", FamilyVideo},
		{"metadata_inspect", "image", FamilyMetadata},
		{"metadata_report", "video", FamilyMetadata},
		{"inspect_metadata", "image", FamilyMetadata},
		{"metadata", "audio", FamilyMetadata},
		{"  Studio_Export ", "", FamilyStudio},
		{"", "", FamilyOther},
		{"", "image", FamilyImage},
		{"something_new", "", FamilyOther},
	}
	for _, c := range cases {
		if got := JobFamily(c.tool, c.kind); got != c.want {
			t.Errorf("JobFamily(%q, %q) = %q, want %q", c.tool, c.kind, got, c.want)
		}
	}
	// Closed set: every result is a listed family, and every family has a normal duration.
	known := map[string]bool{}
	for _, f := range JobFamilies {
		known[f] = true
		if NormalJobSeconds[f] <= 0 {
			t.Errorf("family %q has no normal duration", f)
		}
	}
	if len(JobFamilies) != 11 || len(NormalJobSeconds) != 11 {
		t.Fatalf("families = %d, durations = %d, want 11", len(JobFamilies), len(NormalJobSeconds))
	}
	for _, c := range cases {
		if !known[JobFamily(c.tool, c.kind)] {
			t.Errorf("%q is outside the closed set", JobFamily(c.tool, c.kind))
		}
	}
}

func TestNormalJobSecondsDefaults(t *testing.T) {
	want := map[string]int{"image": 120, "video": 1800, "audio": 600, "ai": 1800, "metadata": 60,
		"studio": 1800, "vector": 300, "photo": 300, "voices": 600, "summary": 1800, "other": 900}
	if !reflect.DeepEqual(NormalJobSeconds, want) {
		t.Fatalf("NormalJobSeconds = %v", NormalJobSeconds)
	}
}

func TestNormalJobSecondsEnvOverride(t *testing.T) {
	t.Setenv("JOBS_NORMAL_SECONDS", " Image=30, video=7200, bogus=5, audio=0, junk, =4, metadata=x ")
	cfg := config.Load()
	if want := map[string]int{"image": 30, "video": 7200, "bogus": 5}; !reflect.DeepEqual(cfg.JobsNormalSeconds, want) {
		t.Fatalf("parsed = %v, want %v", cfg.JobsNormalSeconds, want)
	}
	d, ignored := NormalJobDurations(cfg.JobsNormalSeconds)
	if d[FamilyImage] != 30*time.Second || d[FamilyVideo] != 2*time.Hour || d[FamilyAudio] != 600*time.Second {
		t.Fatalf("durations = %v", d)
	}
	if !reflect.DeepEqual(ignored, []string{"bogus"}) {
		t.Fatalf("ignored = %v, want [bogus]", ignored)
	}
	if _, ok := d["bogus"]; ok || len(d) != 11 {
		t.Fatalf("unknown family leaked into the table: %v", d)
	}
	// The package table itself is never mutated by an override.
	if NormalJobSeconds[FamilyImage] != 120 {
		t.Fatal("NormalJobSeconds mutated")
	}
}

func TestNormalJobSecondsUnsetIsDefaults(t *testing.T) {
	t.Setenv("JOBS_NORMAL_SECONDS", "")
	if got := config.ParseJobsNormalSeconds(""); got != nil {
		t.Fatalf("empty env = %v, want nil", got)
	}
	d, ignored := NormalJobDurations(nil)
	if len(ignored) != 0 || d[FamilyMetadata] != time.Minute || d[FamilyOther] != 15*time.Minute {
		t.Fatalf("defaults = %v ignored=%v", d, ignored)
	}
}
