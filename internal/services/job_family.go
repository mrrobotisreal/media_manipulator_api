package services

import (
	"sort"
	"strings"
	"time"
)

// Job families (AA09): the closed set the monitor metrics group jobs by
// (mm_conversion_jobs_total{family}, mm_jobs_overdue{family}). A family is
// derived from the JobFacts a job was created with; `tool` itself is never a
// metric label (cardinality, and mm_tool_usage_total already carries tools).
const (
	FamilyImage    = "image"
	FamilyVideo    = "video"
	FamilyAudio    = "audio"
	FamilyAI       = "ai"
	FamilyMetadata = "metadata"
	FamilyStudio   = "studio"
	FamilyVector   = "vector"
	FamilyPhoto    = "photo"
	FamilyVoices   = "voices"
	FamilySummary  = "summary"
	FamilyOther    = "other"
)

// JobFamilies lists every family, in a stable order.
var JobFamilies = []string{
	FamilyImage, FamilyVideo, FamilyAudio, FamilyAI, FamilyMetadata, FamilyStudio,
	FamilyVector, FamilyPhoto, FamilyVoices, FamilySummary, FamilyOther,
}

// aiFamilyTools are the model-backed tools that are not under a prefix.
var aiFamilyTools = map[string]struct{}{
	"image_restore": {}, "video_restore": {}, "document_scan": {},
	"caption_translator": {}, "transcribe": {},
}

// metadataModes are the metadata-inspect workflow names (share.go's
// vocabulary) that are not under the metadata_ prefix.
var metadataModes = map[string]struct{}{
	"metadata": {}, "inspect_metadata": {},
}

// JobFamily maps a job's tool and media kind onto its family. A tool with no
// rule of its own falls back to its media kind (image|video|audio), else
// "other"; a job created without RecordJobCreated has no tool and no media
// kind, so it is "other" too. A new tool added later lands in its media-kind
// family or "other" until this table names it (TestJobFamilyTable lists
// today's tools).
func JobFamily(tool, mediaKind string) string {
	t := strings.ToLower(strings.TrimSpace(tool))
	switch {
	case strings.HasPrefix(t, "studio_"):
		return FamilyStudio
	case strings.HasPrefix(t, "vector_"):
		return FamilyVector
	case strings.HasPrefix(t, "photo_"):
		return FamilyPhoto
	case strings.HasPrefix(t, "voice_"), t == VoiceToolTTS, t == VoiceToolConvert, t == VoiceToolShift:
		return FamilyVoices
	case t == "video_summary":
		return FamilySummary
	case strings.HasPrefix(t, "ai_"), strings.HasPrefix(t, "lab_"):
		return FamilyAI
	case strings.HasPrefix(t, "metadata_"):
		return FamilyMetadata
	}
	if _, ok := aiFamilyTools[t]; ok {
		return FamilyAI
	}
	if _, ok := metadataModes[t]; ok {
		return FamilyMetadata
	}
	switch strings.ToLower(strings.TrimSpace(mediaKind)) {
	case FamilyImage:
		return FamilyImage
	case FamilyVideo:
		return FamilyVideo
	case FamilyAudio:
		return FamilyAudio
	}
	return FamilyOther
}

// NormalJobSeconds is how long a job of each family normally takes, in
// seconds. A processing job older than 3x its family's value counts as
// overdue (mm_jobs_overdue). Tunable per family with JOBS_NORMAL_SECONDS
// (config.Config.JobsNormalSeconds).
var NormalJobSeconds = map[string]int{
	FamilyImage: 120, FamilyVideo: 1800, FamilyAudio: 600, FamilyAI: 1800,
	FamilyMetadata: 60, FamilyStudio: 1800, FamilyVector: 300, FamilyPhoto: 300,
	FamilyVoices: 600, FamilySummary: 1800, FamilyOther: 900,
}

// OverdueFactor is how many normal durations a processing job may run before
// it counts as overdue.
const OverdueFactor = 3

// NormalJobDurations is NormalJobSeconds with the overrides applied. Overrides
// for a family not in JobFamilies are ignored and returned (sorted) so the
// caller can WARN about them; non-positive values are ignored the same way.
func NormalJobDurations(overrides map[string]int) (map[string]time.Duration, []string) {
	out := make(map[string]time.Duration, len(NormalJobSeconds))
	for family, secs := range NormalJobSeconds {
		out[family] = time.Duration(secs) * time.Second
	}
	var ignored []string
	for family, secs := range overrides {
		if _, known := NormalJobSeconds[family]; !known || secs <= 0 {
			ignored = append(ignored, family)
			continue
		}
		out[family] = time.Duration(secs) * time.Second
	}
	sort.Strings(ignored)
	return out, ignored
}
