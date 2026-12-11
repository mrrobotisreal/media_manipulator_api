package tiers

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// testRegistry builds the registry from config defaults (no env set), so these
// tests assert against the published tier matrix rather than fixtures.
func testRegistry(t *testing.T) *Registry {
	t.Helper()
	return New(config.Load())
}

func TestResolve(t *testing.T) {
	past := time.Now().UTC().Add(-time.Hour)
	future := time.Now().UTC().Add(24 * time.Hour)

	cases := []struct {
		name     string
		signedIn bool
		user     *models.User
		want     Tier
	}{
		{
			name: "not signed in is anonymous",
			want: TierAnonymous,
		},
		{
			// Signed in but the sync call has not landed yet. A signed-in
			// person must never fall back to the anonymous allowance.
			name:     "signed in with no user row is free",
			signedIn: true,
			want:     TierFree,
		},
		{
			name:     "free user row is free",
			signedIn: true,
			user:     &models.User{Tier: "free"},
			want:     TierFree,
		},
		{
			name:     "premium user row is premium",
			signedIn: true,
			user:     &models.User{Tier: "premium"},
			want:     TierPremium,
		},
		{
			name:     "premium with a future expiry is still premium",
			signedIn: true,
			user:     &models.User{Tier: "premium", TierExpiresAt: &future},
			want:     TierPremium,
		},
		{
			name:     "premium with a lapsed expiry falls back to free",
			signedIn: true,
			user:     &models.User{Tier: "premium", TierExpiresAt: &past},
			want:     TierFree,
		},
		{
			name:     "pro user row is pro",
			signedIn: true,
			user:     &models.User{Tier: "pro", TierExpiresAt: &future},
			want:     TierPro,
		},
		{
			// Same expiry rule as premium: a lapsed Pro period is free.
			name:     "pro with a lapsed expiry falls back to free",
			signedIn: true,
			user:     &models.User{Tier: "pro", TierExpiresAt: &past},
			want:     TierFree,
		},
		{
			// A tier string we do not recognise must degrade, never elevate.
			name:     "unknown tier string degrades to free",
			signedIn: true,
			user:     &models.User{Tier: "enterprise"},
			want:     TierFree,
		},
		{
			name:     "anonymous stored on a user row degrades to free",
			signedIn: true,
			user:     &models.User{Tier: "anonymous"},
			want:     TierFree,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Resolve(tc.signedIn, tc.user); got != tc.want {
				t.Fatalf("Resolve = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLimitsAreMonotonic is the guard on the whole pricing story: paying more
// must never buy less. A typo in a config default that inverted two numbers
// would otherwise ship silently. It walks every public tier in All() order
// (anonymous < free < premium < pro, MM39).
func TestLimitsAreMonotonic(t *testing.T) {
	r := testRegistry(t)
	ladder := All()
	if len(ladder) != 4 || ladder[3] != TierPro {
		t.Fatalf("All() = %v, want anonymous, free, premium, pro", ladder)
	}

	type field struct {
		name string
		get  func(Limits) int64
	}
	fields := []field{
		{"OpsPerDay", func(l Limits) int64 { return int64(l.OpsPerDay) }},
		{"AIOpsPerDay", func(l Limits) int64 { return int64(l.AIOpsPerDay) }},
		{"MaxFileBytes", func(l Limits) int64 { return l.MaxFileBytes }},
		{"MaxVideoSeconds", func(l Limits) int64 { return int64(l.MaxVideoSeconds) }},
		{"MaxOutputHeight", func(l Limits) int64 { return int64(l.MaxOutputHeight) }},
		{"MaxLadderHeight", func(l Limits) int64 { return int64(l.MaxLadderHeight) }},
		{"ExportsPerDay", func(l Limits) int64 { return int64(l.ExportsPerDay) }},
		{"StudioVersionAutoKeep", func(l Limits) int64 { return int64(l.StudioVersionAutoKeep) }},
		{"ResultRetentionHours", func(l Limits) int64 { return int64(l.ResultRetentionHours) }},
		// Aperture (MM95).
		{"PhotoProjects", func(l Limits) int64 { return unlimitedHigh(l.PhotoProjects) }},
		{"PhotoMaxMegapixels", func(l Limits) int64 { return int64(l.PhotoMaxMegapixels) }},
		{"PhotoBatch", func(l Limits) int64 { return int64(l.PhotoBatch) }},
		{"PhotoPresets", func(l Limits) int64 { return unlimitedHigh(l.PhotoPresets) }},                 // MM103
		{"PhotoContentLayers", func(l Limits) int64 { return int64(l.PhotoContentLayers) }},             // MM221
		{"AssistantTurns", func(l Limits) int64 { return unlimitedHigh(l.AssistantTurns) }},             // MM104
		{"ConnectorCallsPerDay", func(l Limits) int64 { return unlimitedHigh(l.ConnectorCallsPerDay) }}, // MM208
		{"RestoreClipSeconds", func(l Limits) int64 { return int64(l.RestoreClipSeconds) }},             // MM236
		{"RestoreLongSeconds", func(l Limits) int64 { return int64(l.RestoreLongSeconds) }},             // MM236
		// Motion (MM43).
		{"VectorExportsPerDay", func(l Limits) int64 { return unlimitedHigh(l.VectorExportsPerDay) }},
		{"VectorProjects", func(l Limits) int64 { return unlimitedHigh(l.VectorProjects) }},
		{
			// 0 = no duration cap, which sorts above every finite cap.
			"VectorMaxDurationMs",
			func(l Limits) int64 {
				if l.VectorMaxDurationMs == 0 {
					return int64(^uint64(0) >> 1)
				}
				return int64(l.VectorMaxDurationMs)
			},
		},
		// Raster caps are plain numbers: a tier with no raster format carries 0.
		{"VectorVideo.MaxHeight", func(l Limits) int64 { return int64(l.VectorVideo.MaxHeight) }},
		{"VectorVideo.MaxFps", func(l Limits) int64 { return int64(l.VectorVideo.MaxFps) }},
		{"VectorVideo.MaxSeconds", func(l Limits) int64 { return int64(l.VectorVideo.MaxSeconds) }},
		{
			// -1 means unlimited, which sorts above every finite value.
			"StudioProjects",
			func(l Limits) int64 {
				if l.StudioProjects == Unlimited {
					return int64(^uint64(0) >> 1)
				}
				return int64(l.StudioProjects)
			},
		},
	}

	for _, f := range fields {
		for i := 1; i < len(ladder); i++ {
			lo, hi := f.get(r.For(ladder[i-1])), f.get(r.For(ladder[i]))
			if lo > hi {
				t.Errorf("%s is not non-decreasing: %s=%d > %s=%d", f.name, ladder[i-1], lo, ladder[i], hi)
			}
		}
	}

	bools := []struct {
		name string
		get  func(Limits) bool
	}{
		{"PriorityGPU", func(l Limits) bool { return l.PriorityGPU }},
		{"AdsRemoved", func(l Limits) bool { return l.AdsRemoved }},
	}
	for _, b := range bools {
		for i := 1; i < len(ladder); i++ {
			if b.get(r.For(ladder[i-1])) && !b.get(r.For(ladder[i])) {
				t.Errorf("%s is not non-decreasing: %s has it, %s does not", b.name, ladder[i-1], ladder[i])
			}
		}
	}
}

// Pro (MM39, design PRO_TIER.md §2.3; AI 200 since MM90): ops 700, AI 200, exports 700, the top
// Motion row (MM49, TestProVectorRow), every other cap equal to Premium,
// priority GPU and no ads.
func TestProRow(t *testing.T) {
	r := testRegistry(t)
	pro, premium := r.For(TierPro), r.For(TierPremium)
	if pro.OpsPerDay != 700 || pro.AIOpsPerDay != 200 || pro.ExportsPerDay != 700 {
		t.Fatalf("pro allowances = ops %d / ai %d / exports %d, want 700 / 200 / 700", pro.OpsPerDay, pro.AIOpsPerDay, pro.ExportsPerDay)
	}
	same := premium
	same.OpsPerDay, same.AIOpsPerDay, same.ExportsPerDay = pro.OpsPerDay, pro.AIOpsPerDay, pro.ExportsPerDay
	same.VectorExportsPerDay, same.VectorFormats, same.VectorProjects = pro.VectorExportsPerDay, pro.VectorFormats, pro.VectorProjects
	same.VectorMaxDurationMs, same.VectorVideo = pro.VectorMaxDurationMs, pro.VectorVideo
	// MM95: Pro's own Aperture row (unlimited projects, batch 25).
	same.PhotoProjects, same.PhotoMaxMegapixels, same.PhotoBatch = pro.PhotoProjects, pro.PhotoMaxMegapixels, pro.PhotoBatch
	same.PhotoPresets = pro.PhotoPresets                 // MM103
	same.PhotoContentLayers = pro.PhotoContentLayers     // MM221 (32 both)
	same.CaptionLooksSaved = pro.CaptionLooksSaved       // MM122: unlimited vs 10
	same.AssistantTurns = pro.AssistantTurns             // MM104: Medi 150 vs 50
	same.ConnectorCallsPerDay = pro.ConnectorCallsPerDay // MM208: 600 vs 200
	// MM74: Pro's own summary row (96 frames, deep synthesis).
	same.SummaryMaxFrames, same.SummaryDeep = pro.SummaryMaxFrames, pro.SummaryDeep
	// MM77: Pro has its own voices row (design VOICES.md §4.3).
	same.VoicesSaved, same.VoicesMaxSeconds, same.VoicesConvert, same.VoicesConvertMaxSeconds =
		pro.VoicesSaved, pro.VoicesMaxSeconds, pro.VoicesConvert, pro.VoicesConvertMaxSeconds
	// MM120: Pro's Darkroom formats add AV1, ProRes, FLAC and 24-bit PCM.
	same.StudioFormats = pro.StudioFormats
	// MM236: Pro restores long videos of 10 minutes against Premium's 5.
	same.RestoreLongSeconds = pro.RestoreLongSeconds
	if pro != same {
		t.Fatalf("pro must equal premium apart from ops/ai/exports, the Motion, summary, voices, Darkroom format and long-restore rows:\n pro     %+v\n premium %+v", pro, premium)
	}
	if !pro.PriorityGPU || !pro.AdsRemoved || pro.RateLimitExempt {
		t.Fatalf("pro flags wrong: %+v", pro)
	}
}

// Every TIER_PRO_* cap that defaults to Premium follows a retuned Premium, so
// the ladder cannot invert when only Premium is changed.
func TestProCapsFollowPremiumAndOverride(t *testing.T) {
	t.Setenv("TIER_PREMIUM_MAX_VIDEO_SECONDS", "9000")
	t.Setenv("TIER_PREMIUM_STUDIO_PROJECTS", "40")
	t.Setenv("TIER_PRO_MAX_FILE_BYTES", "8589934592")
	t.Setenv("TIER_PRO_OPS_PER_DAY", "900")
	r := testRegistry(t)
	pro := r.For(TierPro)
	if pro.MaxVideoSeconds != 9000 || pro.StudioProjects != 40 {
		t.Fatalf("pro must inherit retuned premium caps: %+v", pro)
	}
	if pro.MaxFileBytes != 8589934592 || pro.OpsPerDay != 900 || pro.ExportsPerDay != 900 {
		t.Fatalf("pro overrides ignored: %+v", pro)
	}
}

func TestRankAndPaid(t *testing.T) {
	order := []Tier{TierAnonymous, TierFree, TierPremium, TierPro, TierOperator}
	for i := 1; i < len(order); i++ {
		if Rank(order[i-1]) >= Rank(order[i]) {
			t.Errorf("Rank(%s) >= Rank(%s)", order[i-1], order[i])
		}
	}
	if Rank(Tier("enterprise")) >= Rank(TierAnonymous) {
		t.Error("an unknown tier must rank below anonymous")
	}
	for tier, want := range map[Tier]bool{TierAnonymous: false, TierFree: false, TierPremium: true, TierPro: true, TierOperator: false} {
		if Paid(tier) != want {
			t.Errorf("Paid(%s) = %v", tier, !want)
		}
	}
	if !Valid(TierPro) {
		t.Error("Valid(pro) must be true")
	}
}

// TestPublishedMatrix pins the numbers /pricing shows. If a default changes,
// this test changes with it — deliberately, in the same commit.
func TestPublishedMatrix(t *testing.T) {
	r := testRegistry(t)

	want := map[Tier]Limits{
		TierAnonymous: {
			OpsPerDay: 5, AIOpsPerDay: 3, ExportsPerDay: 5,
			MaxFileBytes: 200 * 1024 * 1024, MaxVideoSeconds: 300,
			MaxOutputHeight: 1080, MaxLadderHeight: 720,
			StudioProjects: 1, StudioVersionAutoKeep: 20, PriorityGPU: false,
			ResultRetentionHours: 24, AdsRemoved: false,
			VectorExportsPerDay: 2, VectorFormats: "svg_animated", VectorProjects: 1,
			VectorMaxDurationMs: 10000,
			PhotoProjects:       0, PhotoMaxMegapixels: 12, PhotoBatch: 0, PhotoPresets: 0, PhotoContentLayers: 8, // MM95, MM103, MM221
		},
		TierFree: {
			OpsPerDay: 30, AIOpsPerDay: 10, ExportsPerDay: 30,
			MaxFileBytes: 1024 * 1024 * 1024, MaxVideoSeconds: 1200,
			MaxOutputHeight: 1440, MaxLadderHeight: 1080,
			StudioProjects: 5, StudioVersionAutoKeep: 20, PriorityGPU: false,
			ResultRetentionHours: 168, AdsRemoved: false,
			SummaryMaxFrames:    24, // MM74
			VectorExportsPerDay: 5, VectorProjects: 3,
			VectorFormats: "svg_animated,lottie,import_lottie,import_svg_vectorize",
			PhotoProjects: 5, PhotoMaxMegapixels: 12, PhotoBatch: 3, PhotoPresets: 10, PhotoContentLayers: 8, AssistantTurns: 5, // MM95, MM103, MM221, MM104
			ConnectorCallsPerDay: 20, // MM208
		},
		TierPremium: {
			OpsPerDay: 300, AIOpsPerDay: 100, ExportsPerDay: 300,
			MaxFileBytes: 5 * 1024 * 1024 * 1024, MaxVideoSeconds: 7200,
			MaxOutputHeight: 2160, MaxLadderHeight: 2160,
			StudioProjects: Unlimited, StudioVersionAutoKeep: 20, PriorityGPU: true,
			ResultRetentionHours: 720, AdsRemoved: true,
			SummaryMaxFrames:    48, // MM74
			VectorExportsPerDay: 30, VectorProjects: 25,
			VectorFormats: "svg_animated,lottie,react_tsx,js_ts,flutter,gif,import_lottie,import_svg_vectorize",
			VectorVideo:   VectorVideo{MaxHeight: 720, MaxSeconds: 15},
			PhotoProjects: 50, PhotoMaxMegapixels: 120, PhotoBatch: 10, PhotoPresets: 100, PhotoContentLayers: 32, AssistantTurns: 50, // MM95, MM103, MM221, MM104
			ConnectorCallsPerDay: 200,                         // MM208
			CaptionWordEdit:      true, CaptionLooksSaved: 10, // MM122
		},
		TierPro: {
			OpsPerDay: 700, AIOpsPerDay: 200, ExportsPerDay: 700,
			MaxFileBytes: 5 * 1024 * 1024 * 1024, MaxVideoSeconds: 7200,
			MaxOutputHeight: 2160, MaxLadderHeight: 2160,
			StudioProjects: Unlimited, StudioVersionAutoKeep: 20, PriorityGPU: true,
			ResultRetentionHours: 720, AdsRemoved: true,
			// MM74: 96 frames and deep synthesis.
			SummaryMaxFrames: 96, SummaryDeep: true,
			// MM49: Pro's own Motion row (design §3.4).
			VectorExportsPerDay: 150, VectorProjects: Unlimited,
			VectorFormats: "svg_animated,lottie,react_tsx,js_ts,flutter,gif,png_sequence,mp4,webm,import_lottie,import_svg_vectorize",
			VectorVideo:   VectorVideo{MaxHeight: 2160, MaxFps: 60, MaxSeconds: 60},
			PhotoProjects: Unlimited, PhotoMaxMegapixels: 120, PhotoBatch: 25, PhotoPresets: Unlimited, PhotoContentLayers: 32, AssistantTurns: 150, // MM95, MM103, MM221, MM104
			ConnectorCallsPerDay: 600,                                // MM208
			CaptionWordEdit:      true, CaptionLooksSaved: Unlimited, // MM122
		},
	}

	// MM118 Darkroom output row (design DARKROOM_OUTPUTS_AND_CAPTIONS.md §3.4):
	// anonymous loses HEVC; Premium adds MOV, MKV and Advanced; Pro = Premium.
	// MM119 (§4): Premium adds WebM, VP9, Opus/Vorbis, .opus and embedded subs.
	for tier, row := range map[Tier]struct {
		formats  StudioFormatSet
		advanced bool
	}{
		TierAnonymous: {"mp4,mp3,wav,h264,aac,pcm_s16le", false},
		TierFree:      {"mp4,mp3,wav,h264,hevc,aac,pcm_s16le", false},
		// MM119: Premium adds WebM, .opus, VP9, Vorbis and embedded subtitles.
		TierPremium: {"mp4,mov,mkv,webm,mp3,wav,opus,h264,hevc,vp9,aac,pcm_s16le,vorbis,subs_embedded", true},
		// MM120: Pro adds AV1, ProRes, FLAC and 24-bit PCM (Pro only).
		TierPro: {"mp4,mov,mkv,webm,mp3,wav,opus,flac,h264,hevc,vp9,av1,prores,aac,pcm_s16le,vorbis,pcm_s24le,subs_embedded", true},
	} {
		l := want[tier]
		l.StudioFormats, l.StudioAdvanced = row.formats, row.advanced
		want[tier] = l
	}

	// MM236 restoration row (confirmed by Mitch 2026-12-11): anonymous keeps
	// the pre-MM236 comparison clip (RESTORE_MAX_CLIP_SECONDS, 15), every
	// account compares 30 s, and Premium and Pro restore long videos of 5 and
	// 10 minutes.
	for tier, row := range map[Tier][2]int{
		TierAnonymous: {15, 0},
		TierFree:      {30, 0},
		TierPremium:   {30, 300},
		TierPro:       {30, 600},
	} {
		l := want[tier]
		l.RestoreClipSeconds, l.RestoreLongSeconds = row[0], row[1]
		want[tier] = l
	}

	// MM77 voices row (design VOICES.md §4.3), overlaid so the literals above
	// stay one per feature.
	for tier, v := range wantVoices {
		l := want[tier]
		l.VoicesSaved, l.VoicesMaxSeconds, l.VoicesConvert, l.VoicesConvertMaxSeconds = v.VoicesSaved, v.VoicesMaxSeconds, v.VoicesConvert, v.VoicesConvertMaxSeconds
		want[tier] = l
	}

	for tier, expected := range want {
		if got := r.For(tier); got != expected {
			t.Errorf("limits for %q:\n got  %+v\n want %+v", tier, got, expected)
		}
	}
}

// An unrecognised tier must land on the most restrictive setting, never on a
// zero-value Limits (which would read as "no limit at all" to a caller that
// only checks `> 0`).
func TestForUnknownTierFallsBackToAnonymous(t *testing.T) {
	r := testRegistry(t)
	if got, want := r.For(Tier("nonsense")), r.For(TierAnonymous); got != want {
		t.Fatalf("For(unknown) = %+v, want the anonymous limits %+v", got, want)
	}
}

// By default export's allowance equals ops for every tier, so adding the
// explicit knob changed no behaviour.
func TestExportsPerDayDefaultsToOps(t *testing.T) {
	r := testRegistry(t)
	for _, tier := range All() {
		l := r.For(tier)
		if l.ExportsPerDay != l.OpsPerDay {
			t.Errorf("%s: exportsPerDay=%d, want opsPerDay=%d", tier, l.ExportsPerDay, l.OpsPerDay)
		}
	}
	if op := r.For(TierOperator); op.ExportsPerDay != Unlimited {
		t.Errorf("operator exportsPerDay = %d, want Unlimited", op.ExportsPerDay)
	}
}

func TestExportsPerDayOverride(t *testing.T) {
	t.Setenv("TIER_FREE_EXPORTS_PER_DAY", "3")
	t.Setenv("TIER_ANON_EXPORTS_PER_DAY", "2")
	t.Setenv("TIER_PREMIUM_EXPORTS_PER_DAY", "99")
	r := testRegistry(t)
	if got := r.For(TierFree); got.ExportsPerDay != 3 || got.OpsPerDay != 30 {
		t.Errorf("free: %+v", got)
	}
	if got := r.For(TierAnonymous).ExportsPerDay; got != 2 {
		t.Errorf("anon exports = %d", got)
	}
	if got := r.For(TierPremium).ExportsPerDay; got != 99 {
		t.Errorf("premium exports = %d", got)
	}
}

// unlimitedHigh sorts the -1 "unlimited" sentinel above every finite value.
func unlimitedHigh(v int) int64 {
	if v == Unlimited {
		return int64(^uint64(0) >> 1)
	}
	return int64(v)
}

// Motion formats are a cumulative ladder: tier N+1 can do everything tier N
// can (design §3.4 "+ Lottie", "+ code exports"). Operator has every format.
func TestVectorFormatsAreSupersets(t *testing.T) {
	r := testRegistry(t)
	ladder := append(All(), TierOperator)
	for i := 1; i < len(ladder); i++ {
		lo, hi := r.For(ladder[i-1]).VectorFormats, r.For(ladder[i]).VectorFormats
		if !hi.SupersetOf(lo) {
			t.Errorf("%s formats %v are not a superset of %s formats %v", ladder[i], hi.List(), ladder[i-1], lo.List())
		}
	}
	if got := r.For(TierOperator).VectorFormats.List(); len(got) != len(AllVectorFormats()) {
		t.Errorf("operator formats = %v, want all %d", got, len(AllVectorFormats()))
	}
	for _, tier := range ladder {
		if r.For(tier).VectorFormats.Has(VectorFormatSVGStatic) {
			t.Errorf("%s: svg_static is uncounted and must never be in a format set", tier)
		}
	}
}

// An env override can widen a tier but can never make a higher tier lose a
// format the lower one has (the union keeps the ladder).
func TestVectorFormatsOverrideKeepsLadder(t *testing.T) {
	t.Setenv("TIER_FREE_VECTOR_FORMATS", "svg_animated,mp4,bogus")
	t.Setenv("TIER_PREMIUM_VECTOR_FORMATS", "gif")
	r := testRegistry(t)
	free, premium := r.For(TierFree).VectorFormats, r.For(TierPremium).VectorFormats
	if !free.Has(VectorFormatMP4) || free.Has("bogus") || free.Has(VectorFormatLottie) {
		t.Fatalf("free formats = %v", free.List())
	}
	if !premium.Has(VectorFormatGIF) || !premium.Has(VectorFormatMP4) || !premium.Has(VectorFormatSVGAnimated) {
		t.Fatalf("premium must keep free's formats: %v", premium.List())
	}
}

// Pro's Motion row (MM49): its own env, formats unioned on top of Premium's,
// so an override can add to Pro but never drop a Premium format.
func TestProVectorRow(t *testing.T) {
	t.Setenv("TIER_PREMIUM_VECTOR_EXPORTS_PER_DAY", "44")
	r := testRegistry(t)
	pro, premium := r.For(TierPro), r.For(TierPremium)
	if pro.VectorExportsPerDay != 150 {
		t.Errorf("pro vector exports = %d, want its own default 150 (not premium's 44)", pro.VectorExportsPerDay)
	}
	if !pro.VectorFormats.SupersetOf(premium.VectorFormats) {
		t.Errorf("pro formats %v must include premium's %v", pro.VectorFormats.List(), premium.VectorFormats.List())
	}
	for _, f := range []string{VectorFormatPNGSequence, VectorFormatMP4, VectorFormatWebM} {
		if !pro.VectorFormats.Has(f) || premium.VectorFormats.Has(f) {
			t.Errorf("%s must be Pro-only by default (pro %v, premium %v)", f, pro.VectorFormats.List(), premium.VectorFormats.List())
		}
	}
	if pro.VectorProjects != Unlimited || pro.VectorVideo != (VectorVideo{MaxHeight: 2160, MaxFps: 60, MaxSeconds: 60}) {
		t.Errorf("pro projects/video = %d %+v", pro.VectorProjects, pro.VectorVideo)
	}
}

func TestProVectorEnvOverrides(t *testing.T) {
	t.Setenv("TIER_PRO_VECTOR_EXPORTS_PER_DAY", "200")
	t.Setenv("TIER_PRO_VECTOR_FORMATS", "mp4")
	t.Setenv("TIER_PRO_VECTOR_PROJECTS", "100")
	t.Setenv("TIER_PRO_VECTOR_VIDEO_MAX_HEIGHT", "1440")
	t.Setenv("TIER_PRO_VECTOR_VIDEO_MAX_FPS", "30")
	t.Setenv("TIER_PRO_VECTOR_VIDEO_MAX_SECONDS", "30")
	r := testRegistry(t)
	pro, premium := r.For(TierPro), r.For(TierPremium)
	if pro.VectorExportsPerDay != 200 || pro.VectorProjects != 100 {
		t.Errorf("pro exports/projects = %d/%d", pro.VectorExportsPerDay, pro.VectorProjects)
	}
	if pro.VectorVideo != (VectorVideo{MaxHeight: 1440, MaxFps: 30, MaxSeconds: 30}) {
		t.Errorf("pro video = %+v", pro.VectorVideo)
	}
	// The override names only mp4, yet Pro keeps every Premium format (union).
	if !pro.VectorFormats.Has(VectorFormatMP4) || pro.VectorFormats.Has(VectorFormatWebM) || !pro.VectorFormats.SupersetOf(premium.VectorFormats) {
		t.Errorf("pro formats = %v", pro.VectorFormats.List())
	}
	// Operator still derives every format from the deployment, not from Pro's env.
	if len(r.For(TierOperator).VectorFormats.List()) != len(AllVectorFormats()) {
		t.Error("operator must keep every format")
	}
}

func TestOperatorVectorRow(t *testing.T) {
	r := testRegistry(t)
	op := r.For(TierOperator)
	if op.VectorExportsPerDay != Unlimited || op.VectorProjects != Unlimited || op.VectorMaxDurationMs != 0 {
		t.Fatalf("operator vector allowances: %+v", op)
	}
	if op.VectorVideo.MaxHeight != DeploymentMaxOutputHeight || op.VectorVideo.MaxFps != DeploymentMaxVectorFps {
		t.Fatalf("operator video cap = %+v, want the deployment ceilings", op.VectorVideo)
	}
}

func TestVectorEnvOverrides(t *testing.T) {
	t.Setenv("TIER_ANON_VECTOR_EXPORTS_PER_DAY", "4")
	t.Setenv("TIER_FREE_VECTOR_PROJECTS", "-1")
	t.Setenv("TIER_PREMIUM_VECTOR_VIDEO_MAX_FPS", "30")
	r := testRegistry(t)
	if got := r.For(TierAnonymous).VectorExportsPerDay; got != 4 {
		t.Errorf("anon vector exports = %d", got)
	}
	if got := r.For(TierFree).VectorProjects; got != Unlimited {
		t.Errorf("free vector projects = %d", got)
	}
	if got := r.For(TierPremium).VectorVideo.MaxFps; got != 30 {
		t.Errorf("premium video fps = %d", got)
	}
}

func TestFormatSetJSON(t *testing.T) {
	set := NewFormatSet("gif", "svg_animated", "gif", "svg_static")
	b, err := json.Marshal(struct {
		F FormatSet `json:"f"`
	}{set})
	if err != nil || string(b) != `{"f":["svg_animated","gif"]}` {
		t.Fatalf("marshal = %s, %v", b, err)
	}
	var back struct {
		F FormatSet `json:"f"`
	}
	if err := json.Unmarshal(b, &back); err != nil || back.F != set {
		t.Fatalf("unmarshal = %q, %v", back.F, err)
	}
	if b, _ := json.Marshal(FormatSet("")); string(b) != "[]" {
		t.Fatalf("empty set = %s, want []", b)
	}
}

// MM74: summary frame budgets anonymous 0 / free 24 / premium 48 / pro 96,
// deep synthesis Pro only; operator inherits Pro's row; budgets never decrease.
func TestSummaryLimits(t *testing.T) {
	r := testRegistry(t)
	want := map[Tier]struct {
		frames int
		deep   bool
	}{
		TierAnonymous: {0, false},
		TierFree:      {24, false},
		TierPremium:   {48, false},
		TierPro:       {96, true},
		TierOperator:  {96, true},
	}
	for tier, w := range want {
		l := r.For(tier)
		if l.SummaryMaxFrames != w.frames || l.SummaryDeep != w.deep {
			t.Errorf("%s: frames %d deep %v, want %d %v", tier, l.SummaryMaxFrames, l.SummaryDeep, w.frames, w.deep)
		}
	}
	ladder := All()
	for i := 1; i < len(ladder); i++ {
		lo, hi := r.For(ladder[i-1]), r.For(ladder[i])
		if lo.SummaryMaxFrames > hi.SummaryMaxFrames {
			t.Errorf("SummaryMaxFrames decreases from %s to %s", ladder[i-1], ladder[i])
		}
		if lo.SummaryDeep && !hi.SummaryDeep {
			t.Errorf("SummaryDeep lost from %s to %s", ladder[i-1], ladder[i])
		}
	}
	// Both fields are in the limits JSON the UI reads.
	raw, _ := json.Marshal(r.For(TierFree))
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["summaryMaxFrames"] != 24.0 || m["summaryDeep"] != false {
		t.Errorf("limits JSON: %v / %v", m["summaryMaxFrames"], m["summaryDeep"])
	}
}

func TestSummaryLimitsEnvOverride(t *testing.T) {
	t.Setenv("TIER_FREE_SUMMARY_MAX_FRAMES", "12")
	t.Setenv("TIER_ANON_SUMMARY_MAX_FRAMES", "6")
	r := New(config.Load())
	if r.For(TierFree).SummaryMaxFrames != 12 || r.For(TierAnonymous).SummaryMaxFrames != 6 {
		t.Errorf("overrides not applied: free %d anon %d", r.For(TierFree).SummaryMaxFrames, r.For(TierAnonymous).SummaryMaxFrames)
	}
}

// MM95: the Aperture ladder (decided 2026-11-03): projects 0 / 5 / 50 / unlimited,
// export cap 12 / 12 / 120 / 120 MP, batch 0 / 3 / 10 / 25. Non-decreasing is
// also asserted by TestLimitsAreMonotonic; this pins the numbers, the operator
// derivation and the env overrides.
func TestPhotoTierLadder(t *testing.T) {
	r := testRegistry(t)
	want := map[Tier][3]int{
		TierAnonymous: {0, 12, 0}, TierFree: {5, 12, 3}, TierPremium: {50, 120, 10}, TierPro: {Unlimited, 120, 25},
	}
	for tier, w := range want {
		l := r.For(tier)
		if l.PhotoProjects != w[0] || l.PhotoMaxMegapixels != w[1] || l.PhotoBatch != w[2] {
			t.Errorf("%s photo row = %d/%d/%d, want %v", tier, l.PhotoProjects, l.PhotoMaxMegapixels, l.PhotoBatch, w)
		}
	}
	op, pro := r.For(TierOperator), r.For(TierPro)
	if op.PhotoProjects != Unlimited || op.PhotoMaxMegapixels != pro.PhotoMaxMegapixels || op.PhotoBatch != pro.PhotoBatch {
		t.Errorf("operator photo row %d/%d/%d must derive from pro %d/%d/%d",
			op.PhotoProjects, op.PhotoMaxMegapixels, op.PhotoBatch, pro.PhotoProjects, pro.PhotoMaxMegapixels, pro.PhotoBatch)
	}
}

func TestPhotoTierEnvOverrides(t *testing.T) {
	t.Setenv("TIER_FREE_PHOTO_PROJECTS", "9")
	t.Setenv("TIER_PREMIUM_PHOTO_MAX_MEGAPIXELS", "64")
	t.Setenv("TIER_PRO_PHOTO_BATCH", "40")
	t.Setenv("TIER_ANON_PHOTO_PROJECTS", "0")
	r := testRegistry(t)
	if r.For(TierFree).PhotoProjects != 9 || r.For(TierPremium).PhotoMaxMegapixels != 64 || r.For(TierPro).PhotoBatch != 40 {
		t.Errorf("overrides not honoured: %+v %+v %+v", r.For(TierFree), r.For(TierPremium), r.For(TierPro))
	}
	if r.For(TierAnonymous).PhotoProjects != 0 {
		t.Error("anonymous keeps no server projects")
	}
	if r.For(TierOperator).PhotoBatch != 40 {
		t.Error("operator derives from the (overridden) Pro row")
	}
}

// MM103: the preset cap ladder (PROPOSED, not yet confirmed by Mitch): 0 / 10 /
// 100 / unlimited; operator unlimited; env overrides.
func TestPhotoPresetsTierLadder(t *testing.T) {
	r := testRegistry(t)
	want := map[Tier]int{TierAnonymous: 0, TierFree: 10, TierPremium: 100, TierPro: Unlimited, TierOperator: Unlimited}
	for tier, w := range want {
		if got := r.For(tier).PhotoPresets; got != w {
			t.Errorf("%s photoPresets = %d, want %d", tier, got, w)
		}
	}
	t.Setenv("TIER_FREE_PHOTO_PRESETS", "7")
	t.Setenv("TIER_ANON_PHOTO_PRESETS", "0")
	r = testRegistry(t)
	if r.For(TierFree).PhotoPresets != 7 || r.For(TierAnonymous).PhotoPresets != 0 {
		t.Error("env overrides not honoured")
	}
}

// MM221: content (text) layers per Aperture doc, 8 / 8 / 32 / 32 (Mitch,
// 2026-12-10); operator as Pro; env overrides.
func TestPhotoContentLayersTierLadder(t *testing.T) {
	r := testRegistry(t)
	want := map[Tier]int{TierAnonymous: 8, TierFree: 8, TierPremium: 32, TierPro: 32, TierOperator: 32}
	for tier, w := range want {
		if got := r.For(tier).PhotoContentLayers; got != w {
			t.Errorf("%s photoContentLayers = %d, want %d", tier, got, w)
		}
	}
	t.Setenv("TIER_FREE_PHOTO_CONTENT_LAYERS", "4")
	t.Setenv("TIER_PRO_PHOTO_CONTENT_LAYERS", "16")
	r = testRegistry(t)
	if r.For(TierFree).PhotoContentLayers != 4 || r.For(TierPro).PhotoContentLayers != 16 {
		t.Error("env overrides not honoured")
	}
}

// MM104: Medi copilot turns are 0 / 5 / 50 / 150 (proposed, design §11) and
// uncounted for the operator; anonymous is 0 whatever the env says.
func TestAssistantTurnsRow(t *testing.T) {
	t.Setenv("TIER_ANON_ASSISTANT_TURNS_PER_DAY", "9")
	r := testRegistry(t)
	for tier, want := range map[Tier]int{TierAnonymous: 0, TierFree: 5, TierPremium: 50, TierPro: 150, TierOperator: Unlimited} {
		if got := r.For(tier).AssistantTurns; got != want {
			t.Errorf("%s assistantTurns = %d, want %d", tier, got, want)
		}
	}
}

// MM208: /api/tiers serves connectorCallsPerDay (0/20/200/600 by default,
// Mitch 2026-12-09); guests are 0 whatever the env says; the operator is
// unlimited.
func TestConnectorCallsPerDay(t *testing.T) {
	cfg := &config.Config{Connector: config.ConnectorConfig{TierFreeCalls: 20, TierPremiumCalls: 200, TierProCalls: 600}}
	r := New(cfg)
	for tier, want := range map[Tier]int{TierAnonymous: 0, TierFree: 20, TierPremium: 200, TierPro: 600, TierOperator: Unlimited} {
		if got := r.For(tier).ConnectorCallsPerDay; got != want {
			t.Errorf("%s = %d, want %d", tier, got, want)
		}
	}
	b, _ := json.Marshal(r.For(TierFree))
	if !strings.Contains(string(b), `"connectorCallsPerDay":20`) {
		t.Errorf("/api/tiers JSON lacks connectorCallsPerDay: %s", b)
	}
}

// MM236: the restoration rows come from TIER_<T>_RESTORE_*; anonymous never has
// the long mode; the clip falls back to RESTORE_MAX_CLIP_SECONDS; operator
// takes the largest public row, or RESTORE_OPERATOR_LONG_SECONDS when larger.
func TestRestoreTierRows(t *testing.T) {
	t.Setenv("RESTORE_MAX_CLIP_SECONDS", "12")
	t.Setenv("TIER_FREE_RESTORE_CLIP_SECONDS", "30")
	t.Setenv("TIER_PREMIUM_RESTORE_CLIP_SECONDS", "30")
	t.Setenv("TIER_PRO_RESTORE_CLIP_SECONDS", "30")
	t.Setenv("TIER_ANON_RESTORE_LONG_SECONDS", "999")
	t.Setenv("TIER_PREMIUM_RESTORE_LONG_SECONDS", "300")
	t.Setenv("TIER_PRO_RESTORE_LONG_SECONDS", "600")
	r := New(config.Load())

	want := map[Tier][2]int{
		TierAnonymous: {12, 0},
		TierFree:      {30, 0},
		TierPremium:   {30, 300},
		TierPro:       {30, 600},
		TierOperator:  {30, 600},
	}
	for tier, w := range want {
		l := r.For(tier)
		if l.RestoreClipSeconds != w[0] || l.RestoreLongSeconds != w[1] {
			t.Errorf("%s: clip %d long %d, want %d %d", tier, l.RestoreClipSeconds, l.RestoreLongSeconds, w[0], w[1])
		}
	}

	t.Setenv("RESTORE_OPERATOR_LONG_SECONDS", "3600")
	if got := New(config.Load()).For(TierOperator).RestoreLongSeconds; got != 3600 {
		t.Errorf("operator long = %d, want the operator override 3600", got)
	}
}
