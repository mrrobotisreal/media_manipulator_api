// Package tiers is the single source of truth for what each account tier is
// allowed to do.
//
// Every number the product promises — operations per day, file size, video
// length, output resolution, transcode rungs, retention — resolves through
// here. Nothing else may hard-code a limit: the UI reads them from
// GET /api/tiers, /pricing renders that response, and the validators and quota
// middleware call For(). One table, one place to change it.
package tiers

import (
	"strings"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// Tier identifies an account level. Anonymous is not stored anywhere; it is
// what a caller gets when there is no user row behind the request.
type Tier string

const (
	TierAnonymous Tier = "anonymous"
	TierFree      Tier = "free"
	TierPremium   Tier = "premium"
	// TierPro is the top public rung (MM39, ADR-0011): Premium with higher
	// daily allowances. Sold through the same Checkout as Premium; granted by
	// the Stripe Price id (internal/billing.PriceTiers).
	TierPro Tier = "pro"
	// TierOperator is the site's own people — the owner and whoever they name
	// in OPERATOR_EMAILS. Nothing is counted, nothing is capped beyond the
	// deployment's physical ceilings, and the per-route abuse buckets are
	// skipped. It is NEVER stored: mm_users.tier cannot hold it, grant-tier
	// cannot grant it, and no client can ask for it. It exists only as the
	// result of Registry.ResolveFor on a request whose Firebase ID token
	// carries a VERIFIED email on the allowlist, re-derived on every request.
	TierOperator Tier = "operator"
)

// All returns the PUBLIC tiers in ascending order of capability. Used by the
// public /api/tiers endpoint so the UI never has to know the list. Operator is
// deliberately absent: it is not a plan anyone can get, so /pricing must not
// render it and the ladder's "unlocked by" copy must never name it.
func All() []Tier { return []Tier{TierAnonymous, TierFree, TierPremium, TierPro} }

// Valid reports whether t is a tier this package knows.
func Valid(t Tier) bool {
	switch t {
	case TierAnonymous, TierFree, TierPremium, TierPro, TierOperator:
		return true
	}
	return false
}

// Limits is the full capability set for one tier.
type Limits struct {
	OpsPerDay   int `json:"opsPerDay"`
	AIOpsPerDay int `json:"aiOpsPerDay"`
	// ExportsPerDay is the Content Studio export allowance: its own counter,
	// NOT drawn from OpsPerDay. Defaults equal OpsPerDay per tier.
	ExportsPerDay int `json:"exportsPerDay"`
	// MaxFileBytes caps a single upload.
	MaxFileBytes int64 `json:"maxFileBytes"`
	// MaxVideoSeconds caps source duration.
	MaxVideoSeconds int `json:"maxVideoSeconds"`
	// MaxOutputHeight caps the rendered output (1080 / 1440 / 2160).
	MaxOutputHeight int `json:"maxOutputHeight"`
	// MaxLadderHeight caps the tallest selectable transcode rung.
	MaxLadderHeight int `json:"maxLadderHeight"`
	// StudioProjects is the saved-project cap; -1 means unlimited.
	StudioProjects int `json:"studioProjects"`
	// StudioFormats (MM118) is the Darkroom output token capability set
	// (containers + codecs, TIER_<T>_STUDIO_FORMATS), cumulative up the ladder
	// like VectorFormats. StudioAdvanced (TIER_<T>_STUDIO_ADVANCED) unlocks the
	// Advanced picker: a combination no preset names, a non-default audio
	// bitrate or mono.
	StudioFormats  StudioFormatSet `json:"studioFormats"`
	StudioAdvanced bool            `json:"studioAdvanced"`
	// StudioVersionAutoKeep is how many automatic version-history checkpoints
	// are retained per project (manual versions are never pruned). Uniform
	// across tiers today; a possible future monetization lever (ADR ws/0001).
	StudioVersionAutoKeep int  `json:"studioVersionAutoKeep"`
	PriorityGPU           bool `json:"priorityGpu"`
	ResultRetentionHours  int  `json:"resultRetentionHours"`
	AdsRemoved            bool `json:"adsRemoved"`
	// RateLimitExempt skips the per-route hourly abuse buckets
	// (internal/limits.Limiter.Route). Only the operator tier sets it; the
	// global per-IP RPS guard still applies to everyone because it is DoS
	// protection, not a usage allowance.
	RateLimitExempt bool `json:"rateLimitExempt"`

	// Video summary (MM74). SummaryMaxFrames is the frame budget of one
	// summary (TIER_<T>_SUMMARY_MAX_FRAMES; anonymous 0 = sign-in required).
	// SummaryDeep allows depth "deep" (the larger synthesis model) when the
	// operator configured it; Pro only.
	SummaryMaxFrames int  `json:"summaryMaxFrames"`
	SummaryDeep      bool `json:"summaryDeep"`

	// Motion (vector, MM43). VectorExportsPerDay is its own daily counter
	// (metric vector_export), never drawn from OpsPerDay or ExportsPerDay.
	VectorExportsPerDay int `json:"vectorExportsPerDay"`
	// VectorFormats is the capability set of countable export formats.
	VectorFormats FormatSet `json:"vectorFormats"`
	// VectorProjects is the saved-project cap; -1 means unlimited. The
	// anonymous value (1) means "one browser-only project": the server never
	// stores an anonymous Motion project.
	VectorProjects int `json:"vectorProjects"`
	// VectorMaxDurationMs caps the animation duration of any counted export;
	// 0 means no cap (anonymous: 10 s).
	VectorMaxDurationMs int `json:"vectorMaxDurationMs"`
	// VectorVideo caps the raster exports (GIF, PNG sequence, MP4, WebM).
	VectorVideo VectorVideo `json:"vectorVideo"`

	// Aperture (photo, MM95, decided 2026-11-03). PhotoProjects is the server
	// project cap (-1 unlimited; anonymous 0: anonymous visitors have no server
	// projects, only one browser-local project). PhotoMaxMegapixels caps the
	// pixels of an export. PhotoBatch is the photos per batch apply (0 = no
	// batch). MaxOutputHeight does NOT apply to Aperture.
	PhotoProjects      int `json:"photoProjects"`
	PhotoMaxMegapixels int `json:"photoMaxMegapixels"`
	PhotoBatch         int `json:"photoBatch"`
	// PhotoPresets (MM103) is the saved-preset cap per account (-1 unlimited;
	// anonymous 0: guests keep presets in the browser only). Presets are settings:
	// no quota is charged.
	PhotoPresets int `json:"photoPresets"`
	// PhotoContentLayers (MM221) is the content (text) layers per Aperture doc
	// (TIER_<T>_PHOTO_CONTENT_LAYERS, 8/8/32/32). The sanitizer's hard ceiling
	// is photo.MaxContentLayers (32); the editor itself stays free.
	PhotoContentLayers int `json:"photoContentLayers"`

	// Darkroom caption depth (MM122, design DARKROOM_OUTPUTS_AND_CAPTIONS.md
	// §6.4). CaptionWordEdit unlocks the per-word timing and emphasis editor
	// (TIER_<T>_CAPTION_WORD_EDIT, false/false/true/true); an export of a
	// project whose owner lacks it ignores emphasis. CaptionLooksSaved is the
	// saved caption look cap per account (TIER_<T>_CAPTION_LOOKS, 0/0/10/-1;
	// -1 unlimited). Looks are settings: no quota is charged.
	CaptionWordEdit   bool `json:"captionWordEdit"`
	CaptionLooksSaved int  `json:"captionLooksSaved"`

	// AssistantTurns (MM104) is the daily Medi copilot allowance, metric
	// assistant_turns (TIER_<T>_ASSISTANT_TURNS_PER_DAY; anonymous 0 = sign-in
	// required, -1 unlimited). The guide is free and never counted.
	AssistantTurns int `json:"assistantTurns"`

	// ConnectorCallsPerDay (MM208) is the daily allowance of AI app connector
	// tool calls, metric connector_calls (TIER_<T>_CONNECTOR_CALLS_PER_DAY;
	// anonymous always 0 = sign-in required, -1 unlimited). An AI app's edits
	// never spend Medi's turns.
	ConnectorCallsPerDay int `json:"connectorCallsPerDay"`

	// Voices (MM77, design VOICES.md §4.3). Generations draw from AIOpsPerDay
	// and the shifter from OpsPerDay; these only cap size and saved voices.
	// VoicesSaved is the saved-voice cap (-1 unlimited; anonymous 0).
	VoicesSaved int `json:"voicesSaved"`
	// VoicesMaxSeconds caps generated seconds per request; the speak text cap
	// is VoicesMaxSeconds × VoiceCharsPerSecond.
	VoicesMaxSeconds int `json:"voicesMaxSeconds"`
	// VoicesConvert allows AI voice conversion; VoicesConvertMaxSeconds caps
	// the converted input's duration.
	VoicesConvert           bool `json:"voicesConvert"`
	VoicesConvertMaxSeconds int  `json:"voicesConvertMaxSeconds"`

	// AI video restoration (MM236). RestoreClipSeconds is the longest
	// comparison clip (Compare mode, up to six models;
	// TIER_<T>_RESTORE_CLIP_SECONDS). RestoreLongSeconds is the longest
	// long-video run (one model; TIER_<T>_RESTORE_LONG_SECONDS); 0 = not in the
	// plan, and anonymous is always 0. Both draw from AIOpsPerDay: one AI job
	// per started RESTORE_AI_JOB_SECONDS of clip.
	RestoreClipSeconds int `json:"restoreClipSeconds"`
	RestoreLongSeconds int `json:"restoreLongSeconds"`
}

// VoiceCharsPerSecond is the speech-rate estimate behind the speak text cap
// (design VOICES.md §5: text <= tier seconds × 18 characters).
const VoiceCharsPerSecond = 18

// DeploymentMaxVoiceSeconds is the voices ceiling the operator tier gets: the
// mm-voices service refuses text over 20000 characters (MAX_TEXT_CHARS), and
// 1110 s × 18 = 19980 stays under it.
const DeploymentMaxVoiceSeconds = 1110

// VoicesTextCap is the speak text cap in characters for a tier's limits.
func (l Limits) VoicesTextCap() int {
	if l.VoicesMaxSeconds <= 0 {
		return 0
	}
	return l.VoicesMaxSeconds * VoiceCharsPerSecond
}

// applyVoices fills the voices fields of one public tier from config.
func applyVoices(l Limits, row config.VoicesTierRow) Limits {
	l.VoicesSaved = row.Saved
	l.VoicesMaxSeconds = row.MaxSeconds
	l.VoicesConvert = row.Convert
	l.VoicesConvertMaxSeconds = row.ConvertMaxSeconds
	if !l.VoicesConvert {
		l.VoicesConvertMaxSeconds = 0
	}
	return l
}

// Unlimited is the sentinel StudioProjects, OpsPerDay and AIOpsPerDay use for
// "no cap". The quota middleware treats a non-positive allowance as
// "nothing to count", and the UI renders it as ∞.
const Unlimited = -1

// Registry holds the resolved limits for every tier. Built once from config at
// startup so a request never re-reads the environment.
type Registry struct {
	limits map[Tier]Limits
	// operators is the lowercased OPERATOR_EMAILS allowlist. Membership is the
	// ONLY way to become TierOperator.
	operators map[string]struct{}
}

// New builds the registry from configuration. The defaults in config.go are the
// published matrix; see the "Tier limits" block there.
func New(cfg *config.Config) *Registry {
	operators := make(map[string]struct{}, len(cfg.OperatorEmails))
	for _, email := range cfg.OperatorEmails {
		if e := strings.ToLower(strings.TrimSpace(email)); e != "" {
			operators[e] = struct{}{}
		}
	}
	r := &Registry{operators: operators, limits: map[Tier]Limits{
		TierAnonymous: {
			OpsPerDay:             cfg.TierAnonOpsPerDay,
			AIOpsPerDay:           cfg.TierAnonAIOpsPerDay,
			ExportsPerDay:         cfg.TierAnonExportsPerDay,
			MaxFileBytes:          cfg.TierAnonMaxFileBytes,
			MaxVideoSeconds:       cfg.TierAnonMaxVideoSeconds,
			MaxOutputHeight:       cfg.TierAnonMaxOutputHeight,
			MaxLadderHeight:       cfg.TierAnonMaxLadderHeight,
			StudioProjects:        cfg.TierAnonStudioProjects,
			StudioVersionAutoKeep: cfg.TierAnonStudioVersionAutoKeep,
			PriorityGPU:           false,
			ResultRetentionHours:  cfg.TierAnonRetentionHours,
			AdsRemoved:            false,
			VectorExportsPerDay:   cfg.TierAnonVectorExportsPerDay,
			VectorFormats:         NewFormatSet(cfg.TierAnonVectorFormats...),
			VectorProjects:        cfg.TierAnonVectorProjects,
			VectorMaxDurationMs:   cfg.TierAnonVectorMaxDurationMs,
			PhotoProjects:         cfg.TierAnonPhotoProjects, PhotoMaxMegapixels: cfg.TierAnonPhotoMaxMegapixels, PhotoBatch: cfg.TierAnonPhotoBatch, PhotoPresets: cfg.TierAnonPhotoPresets, PhotoContentLayers: cfg.TierAnonPhotoContentLayers,
			CaptionWordEdit: cfg.TierAnonCaptionWordEdit, CaptionLooksSaved: cfg.TierAnonCaptionLooks,
			VectorVideo: VectorVideo{
				MaxHeight: cfg.TierAnonVectorVideoMaxHeight, MaxFps: cfg.TierAnonVectorVideoMaxFps, MaxSeconds: cfg.TierAnonVectorVideoMaxSeconds,
			},
		},
		TierFree: {
			OpsPerDay:             cfg.TierFreeOpsPerDay,
			AIOpsPerDay:           cfg.TierFreeAIOpsPerDay,
			ExportsPerDay:         cfg.TierFreeExportsPerDay,
			MaxFileBytes:          cfg.TierFreeMaxFileBytes,
			MaxVideoSeconds:       cfg.TierFreeMaxVideoSeconds,
			MaxOutputHeight:       cfg.TierFreeMaxOutputHeight,
			MaxLadderHeight:       cfg.TierFreeMaxLadderHeight,
			StudioProjects:        cfg.TierFreeStudioProjects,
			StudioVersionAutoKeep: cfg.TierFreeStudioVersionAutoKeep,
			PriorityGPU:           false,
			ResultRetentionHours:  cfg.TierFreeRetentionHours,
			// Free accounts still see ads. Only Premium removes them — that is
			// the deal, and weakening it would cost the AdSense inventory the
			// whole free product is funded by.
			AdsRemoved:          false,
			VectorExportsPerDay: cfg.TierFreeVectorExportsPerDay,
			VectorFormats:       NewFormatSet(cfg.TierFreeVectorFormats...),
			VectorProjects:      cfg.TierFreeVectorProjects,
			VectorMaxDurationMs: cfg.TierFreeVectorMaxDurationMs,
			PhotoProjects:       cfg.TierFreePhotoProjects, PhotoMaxMegapixels: cfg.TierFreePhotoMaxMegapixels, PhotoBatch: cfg.TierFreePhotoBatch, PhotoPresets: cfg.TierFreePhotoPresets, PhotoContentLayers: cfg.TierFreePhotoContentLayers,
			CaptionWordEdit: cfg.TierFreeCaptionWordEdit, CaptionLooksSaved: cfg.TierFreeCaptionLooks,
			VectorVideo: VectorVideo{
				MaxHeight: cfg.TierFreeVectorVideoMaxHeight, MaxFps: cfg.TierFreeVectorVideoMaxFps, MaxSeconds: cfg.TierFreeVectorVideoMaxSeconds,
			},
		},
		TierPremium: {
			OpsPerDay:             cfg.TierPremiumOpsPerDay,
			AIOpsPerDay:           cfg.TierPremiumAIOpsPerDay,
			ExportsPerDay:         cfg.TierPremiumExportsPerDay,
			MaxFileBytes:          cfg.TierPremiumMaxFileBytes,
			MaxVideoSeconds:       cfg.TierPremiumMaxVideoSeconds,
			MaxOutputHeight:       cfg.TierPremiumMaxOutputHeight,
			MaxLadderHeight:       cfg.TierPremiumMaxLadderHeight,
			StudioProjects:        cfg.TierPremiumStudioProjects,
			StudioVersionAutoKeep: cfg.TierPremiumStudioVersionAutoKeep,
			PriorityGPU:           true,
			ResultRetentionHours:  cfg.TierPremiumRetentionHours,
			AdsRemoved:            true,
			VectorExportsPerDay:   cfg.TierPremiumVectorExportsPerDay,
			VectorFormats:         NewFormatSet(cfg.TierPremiumVectorFormats...),
			VectorProjects:        cfg.TierPremiumVectorProjects,
			VectorMaxDurationMs:   cfg.TierPremiumVectorMaxDurationMs,
			PhotoProjects:         cfg.TierPremiumPhotoProjects, PhotoMaxMegapixels: cfg.TierPremiumPhotoMaxMegapixels, PhotoBatch: cfg.TierPremiumPhotoBatch, PhotoPresets: cfg.TierPremiumPhotoPresets, PhotoContentLayers: cfg.TierPremiumPhotoContentLayers,
			CaptionWordEdit: cfg.TierPremiumCaptionWordEdit, CaptionLooksSaved: cfg.TierPremiumCaptionLooks,
			VectorVideo: VectorVideo{
				MaxHeight: cfg.TierPremiumVectorVideoMaxHeight, MaxFps: cfg.TierPremiumVectorVideoMaxFps, MaxSeconds: cfg.TierPremiumVectorVideoMaxSeconds,
			},
		},
		// Pro (MM39): higher ops / AI ops / exports; every other cap equals
		// Premium by default (TIER_PRO_* env overrides each).
		TierPro: {
			OpsPerDay:             cfg.TierProOpsPerDay,
			AIOpsPerDay:           cfg.TierProAIOpsPerDay,
			ExportsPerDay:         cfg.TierProExportsPerDay,
			MaxFileBytes:          cfg.TierProMaxFileBytes,
			MaxVideoSeconds:       cfg.TierProMaxVideoSeconds,
			MaxOutputHeight:       cfg.TierProMaxOutputHeight,
			MaxLadderHeight:       cfg.TierProMaxLadderHeight,
			StudioProjects:        cfg.TierProStudioProjects,
			StudioVersionAutoKeep: cfg.TierProStudioVersionAutoKeep,
			PriorityGPU:           true,
			ResultRetentionHours:  cfg.TierProRetentionHours,
			AdsRemoved:            true,
			// Motion (MM49): the top public Motion rung (design §3.4, PRO_TIER
			// §2.3). Formats are unioned with Premium's below.
			VectorExportsPerDay: cfg.TierProVectorExportsPerDay,
			VectorFormats:       NewFormatSet(cfg.TierProVectorFormats...),
			VectorProjects:      cfg.TierProVectorProjects,
			VectorMaxDurationMs: cfg.TierProVectorMaxDurationMs,
			PhotoProjects:       cfg.TierProPhotoProjects, PhotoMaxMegapixels: cfg.TierProPhotoMaxMegapixels, PhotoBatch: cfg.TierProPhotoBatch, PhotoPresets: cfg.TierProPhotoPresets, PhotoContentLayers: cfg.TierProPhotoContentLayers,
			CaptionWordEdit: cfg.TierProCaptionWordEdit, CaptionLooksSaved: cfg.TierProCaptionLooks,
			VectorVideo: VectorVideo{
				MaxHeight: cfg.TierProVectorVideoMaxHeight, MaxFps: cfg.TierProVectorVideoMaxFps, MaxSeconds: cfg.TierProVectorVideoMaxSeconds,
			},
		},
	}}
	// Motion formats are a cumulative ladder ("+ Lottie", "+ code exports" in
	// the design table): each tier's set is unioned with the one below, so an
	// env override can add formats to a tier but never make a higher tier
	// lose one the lower tier has.
	free := r.limits[TierFree]
	free.VectorFormats = free.VectorFormats.Union(r.limits[TierAnonymous].VectorFormats)
	r.limits[TierFree] = free
	premium := r.limits[TierPremium]
	premium.VectorFormats = premium.VectorFormats.Union(free.VectorFormats)
	r.limits[TierPremium] = premium
	pro := r.limits[TierPro]
	pro.VectorFormats = pro.VectorFormats.Union(premium.VectorFormats)
	r.limits[TierPro] = pro

	// Darkroom outputs (MM118): the same cumulative ladder as Motion's formats,
	// and Advanced once granted stays granted up the ladder.
	for t, row := range map[Tier]struct {
		formats  []string
		advanced bool
	}{
		TierAnonymous: {cfg.TierAnonStudioFormats, cfg.TierAnonStudioAdvanced},
		TierFree:      {cfg.TierFreeStudioFormats, cfg.TierFreeStudioAdvanced},
		TierPremium:   {cfg.TierPremiumStudioFormats, cfg.TierPremiumStudioAdvanced},
		TierPro:       {cfg.TierProStudioFormats, cfg.TierProStudioAdvanced},
	} {
		l := r.limits[t]
		l.StudioFormats = NewStudioFormatSet(row.formats...)
		l.StudioAdvanced = row.advanced
		r.limits[t] = l
	}
	prev := r.limits[TierAnonymous]
	for _, t := range []Tier{TierFree, TierPremium, TierPro} {
		l := r.limits[t]
		l.StudioFormats = l.StudioFormats.Union(prev.StudioFormats)
		l.StudioAdvanced = l.StudioAdvanced || prev.StudioAdvanced
		r.limits[t] = l
		prev = l
	}

	// Video summary (MM74): frame budgets per tier, deep synthesis for Pro.
	// Operator inherits Pro's row below.
	for t, frames := range map[Tier]int{
		TierAnonymous: cfg.VideoSummary.TierAnonMaxFrames,
		TierFree:      cfg.VideoSummary.TierFreeMaxFrames,
		TierPremium:   cfg.VideoSummary.TierPremiumMaxFrames,
		TierPro:       cfg.VideoSummary.TierProMaxFrames,
	} {
		l := r.limits[t]
		l.SummaryMaxFrames = frames
		l.SummaryDeep = t == TierPro
		r.limits[t] = l
	}

	// Medi (MM104): copilot turns per day. Anonymous is always 0 (sign-in).
	for t, n := range map[Tier]int{
		TierAnonymous: 0,
		TierFree:      cfg.Assistant.TierFreeTurns,
		TierPremium:   cfg.Assistant.TierPremiumTurns,
		TierPro:       cfg.Assistant.TierProTurns,
	} {
		l := r.limits[t]
		l.AssistantTurns = n
		r.limits[t] = l
	}

	// AI app connector (MM208): tool calls per day. Anonymous is always 0.
	for t, n := range map[Tier]int{
		TierAnonymous: 0,
		TierFree:      cfg.Connector.TierFreeCalls,
		TierPremium:   cfg.Connector.TierPremiumCalls,
		TierPro:       cfg.Connector.TierProCalls,
	} {
		l := r.limits[t]
		l.ConnectorCallsPerDay = n
		r.limits[t] = l
	}

	// Voices (MM77): one block for all four public rows. Anonymous can never
	// save a voice (no owner for the consent record), whatever the env says.
	vt := cfg.VoicesTiers
	for t, row := range map[Tier]config.VoicesTierRow{TierAnonymous: vt.Anon, TierFree: vt.Free, TierPremium: vt.Premium, TierPro: vt.Pro} {
		r.limits[t] = applyVoices(r.limits[t], row)
	}
	anon := r.limits[TierAnonymous]
	anon.VoicesSaved = 0
	r.limits[TierAnonymous] = anon

	// AI video restoration (MM236): one row per public plan. Anonymous never has
	// the long mode (config enforces it too).
	rt := cfg.RestoreTiers
	for t, row := range map[Tier]config.RestoreTierRow{TierAnonymous: rt.Anon, TierFree: rt.Free, TierPremium: rt.Premium, TierPro: rt.Pro} {
		l := r.limits[t]
		l.RestoreClipSeconds = row.ClipSeconds
		l.RestoreLongSeconds = row.LongSeconds
		if t == TierAnonymous {
			l.RestoreLongSeconds = 0
		}
		r.limits[t] = l
	}

	// Operator = Pro (the top public rung) with every allowance removed. Not configurable by
	// env on purpose: there is no economics to tune here, only "the owner can
	// test everything". The byte and duration caps are the deployment's own
	// physical ceilings, so the UI shows the real number rather than "—", and
	// the handlers' tighter-wins logic resolves to exactly that ceiling.
	operator := r.limits[TierPro]
	operator.OpsPerDay = Unlimited
	operator.AIOpsPerDay = Unlimited
	operator.ExportsPerDay = Unlimited
	operator.MaxOutputHeight = DeploymentMaxOutputHeight
	operator.MaxFileBytes = cfg.MaxFileSize
	operator.MaxVideoSeconds = cfg.MaxVideoDurationSeconds
	operator.StudioProjects = Unlimited
	operator.RateLimitExempt = true
	// Motion: every format, nothing counted, no project cap, raster caps at the
	// deployment ceilings only.
	operator.VectorExportsPerDay = Unlimited
	operator.VectorFormats = NewFormatSet(AllVectorFormats()...)
	// Darkroom outputs (MM118): every token and the Advanced picker.
	operator.StudioFormats = NewStudioFormatSet(AllStudioFormats()...)
	operator.StudioAdvanced = true
	operator.VectorProjects = Unlimited
	// Aperture (MM95): derived from Pro, no cap on saved projects.
	operator.PhotoProjects = Unlimited
	operator.PhotoPresets = Unlimited
	// Darkroom captions (MM122): the editor, no cap on saved looks.
	operator.CaptionWordEdit = true
	operator.CaptionLooksSaved = Unlimited
	// Medi (MM104): the operator is never counted.
	operator.AssistantTurns = Unlimited
	// AI app connector (MM208): the operator is never counted.
	operator.ConnectorCallsPerDay = Unlimited
	operator.VectorMaxDurationMs = 0
	operator.VectorVideo = VectorVideo{
		MaxHeight: DeploymentMaxOutputHeight, MaxFps: DeploymentMaxVectorFps, MaxSeconds: cfg.MaxVideoDurationSeconds,
	}
	// Voices (MM77): no saved-voice cap, conversion on, and the length caps at
	// the deployment's own ceilings (the service's text backstop; the upload
	// duration ceiling) so the UI shows a real number.
	operator.VoicesSaved = Unlimited
	operator.VoicesMaxSeconds = DeploymentMaxVoiceSeconds
	operator.VoicesConvert = true
	operator.VoicesConvertMaxSeconds = cfg.MaxVideoDurationSeconds
	// AI video restoration (MM236): the largest public row, so the owner can try
	// every length a visitor can; RESTORE_OPERATOR_LONG_SECONDS lets the owner
	// trial the long mode before any plan has it.
	for _, t := range All() {
		l := r.limits[t]
		if l.RestoreClipSeconds > operator.RestoreClipSeconds {
			operator.RestoreClipSeconds = l.RestoreClipSeconds
		}
		if l.RestoreLongSeconds > operator.RestoreLongSeconds {
			operator.RestoreLongSeconds = l.RestoreLongSeconds
		}
	}
	if cfg.RestoreOperatorLongSeconds > operator.RestoreLongSeconds {
		operator.RestoreLongSeconds = cfg.RestoreOperatorLongSeconds
	}
	r.limits[TierOperator] = operator
	return r
}

// IsOperator reports whether a verified identity is on the operator allowlist.
//
// Both conditions are load-bearing and neither is negotiable:
//
//   - The email must come from a Firebase ID token whose signature the Admin
//     SDK verified (the caller's job — middleware.OptionalFirebaseAuth). This
//     function never sees a request header.
//   - email_verified must be true. Firebase lets anyone create an
//     email/password account with any address they like; verification is what
//     proves they can read mail at it. Without this check, an attacker who
//     registers one of the allowlisted addresses before its owner does would
//     inherit the operator tier. Google sign-in always yields a verified email.
func (r *Registry) IsOperator(email string, emailVerified bool) bool {
	if r == nil || len(r.operators) == 0 || !emailVerified {
		return false
	}
	e := strings.ToLower(strings.TrimSpace(email))
	if e == "" {
		return false
	}
	_, ok := r.operators[e]
	return ok
}

// OperatorEligibility explains, for ONE identity, where it stands with the
// allowlist. It exists so the account page can say "you are on the list but
// your email is not verified" instead of silently showing the free tier — the
// failure mode that is otherwise indistinguishable from "the variable was not
// set". It is safe to return to the caller: it only ever describes the
// caller's own verified-token email, never the list.
type OperatorEligibility string

const (
	// OperatorEligibilityNone: not on the allowlist (or no allowlist).
	OperatorEligibilityNone OperatorEligibility = "none"
	// OperatorEligibilityUnverified: on the allowlist, but the token's
	// email_verified claim is false. Verifying the address is all that is
	// missing.
	OperatorEligibilityUnverified OperatorEligibility = "unverified"
	// OperatorEligibilityGranted: on the allowlist and verified — the request
	// resolved to TierOperator.
	OperatorEligibilityGranted OperatorEligibility = "granted"
)

// Eligibility is IsOperator with the reason attached. Same inputs, same
// trust requirements (a verified token's claims, never a request header).
func (r *Registry) Eligibility(email string, emailVerified bool) OperatorEligibility {
	if r == nil || len(r.operators) == 0 {
		return OperatorEligibilityNone
	}
	e := strings.ToLower(strings.TrimSpace(email))
	if e == "" {
		return OperatorEligibilityNone
	}
	if _, listed := r.operators[e]; !listed {
		return OperatorEligibilityNone
	}
	if !emailVerified {
		return OperatorEligibilityUnverified
	}
	return OperatorEligibilityGranted
}

// OperatorCount is how many addresses are on the allowlist, for the startup
// log. The addresses themselves are never logged.
func (r *Registry) OperatorCount() int {
	if r == nil {
		return 0
	}
	return len(r.operators)
}

// ResolveFor is Resolve plus the operator allowlist: a signed-in caller whose
// verified email is on it is TierOperator regardless of what mm_users says,
// and everyone else resolves exactly as before. This is the only function
// that can return TierOperator.
func (r *Registry) ResolveFor(signedIn bool, email string, emailVerified bool, user *models.User) Tier {
	if signedIn && r.IsOperator(email, emailVerified) {
		return TierOperator
	}
	return Resolve(signedIn, user)
}

// For returns the limits for t, falling back to the anonymous tier for an
// unknown value. Never panics: an unrecognised tier string from the database
// must degrade to the most restrictive setting, not to an unbounded one.
func (r *Registry) For(t Tier) Limits {
	if r == nil {
		return Limits{}
	}
	if l, ok := r.limits[t]; ok {
		return l
	}
	return r.limits[TierAnonymous]
}

// Resolve determines the effective tier for a request.
//
//   - Not signed in → anonymous. The caller presented no valid token.
//   - Signed in but no user row → free. The sync call that creates the row may
//     simply not have landed yet, and a signed-in person should never be
//     treated as anonymous.
//   - User row → its tier, unless a paid (premium or pro) grant has expired,
//     in which case free. Expiry is evaluated at read time; nothing rewrites the row, so a
//     grant can be extended without repairing state.
//
// `signedIn` is the second return of `middleware.PrincipalFrom(c)`. It is a
// bool rather than a `*middleware.Principal` on purpose: the middleware package
// imports this one (RequireQuota resolves tiers), so taking the Principal type
// here would be an import cycle.
func Resolve(signedIn bool, user *models.User) Tier {
	if !signedIn {
		return TierAnonymous
	}
	if user == nil {
		return TierFree
	}
	t := Tier(user.Tier)
	// Operator is not a storable tier (the mm_users CHECK forbids it), but a
	// row claiming it must still never be honoured: the allowlist is the only
	// path, and it is evaluated in ResolveFor from the verified token.
	if !Valid(t) || t == TierAnonymous || t == TierOperator {
		return TierFree
	}
	if Paid(t) && user.TierExpiresAt != nil && !user.TierExpiresAt.After(time.Now().UTC()) {
		return TierFree
	}
	return t
}
