package config

import (
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

const DefaultPort = "59997"

type Config struct {
	Port               string
	UploadDir          string
	OutputDir          string
	TempDir            string
	MaxFileSize        int64
	MaxVideoUpload     int64
	CommandTimeout     time.Duration
	AnalysisWorkers    int
	AWSRegion          string
	S3Bucket           string
	S3Endpoint         string
	S3PresignTTL       time.Duration
	S3ResultPresignTTL time.Duration
	S3ResultPrefix     string
	// AWSCLIBin is the AWS CLI executable used for multipart uploads of
	// artifacts that exceed S3's 5GB single-PUT limit (notably the AI Video
	// Restoration results tarball). `aws s3 cp` does a multipart upload
	// transparently; PutObject cannot. Default "aws" (resolved on PATH).
	// Credentials, region and endpoint are inherited from the same process
	// environment the SDK client already reads.
	AWSCLIBin string

	// Local AI toolchain (Phase 1: audio + image AI tools)
	AIEnabled     bool
	AIRootDir     string
	AICUDAGPU     int
	AIVulkanGPU   int
	DeepFilterBin string
	DemucsBin     string
	// MM201: Demucs model names are configuration, so a newer model can become
	// the default without a code change. DemucsModel (AI_DEMUCS_MODEL, default
	// htdemucs) runs every vocal job and the 2- and 4-stem split;
	// Demucs6SModel (AI_DEMUCS_6S_MODEL, default htdemucs_6s) runs the
	// 6-stem split, which is accepted only while Demucs6SEnabled
	// (AI_DEMUCS_6S_ENABLED, default false). The six-source model's weights
	// download on its first run; Mitch runs it once on the server first.
	DemucsModel     string
	Demucs6SModel   string
	Demucs6SEnabled bool
	VisionPython    string
	// MM200: speaker labels in transcription. TranscribeSpeakersEnabled
	// (TRANSCRIBE_SPEAKERS_ENABLED, default false) is the switch; while it is
	// off the option is hidden (GET /api/features) and refused by /upload.
	// TranscribeSpeakersBin (TRANSCRIBE_SPEAKERS_BIN) is whisper-ctranslate2
	// in its own venv with pyannote.audio, so the main Whisper venv, captions,
	// summaries and the burst images are untouched. The Hugging Face token the
	// gated speaker model needs is TRANSCRIBE_SPEAKERS_HF_TOKEN, read at job
	// time by the transcription service and never stored here.
	TranscribeSpeakersEnabled bool
	TranscribeSpeakersBin     string
	// FacePrivacyScript is the path to the runtime face privacy script on the
	// GPU host (configured via AI_FACE_PRIVACY_SCRIPT, default
	// /opt/media-manipulator-ai/scripts/face_privacy.py). A reference copy of
	// the script lives at scripts/server/face_privacy.py — that copy is not
	// loaded by the API but is checked in so updates are reviewable. Deploy
	// new versions with:
	//   sudo cp scripts/server/face_privacy.py /opt/media-manipulator-ai/scripts/face_privacy.py
	FacePrivacyScript string
	TextRedactScript  string
	RembgBin          string
	RembgEnvScript    string
	RembgModelDir     string
	RealESRGANBin     string
	VulkanEnvScript   string
	// MM195: AI upscale. AIUpscaleMaxOutputPixels (AI_UPSCALE_MAX_OUTPUT_PIXELS,
	// default 67108864, the same as IMAGE_RESTORE_MAX_OUTPUT_PIXELS) caps the
	// result of every scale: a source whose result would be larger is refused
	// before the GPU runs, and no allowance is spent.
	AIUpscaleMaxOutputPixels int64
	// MM195: 8x. AIUpscale8xEnabled (AI_UPSCALE_8X_ENABLED, default false) is
	// the switch: while it is off /upload refuses upscaleScale 8 before any
	// allowance is spent and GET /api/features reports upscale8x: false, so
	// the form does not offer it. AIUpscale8xMethod (AI_UPSCALE_8X_METHOD,
	// default x4x2) is how 8x is made: "x4x2" (4x, then the model's own 2x;
	// only realesr-animevideov3 has 2x weights, the other models run x4x4half)
	// or "x4x4half" (4x, 4x, then halved with a Lanczos filter). An unknown
	// value is x4x2 with a warning at startup.
	AIUpscale8xEnabled bool
	AIUpscale8xMethod  string
	// LamaPython is the python interpreter for the simple_lama_inpainting
	// environment (separate venv to avoid clashing with rembg/realesrgan deps).
	// RemoveObjectScript is the runtime path to scripts/server/remove_object_lama.py;
	// override AI_REMOVE_OBJECT_SCRIPT in deployment. The mask itself is generated
	// on the Go side and passed via --mask.
	LamaPython         string
	RemoveObjectScript string
	// AIToolVRAMMiB is the VRAM each upload AI tool asks the GPU scheduler for
	// (MM94), keyed by tool: remove_background, ai_upscale, face_privacy,
	// redact_text, remove_object, deepfilter, demucs, frame_interpolation.
	// AI_VRAM_MIB_<KEY> overrides each. Defaults are a conservative 4096 MiB
	// until measured on the server (RUNBOOK section 7.2, VRAM table).
	AIToolVRAMMiB map[string]int64
	// AnalysisGPUMaxWait bounds how long the background analysis waits for a
	// GPU slot before it is dropped (ANALYSIS_GPU_MAX_WAIT_SECONDS, default 120).
	AnalysisGPUMaxWait time.Duration

	// AIFrameInterpolationScript is the runtime path on the GPU host to the
	// helper script that drives rife-ncnn-vulkan plus ffmpeg I/O. The Go API
	// shells out to this path; a reference copy lives in
	// scripts/server/frame_interpolate_rife.py. Override via
	// AI_FRAME_INTERPOLATION_SCRIPT.
	AIFrameInterpolationEnabled            bool
	AIFrameInterpolationScript             string
	AIRIFEBin                              string
	AIRIFEModel                            string
	AIRIFEGPU                              int
	AIRIFEThreads                          string
	AIFrameInterpolationMaxDurationSeconds int
	AIFrameInterpolationMaxHeight          int
	AIFrameInterpolationTempRoot           string

	// --- Operational telemetry / observability ----------------------------

	DatabaseURL            string
	AdminDatabaseURL       string
	APIAutoMigrate         bool
	MigrationsPath         string
	TelemetryDBEnabled     bool
	TelemetryAuditCommands bool
	TelemetryWriteTimeout  time.Duration

	// --- Product-analytics emission (media_manipulator_analytics) ----------
	//
	// Separate from the telemetry settings above, and deliberately so: the mm_*
	// tables are operational truth and always on when a database is present,
	// while this is a lossy feed to a second service that must be able to be
	// off. Both keys unset (the default) means the API behaves exactly as it did
	// before this existed.

	// AnalyticsIngestURL is the analytics service's base URL. Localhost by
	// default because the two services run on the same box — going out through
	// nginx and Cloudflare to reach a process on 127.0.0.1 would add latency,
	// a TLS handshake, and two more things that can break.
	AnalyticsIngestURL string
	// AnalyticsServerKey is a SECRET (unlike the browser write key, which is
	// public by necessity). It authorizes `source='server'` events, which the
	// analytics service trusts more than browser events — it skips bot detection
	// and geo enrichment for them. Empty disables emission entirely.
	AnalyticsServerKey string
	// AnalyticsEmitBuffer bounds the in-memory queue. When it fills, events are
	// dropped and counted rather than blocking a request.
	AnalyticsEmitBuffer int
	// AnalyticsEmitFlush is the batching interval.
	AnalyticsEmitFlush time.Duration
	// AnalyticsEmitTimeout bounds one POST.
	AnalyticsEmitTimeout time.Duration

	RedisURL      string
	RedisAddr     string
	RedisPassword string
	RedisDB       int
	RedisEnabled  bool

	MaxMindCityPath   string
	MaxMindASNPath    string
	GeoCacheTTL       time.Duration
	GeoCacheKeyPrefix string

	// Cleanup worker
	CleanupEnabled             bool
	CleanupInterval            time.Duration
	UploadRetention            time.Duration
	OutputRetention            time.Duration
	TempRetention              time.Duration
	CleanupDryRun              bool
	CleanupAuditMaxPathsPerRun int

	// Ledger-driven retention sweeper (MM23). The sweeper deletes only what
	// mm_retained_objects says has expired.
	//
	// RetentionSweepDryRun DEFAULTS TO TRUE: the sweeper (and the orphan walker)
	// log, meter and audit what they WOULD delete and delete nothing. Flip
	// RETENTION_SWEEP_DRY_RUN=false deliberately, after reading a day of dry-run
	// output in mm_cleanup_runs (RUNBOOK 4.2.1).
	RetentionSweepDryRun bool
	RetentionSweepBatch  int           // rows per batch (default 200)
	RetentionSweepBudget time.Duration // per-tick time budget (default 5m)
	RetentionMaxAttempts int           // give-up threshold per row (default 10)
	// RetentionJobMapMaxAge is how long a finished job stays in the in-memory job
	// map (default 24h). History no longer depends on it.
	RetentionJobMapMaxAge time.Duration

	// Observability
	MetricsEnabled bool
	// JobsNormalSeconds is JOBS_NORMAL_SECONDS (AA09): per-family overrides of
	// the normal job durations behind mm_jobs_overdue (jobs.go). nil = defaults.
	JobsNormalSeconds map[string]int
	// Notify outbox (AA16, RUNBOOK §4.22). Rows are written from deploy;
	// NotifyOutboxEnabled (NOTIFY_OUTBOX_ENABLED, default false) starts the
	// dispatcher that POSTs them to {NotifyAnalyticsURL}/v1/monitor/events
	// (NOTIFY_ANALYTICS_URL, default http://127.0.0.1:59998) with header
	// X-MM-Monitor-Key: NotifyMonitorKey. NotifyMonitorKey
	// (NOTIFY_MONITOR_KEY) is a SECRET: never log it. Empty with the flag on
	// = ERROR at boot, no dispatcher, rows keep accumulating.
	NotifyOutboxEnabled bool
	NotifyAnalyticsURL  string
	NotifyMonitorKey    string
	PProfEnabled        bool
	AdminDebugBindAddr  string
	LogLevel            string
	LogFormat           string

	// Rate limiting
	RateLimitEnabled    bool
	RateLimitPerIPRPS   float64
	RateLimitPerIPBurst int
	// RateLimitPerIPBurstAuthed (RATE_LIMIT_PER_IP_BURST_AUTHED, default 60, MA08)
	// is the per-IP per-second burst for requests carrying a verified Firebase
	// principal (carrier-grade NAT headroom). The key is still the IP.
	RateLimitPerIPBurstAuthed         int
	RateLimitUploadsPerSessionPerHour int
	RateLimitUploadsPerIPPerHour      int
	// RateLimitPhotoProjects* (MM95): the photo_projects bucket (POST
	// /api/photo/projects); defaults equal the uploads numbers.
	RateLimitPhotoProjectsPerSessionPerHour int
	RateLimitPhotoProjectsPerIPPerHour      int
	// RateLimitPhotoExport* / RateLimitPhotoAI* (MM96): the photo_export bucket
	// (export, batch, stateless export; defaults equal the uploads numbers) and
	// the photo_ai bucket (subject masks and heal; 30 / 60 per hour).
	RateLimitPhotoExportPerSessionPerHour int
	RateLimitPhotoExportPerIPPerHour      int
	RateLimitPhotoAIPerSessionPerHour     int
	RateLimitPhotoAIPerIPPerHour          int
	RateLimitTranscodesPerSessionPerHour  int
	RateLimitTranscodesPerIPPerHour       int
	RateLimitAnalysisPerSessionPerHour    int
	RateLimitAnalysisPerIPPerHour         int
	RateLimitAuditAllowed                 bool
	// MM32: per-IP hourly cap on the public share routes (descriptor + file
	// range requests). Keyed by IP only; the caller has no session.
	RateLimitSharePerIPPerHour int
	// MM81: "Download as MP3" (POST /api/download/:jobId/mp3) re-encodes a
	// finished WAV result with ffmpeg. Free of quota, so it gets its own hourly
	// bucket (result_mp3). Repeat clicks on a cached MP3 still count.
	RateLimitResultMP3PerSessionPerHour int
	RateLimitResultMP3PerIPPerHour      int
	// MM85: POST /api/contact. ContactTo receives the form (reply-to is the
	// visitor); the two limits are the `contact` limiter bucket per hour.
	ContactTo                string
	ContactPerSessionPerHour int
	ContactPerIPPerHour      int
	// SharePublicBaseURL prefixes the page URL returned by POST /api/jobs/:id/share
	// (<base>/r/<token>).
	SharePublicBaseURL string

	// Tier limits
	//
	// The defaults here ARE the published tier matrix (/pricing renders them
	// from GET /api/tiers, which serves internal/tiers). Overriding one of
	// these env vars changes what the product promises, so change the default
	// rather than setting an env var unless you are deliberately running a
	// deployment with different economics.
	//
	// Anonymous is deliberately generous enough to be genuinely useful — the
	// SEO landing pages have to convert a first-time visitor with zero
	// friction, and "convert one file" is the job that brings them.
	TierQuotaEnabled bool

	// ResultOwnershipEnforce (RESULT_OWNERSHIP_ENFORCE, default true) makes
	// result/download routes 404 for callers who do not own the job. False logs
	// would-be denials and allows them (rollout mode).
	ResultOwnershipEnforce bool
	// JobStatusOwnershipEnforce (JOB_STATUS_OWNERSHIP_ENFORCE, default false, MA08)
	// gives GET /api/job/:id and its /events stream the same ownership check as
	// the result routes. False logs would-be denials (and counts
	// mm_job_status_ownership_would_deny_total) and allows them: the rollout mode
	// until the web UI sends identity on every poll and ?sid= on every EventSource.
	JobStatusOwnershipEnforce bool
	// PublicAPIBaseURL (PUBLIC_API_BASE_URL, default https://api.media-manipulator.com,
	// MA08) prefixes the relative download paths to build absoluteUrl /
	// downloadAbsoluteUrl for native clients. No trailing slash, no /api suffix.
	PublicAPIBaseURL string
	// DownloadLinkSecret (DOWNLOAD_LINK_SECRET, MM80) keys the AES-GCM sealed
	// download tokens minted by POST /api/download/:jobId/link. A SECRET: never
	// log it. Empty (the default) uses a random per-process key, so links only
	// stop working across a restart (they live for minutes).
	DownloadLinkSecret string
	// DownloadLinkTTL (DOWNLOAD_LINK_TTL_SECONDS, default 300) is how long a
	// minted download link stays valid. Clamped to 30 s .. 1 h.
	DownloadLinkTTL time.Duration

	TierAnonOpsPerDay int
	// *ExportsPerDay is the Content Studio export allowance, a separate counter
	// from ops. Each defaults to the matching *OpsPerDay value.
	TierAnonExportsPerDay   int
	TierAnonAIOpsPerDay     int
	TierAnonMaxFileBytes    int64
	TierAnonMaxVideoSeconds int
	TierAnonMaxOutputHeight int
	TierAnonMaxLadderHeight int
	TierAnonStudioProjects  int
	TierAnonRetentionHours  int
	// Version-history auto-checkpoint retention per project (part 09).
	// Uniform 20 across tiers by design; per-tier env levers exist so a future
	// deployment can monetize depth without a code change.
	TierAnonStudioVersionAutoKeep int

	TierFreeOpsPerDay             int
	TierFreeExportsPerDay         int
	TierFreeAIOpsPerDay           int
	TierFreeMaxFileBytes          int64
	TierFreeMaxVideoSeconds       int
	TierFreeMaxOutputHeight       int
	TierFreeMaxLadderHeight       int
	TierFreeStudioProjects        int
	TierFreeRetentionHours        int
	TierFreeStudioVersionAutoKeep int

	TierPremiumOpsPerDay       int
	TierPremiumExportsPerDay   int
	TierPremiumAIOpsPerDay     int
	TierPremiumMaxFileBytes    int64
	TierPremiumMaxVideoSeconds int
	TierPremiumMaxOutputHeight int
	TierPremiumMaxLadderHeight int
	// -1 = unlimited. getEnvIntDefault, not getEnvInt, because getEnvInt
	// rejects non-positive values.
	TierPremiumStudioProjects        int
	TierPremiumRetentionHours        int
	TierPremiumStudioVersionAutoKeep int

	// Pro (MM39, ADR-0011). Ops 700 / AI ops 200 (MM90) / exports = ops; every other
	// TIER_PRO_* defaults to the resolved Premium value so the ladder stays
	// non-decreasing when only Premium is retuned.
	TierProOpsPerDay             int
	TierProExportsPerDay         int
	TierProAIOpsPerDay           int
	TierProMaxFileBytes          int64
	TierProMaxVideoSeconds       int
	TierProMaxOutputHeight       int
	TierProMaxLadderHeight       int
	TierProStudioProjects        int
	TierProRetentionHours        int
	TierProStudioVersionAutoKeep int

	// Darkroom outputs (MM118, design DARKROOM_OUTPUTS_AND_CAPTIONS.md §3.4).
	// *StudioFormats is a comma list of output tokens (containers + codecs:
	// mp4, mov, mkv, mp3, wav, h264, hevc, aac, pcm_s16le), cumulative up the
	// ladder; the defaults list what each tier ADDS. *StudioAdvanced unlocks
	// the Advanced picker (combinations, audio bitrate, mono).
	TierAnonStudioFormats     []string
	TierFreeStudioFormats     []string
	TierPremiumStudioFormats  []string
	TierProStudioFormats      []string
	TierAnonStudioAdvanced    bool
	TierFreeStudioAdvanced    bool
	TierPremiumStudioAdvanced bool
	TierProStudioAdvanced     bool
	// Darkroom caption depth (MM122). *CaptionWordEdit unlocks the per-word
	// caption timing / emphasis editor; *CaptionLooks is the saved caption
	// look cap per account (-1 unlimited).
	TierAnonCaptionWordEdit, TierFreeCaptionWordEdit, TierPremiumCaptionWordEdit, TierProCaptionWordEdit bool
	TierAnonCaptionLooks, TierFreeCaptionLooks, TierPremiumCaptionLooks, TierProCaptionLooks             int
	// RateLimitCaptionLooks*: the caption_looks bucket (POST /api/studio/caption-looks).
	RateLimitCaptionLooksPerSessionPerHour int
	RateLimitCaptionLooksPerIPPerHour      int

	// Motion (vector, MM43; Pro row MM49) allowances, per tier.
	// *VectorFormats is a comma list of countable formats
	// (cumulative: each tier also gets every format of the tier below).
	// *VectorProjects: -1 = unlimited. *VectorMaxDurationMs and the
	// *VectorVideo* caps: 0 = no cap on that axis.
	TierAnonVectorExportsPerDay      int
	TierAnonVectorFormats            []string
	TierAnonVectorProjects           int
	TierAnonVectorMaxDurationMs      int
	TierAnonVectorVideoMaxHeight     int
	TierAnonVectorVideoMaxFps        int
	TierAnonVectorVideoMaxSeconds    int
	TierFreeVectorExportsPerDay      int
	TierFreeVectorFormats            []string
	TierFreeVectorProjects           int
	TierFreeVectorMaxDurationMs      int
	TierFreeVectorVideoMaxHeight     int
	TierFreeVectorVideoMaxFps        int
	TierFreeVectorVideoMaxSeconds    int
	TierPremiumVectorExportsPerDay   int
	TierPremiumVectorFormats         []string
	TierPremiumVectorProjects        int
	TierPremiumVectorMaxDurationMs   int
	TierPremiumVectorVideoMaxHeight  int
	TierPremiumVectorVideoMaxFps     int
	TierPremiumVectorVideoMaxSeconds int
	// Pro (MM49, design MOTION_SVG_ANIMATOR.md §3.4): 150 exports/day, Premium's
	// formats + png_sequence, mp4, webm, unlimited projects, video 2160p / 60 fps
	// / 60 s. TIER_PRO_VECTOR_MAX_DURATION_MS defaults to Premium's.
	TierProVectorExportsPerDay   int
	TierProVectorFormats         []string
	TierProVectorProjects        int
	TierProVectorMaxDurationMs   int
	TierProVectorVideoMaxHeight  int
	TierProVectorVideoMaxFps     int
	TierProVectorVideoMaxSeconds int
	// VectorMaxDocBytes (VECTOR_MAX_DOC_BYTES, default 4 MiB) caps one saved
	// Motion document; the sanitizer refuses anything larger.
	VectorMaxDocBytes int

	// Aperture (photo, MM95; RUNBOOK §4.16). PhotoEnabled=false turns the
	// editor's server side off (capabilities report enabled:false, project
	// routes answer 503). PhotoDir holds one directory per project. The
	// megapixel ceiling is the deployment maximum; the per-tier cap
	// (TIER_*_PHOTO_MAX_MEGAPIXELS) applies at export.
	// TierXPhotoProjects: server project cap, -1 unlimited, anonymous 0 (no
	// server projects). TierXPhotoMaxMegapixels: export cap. TierXPhotoBatch:
	// photos per batch apply, 0 = not available.
	TierAnonPhotoProjects, TierFreePhotoProjects, TierPremiumPhotoProjects, TierProPhotoProjects                     int
	TierAnonPhotoMaxMegapixels, TierFreePhotoMaxMegapixels, TierPremiumPhotoMaxMegapixels, TierProPhotoMaxMegapixels int
	TierAnonPhotoBatch, TierFreePhotoBatch, TierPremiumPhotoBatch, TierProPhotoBatch                                 int
	// TierXPhotoPresets (MM103): saved-preset cap per account, -1 unlimited,
	// anonymous 0 (guests keep presets in the browser). PROPOSED numbers (Mitch has
	// not confirmed): 0 / 10 / 100 / unlimited.
	TierAnonPhotoPresets, TierFreePhotoPresets, TierPremiumPhotoPresets, TierProPhotoPresets int
	// TierXPhotoContentLayers (MM221): text (later shape and image) layers per
	// Aperture doc, 8 / 8 / 32 / 32 (Mitch, 2026-12-10). 32 is the sanitizer's
	// hard ceiling (photo.MaxContentLayers); a higher value has no effect.
	TierAnonPhotoContentLayers, TierFreePhotoContentLayers, TierPremiumPhotoContentLayers, TierProPhotoContentLayers int
	// RateLimitPhotoPresets*: the photo_presets bucket (POST /api/photo/presets and
	// its thumbnail upload).
	RateLimitPhotoPresetsPerSessionPerHour int
	RateLimitPhotoPresetsPerIPPerHour      int
	PhotoEnabled                           bool
	PhotoDir                               string
	PhotoMaxDocBytes                       int
	PhotoMaxMegapixels                     int
	PhotoIngestTimeoutSeconds              int
	// MM96 render/AI (RUNBOOK §4.17): PhotoPython + PhotoRenderScript are the
	// venv interpreter and the deployed photo_render.py; PhotoSubjectModel is the
	// rembg model for subject masks; the timeouts bound render, subject mask and
	// heal; PhotoRenderConcurrency caps simultaneous renders (CPU/RAM).
	PhotoPython                string
	PhotoRenderScript          string
	PhotoRenderTimeoutSeconds  int
	PhotoSubjectModel          string
	PhotoSubjectTimeoutSeconds int
	PhotoHealTimeoutSeconds    int
	PhotoRenderConcurrency     int

	// OperatorEmails is the allowlist behind the `operator` tier: the site's
	// own people, who get no daily allowance, no saved-project cap and no
	// per-route hourly bucket so they can test every tool without hitting a
	// wall. Comma-separated, lowercased at load.
	//
	// Spoof-resistance comes from WHERE the email is read, not from secrecy of
	// the list: tiers.Registry.IsOperator only ever sees the email claim of a
	// Firebase ID token the Admin SDK verified, and only honours it when the
	// token also says email_verified=true. A request header, a query string,
	// a client-side flag or an mm_users row can never produce the tier.
	// Empty (the default) disables the tier entirely.
	OperatorEmails []string

	// Billing (MM17). Ships dark: BillingEnabled defaults to false, and
	// BillingConfigured() additionally demands every secret/id below, so a
	// half-filled env can never expose a broken checkout. StripeSecretKey and
	// StripeWebhookSecret are SECRETS: never log them.
	BillingEnabled            bool
	StripeSecretKey           string
	StripeWebhookSecret       string
	StripePricePremiumMonthly string
	StripePricePremiumYearly  string
	// StripePricePremiumMonthlyRetain7 / Retain6 are the monthly retention-offer
	// prices ($7 / $6, STRIPE_PRICE_PREMIUM_MONTHLY_RETAIN7 / _RETAIN6). Optional:
	// when one is unset that offer is never shown.
	StripePricePremiumMonthlyRetain7 string
	StripePricePremiumMonthlyRetain6 string
	// StripePriceProMonthly / Yearly are the Pro plan's Price ids
	// (STRIPE_PRICE_PRO_MONTHLY / _YEARLY, MM39). Optional: Pro is purchasable
	// only when both are set (ProPurchasable); BillingConfigured ignores them.
	StripePriceProMonthly string
	StripePriceProYearly  string
	// StripeAPIVersion optionally overrides the API version the SDK sends
	// (default: the stripe-go constant). Empty = use the SDK's.
	StripeAPIVersion string
	// StripeAutomaticTax adds Stripe Tax on top of the price at Checkout
	// (STRIPE_AUTOMATIC_TAX, default false). Off by decision (Mitch, 2026-10-24):
	// Stripe Tax needs tax registrations and is not used. Only turn it on after
	// activating Stripe Tax with registrations in the Dashboard.
	StripeAutomaticTax bool
	// BillingGraceDays is how long Premium survives a failed payment.
	BillingGraceDays int
	// BillingPublicBaseURL prefixes Checkout success/cancel and Portal return URLs.
	BillingPublicBaseURL string
	// Display-only prices for GET /api/tiers; the charged amount is the Stripe Price.
	//
	// MM69: despite the _USD suffix these are currency-neutral NUMERALS. Prices
	// are sold in USD and EUR with identical numerals (Premium 8 / 80, Pro
	// 15 / 150): the same value is served as both prices.usd and prices.eur.
	// Renaming the env vars is out of scope (PRO_TIER.md §7.1).
	BillingPriceMonthlyUSD int
	BillingPriceYearlyUSD  int
	// Pro display prices (BILLING_PRICE_PRO_MONTHLY_USD / _YEARLY_USD, 15 / 150).
	BillingPriceProMonthlyUSD int
	BillingPriceProYearlyUSD  int
	// BillingEURCountries (BILLING_EUR_COUNTRIES, MM69) are the ISO 3166-1
	// alpha-2 countries whose visitors see euros by default (upper-case,
	// comma- or space-separated). Everyone else defaults to US dollars, and
	// any visitor may switch. Default: DefaultBillingEURCountries.
	BillingEURCountries []string

	// PushEnabled (PUSH_ENABLED, default false, MA23) turns on FCM job-finished
	// pushes. It also needs FIREBASE_PROJECT_ID and the service account's FCM role.
	PushEnabled bool

	// Transactional email (MM31). Off unless EmailEnabled AND EmailProviderAPIKey
	// are both set; otherwise every send is a logged no-op.
	EmailEnabled bool
	// EmailProviderAPIKey is a SECRET (Resend API key). Never log or print it.
	EmailProviderAPIKey string
	// EmailFrom is the From header, e.g. `Media Manipulator <hello@example.com>`.
	EmailFrom string
	// EmailReplyTo is optional.
	EmailReplyTo string
	// EmailPublicBaseURL prefixes links inside emails (preferences, billing).
	EmailPublicBaseURL string
	// EmailDigestInterval is how often the expiry-digest worker scans.
	EmailDigestInterval time.Duration

	// FFmpeg validation
	MaxVideoDurationSeconds int
	MaxVideoWidth           int
	MaxVideoHeight          int
	MaxVideoPixels          int64
	MaxVideoFPS             int
	MaxAudioDurationSeconds int

	// GPU scheduler
	GPUSchedulerEnabled                        bool
	GPUSchedulerDevices                        []string
	GPUSchedulerDefaultWhisperDevice           string
	GPUSchedulerDefaultRealESRGANDevice        string
	GPUSchedulerDefaultVLMDevice               string
	GPUSchedulerWhisperConcurrencyPerDevice    int
	GPUSchedulerRealESRGANConcurrencyPerDevice int
	GPUSchedulerVLMConcurrencyPerDevice        int

	// Safety / compliance
	SafetyIncidentRetentionDays int

	// AI Video Restoration (multi-model comparison pipeline). A short clip is
	// trimmed from the upload, fanned out across up to six restoration /
	// super-resolution models, and every result is packaged into one tarball.
	// Heavy on GPU and disk (10–30GB per job) — keep RESTORE_MAX_CONCURRENT_JOBS
	// at 1 unless the host has headroom. Python scripts follow the same
	// repo-source-of-truth / deployed-copy convention as frame interpolation
	// (see AIFrameInterpolationScript above).
	RestoreEnabled                bool
	RestoreBasicVSRPPEnabled      bool
	RestoreMaxClipSeconds         float64
	RestoreRecommendedClipSeconds float64
	RestoreMaxFrames              int
	RestoreMaxSourceWidth         int
	RestoreMaxSourceHeight        int
	RestoreMaxConcurrentJobs      int
	RestoreModelTimeout           time.Duration
	// RestoreUploadTimeout bounds the multipart upload of the (multi-GB)
	// results tarball on its own. It is detached from the whole-job deadline so
	// a slow client link isn't starved by time already spent in the GPU stages.
	RestoreUploadTimeout              time.Duration
	RestoreResultPresignTTL           time.Duration
	RestoreRateLimitPerSessionPerHour int
	RestoreRateLimitPerIPPerHour      int
	// AIRestoreCUDAGPU is the CUDA index of the big-VRAM card (RTX 5080 16GB);
	// AIRestoreVulkanGPU is the Vulkan index realesrgan-ncnn-vulkan should
	// prefer. getEnvIntDefault so device 0 is a valid value.
	AIRestoreCUDAGPU      int
	AIRestoreVulkanGPU    int
	AIRestorePython       string
	AIRestoreMMPython     string
	AIRestoreFramesScript string
	AIRestoreVideoScript  string
	AIRestoreModelsDir    string
	AIRestoreReposDir     string
	// Per-model tuning knobs, keyed by restore model id ("realesrgan",
	// "swinir", "hat", "basicvsrpp", "rvrt", "vrt"). Estimated seconds per
	// frame feeds the UI time estimates; VRAM MiB drives GPU scheduler
	// requests. Both are env-overridable so the operator can tune after
	// real runs.
	RestoreEstSecondsPerFrame map[string]float64
	RestoreVRAMMiB            map[string]int64
	// Future auth seam for the restricted deployment at
	// dr.media-manipulator.com: when RESTORE_REQUIRE_FIREBASE_AUTH is true,
	// /api/video-restore/* requires a Firebase ID token (Authorization:
	// Bearer). Default OFF — current public behavior is unchanged. The Admin
	// SDK reads GOOGLE_APPLICATION_CREDENTIALS itself; the field exists so
	// deployments can see/validate what's configured. Firebase only — this
	// project never uses Supabase.
	RestoreRequireFirebaseAuth bool
	// MM236 (internal/config/restore.go): the comparison clip and the long-video
	// mode per plan, the AI-job unit, the part size, the long lane and its
	// source cap, and the free-disk guard.
	RestoreTiers                 RestoreTierConfig
	RestoreOperatorLongSeconds   int
	RestoreAIJobSeconds          float64
	RestoreChunkFrames           int
	RestoreLongMaxConcurrentJobs int
	RestoreLongModels            []string
	RestoreLongMaxSourceWidth    int
	RestoreLongMaxSourceHeight   int
	RestoreMinFreeDiskGB         int
	FirebaseProjectID            string
	GoogleApplicationCredentials string

	// Double Raven partner portal (path-based /dr routes served on the main
	// site; see app/dr/* in media-manipulator-ui). DRAllowedEmails is the authz
	// backstop for the always-on /api/dr/* endpoints: a comma-separated,
	// case-insensitive allowlist of the Firebase accounts permitted into the
	// portal. Accounts are created manually in the Firebase console (there is no
	// sign-up), so the list is tiny — exactly the two owners. Empty => any
	// verified Firebase user of the project passes, but main.go logs a startup
	// warning recommending it be set. The DR claims verifier reuses the existing
	// FirebaseProjectID / GOOGLE_APPLICATION_CREDENTIALS above and is always
	// initialized, independent of RestoreRequireFirebaseAuth.
	DRAllowedEmails []string

	// AI Image Restoration & Upscaling — the still-image sibling of the video
	// restoration feature. General models (realesrgan/swinir/hat) reuse the
	// AIRestore* paths above (same binaries/venvs/scripts, zero new installs);
	// only the pre-clean and face venvs/scripts are new. CodeFormer is gated
	// behind ImageRestoreCodeFormerEnabled (S-Lab non-commercial license).
	ImageRestoreEnabled                    bool
	ImageRestoreCodeFormerEnabled          bool
	ImageRestoreMaxSourceWidth             int
	ImageRestoreMaxSourceHeight            int
	ImageRestoreMaxOutputPixels            int64
	ImageRestoreMaxOutputs                 int
	ImageRestoreMaxConcurrentJobs          int
	ImageRestoreModelTimeout               time.Duration
	ImageRestoreRateLimitPerSessionPerHour int
	ImageRestoreRateLimitPerIPPerHour      int
	AIFaceRestorePython                    string
	AIFaceRestoreScript                    string
	AIPrecleanPython                       string
	AIPrecleanScript                       string
	// Per-model tuning knobs, keyed by image-restore model id. Estimated
	// seconds per megapixel feeds the UI time estimates + stage weights; VRAM
	// MiB drives GPU scheduler requests. Both are env-overridable.
	ImageRestoreEstSecondsPerMegapixel map[string]float64
	ImageRestoreVRAMMiB                map[string]int64

	// Content Studio (browser-based multi-track NLE). All Content Studio
	// ffmpeg work (proxy, filmstrip, export) is pinned to a dedicated GPU so
	// it doesn't contend with whisper/RIFE on the shared host. We default to
	// GPU 1 (the 16GB RTX 5080) to mirror AI_CUDA_GPU=1.
	ContentStudioGPUIndex int
	// StudioCPUEncodeConcurrency (MM119, STUDIO_CPU_ENCODE_CONCURRENCY,
	// default 2) is the server-wide number of CPU-bound Darkroom export
	// encodes (libvpx-vp9) that may run at once; more wait as Queued.
	StudioCPUEncodeConcurrency int
	ContentStudioProxyHeight   int
	ContentStudioS3Prefix      string
	// ContentStudioFontFile is the TTF used by ffmpeg drawtext for text/location
	// overlays. drawtext needs a real font file on the GPU host.
	ContentStudioFontFile string
	// ContentStudioFontsDir is the directory of curated title-clip fonts
	// (part 16), committed at assets/fonts/studio and mirrored by the UI's
	// public/fonts/studio set — see docs/content-studio/design/04-title-fonts.md.
	// Family names resolve to files ONLY through the fixed map in
	// services/studio_fonts.go; user text never forms a path.
	ContentStudioFontsDir string

	// AI Document Scan — scanned printed documents AND handwritten field notes
	// → searchable PDF + optional structured/transcribed DOCX. Printed pages use
	// OCRmyPDF+Tesseract (CPU) for the faithful searchable layer and PaddleOCR-VL
	// (preferred) / Docling (fallback) for DOCX structure; handwriting uses
	// qwen3-vl via Ollama (primary read) with an optional PaddleOCR-VL / TrOCR
	// second opinion. Dual-GPU: Ollama models are pinned to the 5080
	// (AIDocumentOCRGPU); the served/torch document engines run on the 5060 Ti
	// (AIDocumentOCRSecondaryGPU). This tool is PUBLIC (no Firebase).
	DocumentScanEnabled              bool
	DocumentScanDocxEnabled          bool
	DocumentScanHandwritingEnabled   bool
	DocumentScanSecondOpinionEnabled bool
	DocumentScanSummaryEnabled       bool
	AIDocumentOCRPython              string
	AIDocumentOCRScript              string
	// AIDocumentOCRGPU is the CUDA index of the primary big-VRAM card (RTX 5080)
	// hosting the Ollama-served VLM/text models; AIDocumentOCRSecondaryGPU is the
	// 5060 Ti hosting PaddleOCR-VL/TrOCR/Docling. getEnvIntDefault so device 0 is
	// a valid value.
	AIDocumentOCRGPU          int
	AIDocumentOCRSecondaryGPU int
	PandocBin                 string
	// DocumentScanOllamaURL is the Ollama endpoint THIS feature talks to. It is
	// deliberately separate from the global OLLAMA_URL (which other tools such as
	// the caption translator share) so the operator can point document-scan at a
	// dedicated second Ollama instance pinned to the 5080 — WITHOUT repinning the
	// shared daemon. Defaults to OLLAMA_URL when DOCUMENT_SCAN_OLLAMA_URL is unset.
	DocumentScanOllamaURL                  string
	OllamaVLMModel                         string
	OllamaTextModel                        string
	PaddleOCRVLEndpoint                    string
	PaddleOCRVLModel                       string
	DocumentScanStructureEngine            string
	DocumentScanSecondOpinionEngine        string
	TrOCRModel                             string
	DocumentScanLanguages                  []string
	DocumentScanMaxImages                  int
	DocumentScanMaxPages                   int
	DocumentScanMaxImageBytes              int64
	DocumentScanModelTimeout               time.Duration
	DocumentScanMaxConcurrentJobs          int
	DocumentScanRateLimitPerSessionPerHour int
	DocumentScanRateLimitPerIPPerHour      int

	// VideoSummary is the MM74 video summary configuration (video_summary.go).
	VideoSummary VideoSummaryConfig

	// Assistant is Medi's configuration (MM104, assistant.go).
	Assistant AssistantConfig
	// Burst is the GPU burst configuration (MM124, burst.go).
	Burst BurstConfig
	// Lab is the private Lab configuration (MM138, lab.go).
	Lab LabConfig
	// Reviews is the reviews configuration (MM149, reviews.go).
	Reviews ReviewsConfig
	// Admin is the /api/admin email allowlist (MM149, reviews.go).
	Admin AdminConfig
	// Feedback is the tool feedback configuration (MM164, feedback.go).
	Feedback FeedbackConfig
	// Waitlist is the app waitlist's rate limits (MM180, waitlist.go).
	Waitlist WaitlistConfig
	// Connector is the AI app connector (MM208, connector.go); off by default.
	Connector ConnectorConfig

	// DR AI Chat Test Lab (/dr/demos/chat-lab) — a ChatGPT-style chat backed by
	// OpenRouter, called from THIS API (never from the Next.js layer) so the key
	// stays on the home server and every request passes RequireDoubleRavenAuth.
	// An empty OpenRouterAPIKey fails closed: the chat-lab send/models endpoints
	// return 503 (same philosophy as the nil DR verifier). DRChatLabModelRules is
	// a CSV of allow rules against the live OpenRouter catalog — a rule ending in
	// '/' is a provider prefix match (e.g. "anthropic/"), anything else is an
	// exact model-id match (e.g. "z-ai/glm-5.2"). Lowercased at load
	// (splitCSVLower) so matching is a plain case-insensitive compare.
	// DRChatLabTitleModel optionally names a cheap model for auto-titling new
	// chats; empty disables LLM titling (fallback: first-message truncation).
	OpenRouterAPIKey         string
	OpenRouterBaseURL        string
	DRChatLabModelRules      []string
	DRChatLabTitleModel      string
	DRChatLabMaxOutputTokens int
	DRChatLabAttributionURL  string
	// Chat-lab Projects: DRChatLabMemoryModel names a cheap model that
	// regenerates each project's living memory; empty disables memory
	// (projects work, memory shows 'disabled'). Regeneration is nightly and
	// hash-gated (see dr_chatlab_memory_hashes.go): DRChatLabMemoryJobHour +
	// DRChatLabMemoryJobTZ schedule the sweep in a WALL-CLOCK timezone
	// (default 4 AM America/Denver) — the ONE deliberate exception to
	// UTC-thinking, so the hour survives DST; resolved with time.LoadLocation,
	// falling back to UTC (fail-open) when the zone name is invalid.
	// DRChatLabMemoryMaxChars caps the generated memory (the structured
	// six-section briefing needs room — default 8192).
	// DRChatLabToolMaxRounds bounds the read_asset tool-execution loop per
	// send; DRChatLabAssetReadCapBytes caps one text/code asset read returned
	// to the model.
	DRChatLabMemoryModel       string
	DRChatLabMemoryMaxChars    int
	DRChatLabMemoryJobHour     int
	DRChatLabMemoryJobTZ       string
	DRChatLabToolMaxRounds     int
	DRChatLabAssetReadCapBytes int

	// Double Raven Portal desktop app installers (private Electron builds in
	// the shared S3 bucket, served only as short-TTL presigned GETs behind
	// /api/dr). One key per platform so a version bump is an env change plus an
	// upload — no deploy. The default keys contain LITERAL spaces (they mirror
	// the electron-builder artifact names); the SDK presigner handles encoding.
	DRDesktopMacArm64Key string
	DRDesktopMacIntelKey string
	DRDesktopWindowsKey  string

	// Voices (MM77): see voices.go. Filled by applyVoicesConfig.
	Voices                          VoicesConfig
	GPUSchedulerDefaultVoicesDevice string
	VoicesTiers                     VoicesTierConfig
}

func Load() *Config {
	maxFileSize := getEnvInt64("MAX_FILE_SIZE_BYTES", 10000*1024*1024)
	anonOps := getEnvInt("TIER_ANON_OPS_PER_DAY", 5)
	freeOps := getEnvInt("TIER_FREE_OPS_PER_DAY", 30)
	premiumOps := getEnvInt("TIER_PREMIUM_OPS_PER_DAY", 300)
	proOps := getEnvInt("TIER_PRO_OPS_PER_DAY", 700)
	cfg := &Config{
		Port:               DefaultPort,
		UploadDir:          getEnv("UPLOAD_DIR", "uploads"),
		OutputDir:          getEnv("OUTPUT_DIR", "outputs"),
		TempDir:            getEnv("TEMP_DIR", "temp"),
		MaxFileSize:        maxFileSize,
		MaxVideoUpload:     getEnvInt64("MAX_VIDEO_UPLOAD_SIZE_BYTES", maxFileSize),
		CommandTimeout:     time.Duration(getEnvInt("COMMAND_TIMEOUT_SECONDS", 6*60*60)) * time.Second,
		AnalysisWorkers:    getEnvInt("ANALYSIS_WORKERS", 1),
		AWSRegion:          getEnv("AWS_REGION", "us-west-2"),
		S3Bucket:           getEnv("S3_BUCKET", "media-manipulator"),
		S3Endpoint:         getEnv("AWS_S3_ENDPOINT", ""),
		S3PresignTTL:       time.Duration(getEnvInt("S3_PRESIGN_TTL_SECONDS", 15*60)) * time.Second,
		S3ResultPresignTTL: time.Duration(getEnvInt("S3_RESULT_PRESIGN_TTL_SECONDS", 30*60)) * time.Second,
		S3ResultPrefix:     getEnv("S3_RESULT_PREFIX", "results"),
		AWSCLIBin:          getEnv("AWS_CLI_BIN", "aws"),

		AIEnabled:       getEnvBool("AI_ENABLED", true),
		AIRootDir:       getEnv("AI_ROOT_DIR", "/opt/media-manipulator-ai"),
		AICUDAGPU:       getEnvIntDefault("AI_CUDA_GPU", 1),
		AIVulkanGPU:     getEnvIntDefault("AI_VULKAN_GPU", 1),
		DeepFilterBin:   getEnv("AI_DEEPFILTER_BIN", "/opt/media-manipulator-ai/venvs/audio-clean/bin/deepFilter"),
		DemucsBin:       getEnv("AI_DEMUCS_BIN", "/opt/media-manipulator-ai/venvs/audio-separate/bin/demucs"),
		DemucsModel:     getEnv("AI_DEMUCS_MODEL", "htdemucs"),
		Demucs6SModel:   getEnv("AI_DEMUCS_6S_MODEL", "htdemucs_6s"),
		Demucs6SEnabled: getEnvBool("AI_DEMUCS_6S_ENABLED", false),
		VisionPython:    getEnv("AI_VISION_PYTHON", "/opt/media-manipulator-ai/venvs/vision-privacy/bin/python"),

		TranscribeSpeakersEnabled: getEnvBool("TRANSCRIBE_SPEAKERS_ENABLED", false),
		TranscribeSpeakersBin:     getEnv("TRANSCRIBE_SPEAKERS_BIN", "/opt/creatv/whisper-ct2-speakers/bin/whisper-ctranslate2"),

		FacePrivacyScript: getEnv("AI_FACE_PRIVACY_SCRIPT", "/opt/media-manipulator-ai/scripts/face_privacy.py"),
		TextRedactScript:  getEnv("AI_TEXT_REDACT_SCRIPT", "/opt/media-manipulator-ai/scripts/redact_text_pii.py"),
		RembgBin:          getEnv("AI_REMBG_BIN", "/opt/media-manipulator-ai/venvs/bg-remove/bin/rembg"),
		RembgEnvScript:    getEnv("AI_REMBG_ENV_SCRIPT", "/opt/media-manipulator-ai/env/onnxruntime-cuda-bg-remove.sh"),
		RembgModelDir:     getEnv("AI_REMBG_MODEL_DIR", "/opt/media-manipulator-ai/models/rembg"),
		RealESRGANBin:     getEnv("AI_REALESRGAN_BIN", "/opt/media-manipulator-ai/bin/realesrgan-ncnn-vulkan/realesrgan-ncnn-vulkan"),
		VulkanEnvScript:   getEnv("AI_VULKAN_ENV_SCRIPT", "/opt/media-manipulator-ai/env/vulkan-nvidia.sh"),

		AIUpscaleMaxOutputPixels: getEnvInt64("AI_UPSCALE_MAX_OUTPUT_PIXELS", 67108864),
		AIUpscale8xEnabled:       getEnvBool("AI_UPSCALE_8X_ENABLED", false),
		AIUpscale8xMethod:        normalizeUpscale8xMethod(getEnv("AI_UPSCALE_8X_METHOD", Upscale8xMethodX4X2)),

		LamaPython:         getEnv("AI_LAMA_PYTHON", "/opt/media-manipulator-ai/venvs/inpaint/bin/python"),
		RemoveObjectScript: getEnv("AI_REMOVE_OBJECT_SCRIPT", "/opt/media-manipulator-ai/scripts/remove_object_lama.py"),
		AIToolVRAMMiB: map[string]int64{
			"remove_background":   getEnvInt64("AI_VRAM_MIB_REMOVE_BACKGROUND", 4096),
			"ai_upscale":          getEnvInt64("AI_VRAM_MIB_AI_UPSCALE", 4096),
			"face_privacy":        getEnvInt64("AI_VRAM_MIB_FACE_PRIVACY", 4096),
			"redact_text":         getEnvInt64("AI_VRAM_MIB_REDACT_TEXT", 4096),
			"remove_object":       getEnvInt64("AI_VRAM_MIB_REMOVE_OBJECT", 4096),
			"deepfilter":          getEnvInt64("AI_VRAM_MIB_DEEPFILTER", 4096),
			"demucs":              getEnvInt64("AI_VRAM_MIB_DEMUCS", 4096),
			"frame_interpolation": getEnvInt64("AI_VRAM_MIB_FRAME_INTERPOLATION", 4096),
		},
		AnalysisGPUMaxWait: time.Duration(getEnvInt("ANALYSIS_GPU_MAX_WAIT_SECONDS", 120)) * time.Second,

		AIFrameInterpolationEnabled:            getEnvBool("AI_FRAME_INTERPOLATION_ENABLED", true),
		AIFrameInterpolationScript:             getEnv("AI_FRAME_INTERPOLATION_SCRIPT", "/opt/media-manipulator-ai/scripts/frame_interpolate_rife.py"),
		AIRIFEBin:                              getEnv("AI_RIFE_BIN", "/opt/media-manipulator-ai/bin/rife-ncnn-vulkan/rife-ncnn-vulkan"),
		AIRIFEModel:                            getEnv("AI_RIFE_MODEL", "/opt/media-manipulator-ai/bin/rife-ncnn-vulkan/models/rife-v4.6"),
		AIRIFEGPU:                              getEnvIntDefault("AI_RIFE_GPU", 1),
		AIRIFEThreads:                          getEnv("AI_RIFE_THREADS", "1:2:2"),
		AIFrameInterpolationMaxDurationSeconds: getEnvInt("AI_FRAME_INTERPOLATION_MAX_DURATION_SECONDS", 120),
		AIFrameInterpolationMaxHeight:          getEnvInt("AI_FRAME_INTERPOLATION_MAX_HEIGHT", 720),
		AIFrameInterpolationTempRoot:           getEnv("AI_FRAME_INTERPOLATION_TEMP_ROOT", "/opt/media-manipulator-ai/tmp"),

		// Operational DB
		DatabaseURL:            getEnv("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/media_manipulator?sslmode=disable"),
		AdminDatabaseURL:       getEnv("POSTGRES_ADMIN_DATABASE_URL", ""),
		APIAutoMigrate:         getEnvBool("API_AUTO_MIGRATE", false),
		MigrationsPath:         getEnv("MIGRATIONS_PATH", ""),
		TelemetryDBEnabled:     getEnvBool("TELEMETRY_DB_ENABLED", true),
		TelemetryAuditCommands: getEnvBool("TELEMETRY_AUDIT_COMMANDS", true),
		TelemetryWriteTimeout:  time.Duration(getEnvInt("TELEMETRY_WRITE_TIMEOUT_SECONDS", 5)) * time.Second,

		// Product analytics (media_manipulator_analytics, port 59998). Disabled
		// until ANALYTICS_SERVER_KEY is set to a value in that service's
		// SERVER_KEYS.
		AnalyticsIngestURL:   getEnv("ANALYTICS_INGEST_URL", "http://127.0.0.1:59998"),
		AnalyticsServerKey:   getEnv("ANALYTICS_SERVER_KEY", ""),
		AnalyticsEmitBuffer:  getEnvInt("ANALYTICS_EMIT_BUFFER", 512),
		AnalyticsEmitFlush:   time.Duration(getEnvInt("ANALYTICS_EMIT_FLUSH_MS", 2000)) * time.Millisecond,
		AnalyticsEmitTimeout: time.Duration(getEnvInt("ANALYTICS_EMIT_TIMEOUT_SECONDS", 5)) * time.Second,

		// Redis
		RedisURL:      getEnv("REDIS_URL", ""),
		RedisAddr:     getEnv("REDIS_ADDR", "127.0.0.1:6379"),
		RedisPassword: getEnv("REDIS_PASSWORD", ""),
		RedisDB:       getEnvIntDefault("REDIS_DB", 0),
		RedisEnabled:  getEnvBool("REDIS_ENABLED", true),

		// Geo
		MaxMindCityPath:   getEnv("MAXMIND_CITY_MMDB_PATH", ""),
		MaxMindASNPath:    getEnv("MAXMIND_ASN_MMDB_PATH", ""),
		GeoCacheTTL:       time.Duration(getEnvInt("GEO_CACHE_TTL_SECONDS", 86400)) * time.Second,
		GeoCacheKeyPrefix: getEnv("GEO_CACHE_KEY_PREFIX", "media-manipulator:api:geoip:v1:"),

		// Cleanup worker
		CleanupEnabled:             getEnvBool("CLEANUP_ENABLED", true),
		CleanupInterval:            time.Duration(getEnvInt("CLEANUP_INTERVAL_SECONDS", 900)) * time.Second,
		UploadRetention:            time.Duration(getEnvInt("UPLOAD_RETENTION_SECONDS", 86400)) * time.Second,
		OutputRetention:            time.Duration(getEnvInt("OUTPUT_RETENTION_SECONDS", 86400)) * time.Second,
		TempRetention:              time.Duration(getEnvInt("TEMP_RETENTION_SECONDS", 3600)) * time.Second,
		CleanupDryRun:              getEnvBool("CLEANUP_DRY_RUN", false),
		CleanupAuditMaxPathsPerRun: getEnvInt("CLEANUP_AUDIT_MAX_PATHS_PER_RUN", 1000),
		RetentionSweepDryRun:       getEnvBool("RETENTION_SWEEP_DRY_RUN", true),
		RetentionSweepBatch:        getEnvInt("RETENTION_SWEEP_BATCH", 200),
		RetentionSweepBudget:       time.Duration(getEnvInt("RETENTION_SWEEP_BUDGET_SECONDS", 300)) * time.Second,
		RetentionMaxAttempts:       getEnvInt("RETENTION_MAX_ATTEMPTS", 10),
		RetentionJobMapMaxAge:      time.Duration(getEnvInt("RETENTION_JOB_MAP_MAX_AGE_HOURS", 24)) * time.Hour,

		// Observability
		MetricsEnabled:      getEnvBool("METRICS_ENABLED", true),
		JobsNormalSeconds:   loadJobsNormalSeconds(),
		NotifyOutboxEnabled: getEnvBool("NOTIFY_OUTBOX_ENABLED", false),
		NotifyAnalyticsURL:  strings.TrimSpace(getEnv("NOTIFY_ANALYTICS_URL", "http://127.0.0.1:59998")),
		NotifyMonitorKey:    strings.TrimSpace(getEnv("NOTIFY_MONITOR_KEY", "")),
		PProfEnabled:        getEnvBool("PPROF_ENABLED", false),
		AdminDebugBindAddr:  getEnv("ADMIN_DEBUG_BIND_ADDR", ""),
		LogLevel:            getEnv("LOG_LEVEL", "info"),
		LogFormat:           getEnv("LOG_FORMAT", "json"),

		// Rate limiting
		RateLimitEnabled:                        getEnvBool("RATE_LIMIT_ENABLED", true),
		RateLimitPerIPRPS:                       getEnvFloat("RATE_LIMIT_PER_IP_RPS", 2),
		RateLimitPerIPBurst:                     getEnvInt("RATE_LIMIT_PER_IP_BURST", 20),
		RateLimitPerIPBurstAuthed:               getEnvInt("RATE_LIMIT_PER_IP_BURST_AUTHED", 60),
		RateLimitUploadsPerSessionPerHour:       getEnvInt("RATE_LIMIT_UPLOADS_PER_SESSION_PER_HOUR", 30),
		RateLimitUploadsPerIPPerHour:            getEnvInt("RATE_LIMIT_UPLOADS_PER_IP_PER_HOUR", 60),
		RateLimitPhotoProjectsPerSessionPerHour: getEnvInt("RATE_LIMIT_PHOTO_PROJECTS_PER_SESSION_PER_HOUR", getEnvInt("RATE_LIMIT_UPLOADS_PER_SESSION_PER_HOUR", 30)),
		RateLimitPhotoProjectsPerIPPerHour:      getEnvInt("RATE_LIMIT_PHOTO_PROJECTS_PER_IP_PER_HOUR", getEnvInt("RATE_LIMIT_UPLOADS_PER_IP_PER_HOUR", 60)),
		RateLimitPhotoExportPerSessionPerHour:   getEnvInt("RATE_LIMIT_PHOTO_EXPORT_PER_SESSION_PER_HOUR", getEnvInt("RATE_LIMIT_UPLOADS_PER_SESSION_PER_HOUR", 30)),
		RateLimitPhotoExportPerIPPerHour:        getEnvInt("RATE_LIMIT_PHOTO_EXPORT_PER_IP_PER_HOUR", getEnvInt("RATE_LIMIT_UPLOADS_PER_IP_PER_HOUR", 60)),
		RateLimitPhotoAIPerSessionPerHour:       getEnvInt("RATE_LIMIT_PHOTO_AI_PER_SESSION_PER_HOUR", 30),
		RateLimitPhotoAIPerIPPerHour:            getEnvInt("RATE_LIMIT_PHOTO_AI_PER_IP_PER_HOUR", 60),
		RateLimitTranscodesPerSessionPerHour:    getEnvInt("RATE_LIMIT_TRANSCODES_PER_SESSION_PER_HOUR", 10),
		RateLimitTranscodesPerIPPerHour:         getEnvInt("RATE_LIMIT_TRANSCODES_PER_IP_PER_HOUR", 20),
		RateLimitAnalysisPerSessionPerHour:      getEnvInt("RATE_LIMIT_ANALYSIS_PER_SESSION_PER_HOUR", 20),
		RateLimitAnalysisPerIPPerHour:           getEnvInt("RATE_LIMIT_ANALYSIS_PER_IP_PER_HOUR", 40),
		RateLimitAuditAllowed:                   getEnvBool("RATE_LIMIT_AUDIT_ALLOWED", false),
		RateLimitSharePerIPPerHour:              getEnvInt("RATE_LIMIT_SHARE_PER_IP_PER_HOUR", 1200),
		RateLimitResultMP3PerSessionPerHour:     getEnvInt("RATE_LIMIT_RESULT_MP3_PER_SESSION_PER_HOUR", 20),
		RateLimitResultMP3PerIPPerHour:          getEnvInt("RATE_LIMIT_RESULT_MP3_PER_IP_PER_HOUR", 40),
		ContactTo:                               getEnv("CONTACT_TO", "support@media-manipulator.com"),
		ContactPerSessionPerHour:                getEnvInt("CONTACT_PER_SESSION_PER_HOUR", 3),
		ContactPerIPPerHour:                     getEnvInt("CONTACT_PER_IP_PER_HOUR", 10),
		SharePublicBaseURL: strings.TrimRight(strings.TrimSpace(getEnv("SHARE_PUBLIC_BASE_URL",
			getEnv("BILLING_PUBLIC_BASE_URL", "https://media-manipulator.com"))), "/"),

		// Tier limits — see the struct comment. These defaults are the
		// published matrix; /pricing renders them via GET /api/tiers.
		//
		// DEFAULT ON as of the Phase 4 UI release. The quota meter, the
		// contextual account panel and /pricing all ship in the same change, so
		// a 429 now arrives with an explanation and a way forward instead of
		// being a dead end.
		//
		// This is the single kill switch for the whole tier system, not just
		// for counting: with it off, middleware.TierContext attaches no
		// resolver, so the upload byte caps, the source-duration check, the
		// transcode ladder and the Studio project cap all fall back to the
		// pre-tier global-config behaviour exactly.
		TierQuotaEnabled: getEnvBool("TIER_QUOTA_ENABLED", true),

		ResultOwnershipEnforce:    getEnvBool("RESULT_OWNERSHIP_ENFORCE", true),
		JobStatusOwnershipEnforce: getEnvBool("JOB_STATUS_OWNERSHIP_ENFORCE", false),
		PublicAPIBaseURL:          NormalizePublicAPIBaseURL(getEnv("PUBLIC_API_BASE_URL", "https://api.media-manipulator.com")),
		DownloadLinkSecret:        getEnv("DOWNLOAD_LINK_SECRET", ""),
		DownloadLinkTTL:           clampDuration(time.Duration(getEnvInt("DOWNLOAD_LINK_TTL_SECONDS", 300))*time.Second, 30*time.Second, time.Hour),

		TierAnonOpsPerDay:             anonOps,
		TierAnonExportsPerDay:         getEnvInt("TIER_ANON_EXPORTS_PER_DAY", anonOps),
		TierAnonAIOpsPerDay:           getEnvInt("TIER_ANON_AI_OPS_PER_DAY", 3),
		TierAnonMaxFileBytes:          getEnvInt64("TIER_ANON_MAX_FILE_BYTES", 200*1024*1024),
		TierAnonMaxVideoSeconds:       getEnvInt("TIER_ANON_MAX_VIDEO_SECONDS", 5*60),
		TierAnonMaxOutputHeight:       getEnvInt("TIER_ANON_MAX_OUTPUT_HEIGHT", 1080),
		TierAnonMaxLadderHeight:       getEnvInt("TIER_ANON_MAX_LADDER_HEIGHT", 720),
		TierAnonStudioProjects:        getEnvIntDefault("TIER_ANON_STUDIO_PROJECTS", 1),
		TierAnonRetentionHours:        getEnvInt("TIER_ANON_RETENTION_HOURS", 24),
		TierAnonStudioVersionAutoKeep: getEnvInt("TIER_ANON_STUDIO_VERSION_AUTO_KEEP", 20),

		TierFreeOpsPerDay:             freeOps,
		TierFreeExportsPerDay:         getEnvInt("TIER_FREE_EXPORTS_PER_DAY", freeOps),
		TierFreeAIOpsPerDay:           getEnvInt("TIER_FREE_AI_OPS_PER_DAY", 10),
		TierFreeMaxFileBytes:          getEnvInt64("TIER_FREE_MAX_FILE_BYTES", 1024*1024*1024),
		TierFreeMaxVideoSeconds:       getEnvInt("TIER_FREE_MAX_VIDEO_SECONDS", 20*60),
		TierFreeMaxOutputHeight:       getEnvInt("TIER_FREE_MAX_OUTPUT_HEIGHT", 1440),
		TierFreeMaxLadderHeight:       getEnvInt("TIER_FREE_MAX_LADDER_HEIGHT", 1080),
		TierFreeStudioProjects:        getEnvIntDefault("TIER_FREE_STUDIO_PROJECTS", 5),
		TierFreeRetentionHours:        getEnvInt("TIER_FREE_RETENTION_HOURS", 7*24),
		TierFreeStudioVersionAutoKeep: getEnvInt("TIER_FREE_STUDIO_VERSION_AUTO_KEEP", 20),

		TierPremiumOpsPerDay:             premiumOps,
		TierPremiumExportsPerDay:         getEnvInt("TIER_PREMIUM_EXPORTS_PER_DAY", premiumOps),
		TierPremiumAIOpsPerDay:           getEnvInt("TIER_PREMIUM_AI_OPS_PER_DAY", 100),
		TierPremiumMaxFileBytes:          getEnvInt64("TIER_PREMIUM_MAX_FILE_BYTES", 5*1024*1024*1024),
		TierPremiumMaxVideoSeconds:       getEnvInt("TIER_PREMIUM_MAX_VIDEO_SECONDS", 2*60*60),
		TierPremiumMaxOutputHeight:       getEnvInt("TIER_PREMIUM_MAX_OUTPUT_HEIGHT", 2160),
		TierPremiumMaxLadderHeight:       getEnvInt("TIER_PREMIUM_MAX_LADDER_HEIGHT", 2160),
		TierPremiumStudioProjects:        getEnvIntDefault("TIER_PREMIUM_STUDIO_PROJECTS", -1),
		TierPremiumRetentionHours:        getEnvInt("TIER_PREMIUM_RETENTION_HOURS", 30*24),
		TierPremiumStudioVersionAutoKeep: getEnvInt("TIER_PREMIUM_STUDIO_VERSION_AUTO_KEEP", 20),

		TierProOpsPerDay:     proOps,
		TierProExportsPerDay: getEnvInt("TIER_PRO_EXPORTS_PER_DAY", proOps),
		TierProAIOpsPerDay:   getEnvInt("TIER_PRO_AI_OPS_PER_DAY", 200),
		// The remaining TIER_PRO_* default to Premium; filled in after the
		// literal below, once the Premium values are resolved.

		// Motion (MM43): the design §3.4 matrix, anonymous/free/premium rows.
		TierAnonVectorExportsPerDay:      getEnvInt("TIER_ANON_VECTOR_EXPORTS_PER_DAY", 2),
		TierAnonVectorFormats:            splitCSVLower(getEnv("TIER_ANON_VECTOR_FORMATS", "svg_animated")),
		TierAnonVectorProjects:           getEnvIntDefault("TIER_ANON_VECTOR_PROJECTS", 1),
		TierAnonVectorMaxDurationMs:      getEnvIntDefault("TIER_ANON_VECTOR_MAX_DURATION_MS", 10000),
		TierAnonVectorVideoMaxHeight:     getEnvIntDefault("TIER_ANON_VECTOR_VIDEO_MAX_HEIGHT", 0),
		TierAnonVectorVideoMaxFps:        getEnvIntDefault("TIER_ANON_VECTOR_VIDEO_MAX_FPS", 0),
		TierAnonVectorVideoMaxSeconds:    getEnvIntDefault("TIER_ANON_VECTOR_VIDEO_MAX_SECONDS", 0),
		TierFreeVectorExportsPerDay:      getEnvInt("TIER_FREE_VECTOR_EXPORTS_PER_DAY", 5),
		TierFreeVectorFormats:            splitCSVLower(getEnv("TIER_FREE_VECTOR_FORMATS", "svg_animated,lottie,import_lottie,import_svg_vectorize")),
		TierFreeVectorProjects:           getEnvIntDefault("TIER_FREE_VECTOR_PROJECTS", 3),
		TierFreeVectorMaxDurationMs:      getEnvIntDefault("TIER_FREE_VECTOR_MAX_DURATION_MS", 0),
		TierFreeVectorVideoMaxHeight:     getEnvIntDefault("TIER_FREE_VECTOR_VIDEO_MAX_HEIGHT", 0),
		TierFreeVectorVideoMaxFps:        getEnvIntDefault("TIER_FREE_VECTOR_VIDEO_MAX_FPS", 0),
		TierFreeVectorVideoMaxSeconds:    getEnvIntDefault("TIER_FREE_VECTOR_VIDEO_MAX_SECONDS", 0),
		TierPremiumVectorExportsPerDay:   getEnvInt("TIER_PREMIUM_VECTOR_EXPORTS_PER_DAY", 30),
		TierPremiumVectorFormats:         splitCSVLower(getEnv("TIER_PREMIUM_VECTOR_FORMATS", "svg_animated,lottie,import_lottie,import_svg_vectorize,react_tsx,js_ts,flutter,gif")),
		TierPremiumVectorProjects:        getEnvIntDefault("TIER_PREMIUM_VECTOR_PROJECTS", 25),
		TierPremiumVectorMaxDurationMs:   getEnvIntDefault("TIER_PREMIUM_VECTOR_MAX_DURATION_MS", 0),
		TierPremiumVectorVideoMaxHeight:  getEnvIntDefault("TIER_PREMIUM_VECTOR_VIDEO_MAX_HEIGHT", 720),
		TierPremiumVectorVideoMaxFps:     getEnvIntDefault("TIER_PREMIUM_VECTOR_VIDEO_MAX_FPS", 0),
		TierPremiumVectorVideoMaxSeconds: getEnvIntDefault("TIER_PREMIUM_VECTOR_VIDEO_MAX_SECONDS", 15),
		VectorMaxDocBytes:                getEnvInt("VECTOR_MAX_DOC_BYTES", 4*1024*1024),

		TierAnonPhotoProjects:                  getEnvIntDefault("TIER_ANON_PHOTO_PROJECTS", 0),
		TierFreePhotoProjects:                  getEnvIntDefault("TIER_FREE_PHOTO_PROJECTS", 5),
		TierPremiumPhotoProjects:               getEnvIntDefault("TIER_PREMIUM_PHOTO_PROJECTS", 50),
		TierAnonPhotoMaxMegapixels:             getEnvInt("TIER_ANON_PHOTO_MAX_MEGAPIXELS", 12),
		TierFreePhotoMaxMegapixels:             getEnvInt("TIER_FREE_PHOTO_MAX_MEGAPIXELS", 12),
		TierPremiumPhotoMaxMegapixels:          getEnvInt("TIER_PREMIUM_PHOTO_MAX_MEGAPIXELS", 120),
		TierAnonPhotoPresets:                   getEnvIntDefault("TIER_ANON_PHOTO_PRESETS", 0),
		TierFreePhotoPresets:                   getEnvIntDefault("TIER_FREE_PHOTO_PRESETS", 10),
		TierPremiumPhotoPresets:                getEnvIntDefault("TIER_PREMIUM_PHOTO_PRESETS", 100),
		TierAnonPhotoContentLayers:             getEnvIntDefault("TIER_ANON_PHOTO_CONTENT_LAYERS", 8),
		TierFreePhotoContentLayers:             getEnvIntDefault("TIER_FREE_PHOTO_CONTENT_LAYERS", 8),
		TierPremiumPhotoContentLayers:          getEnvIntDefault("TIER_PREMIUM_PHOTO_CONTENT_LAYERS", 32),
		RateLimitPhotoPresetsPerSessionPerHour: getEnvInt("RATE_LIMIT_PHOTO_PRESETS_PER_SESSION_PER_HOUR", 200),
		RateLimitPhotoPresetsPerIPPerHour:      getEnvInt("RATE_LIMIT_PHOTO_PRESETS_PER_IP_PER_HOUR", 400),
		TierAnonPhotoBatch:                     getEnvIntDefault("TIER_ANON_PHOTO_BATCH", 0),
		TierFreePhotoBatch:                     getEnvIntDefault("TIER_FREE_PHOTO_BATCH", 3),
		TierPremiumPhotoBatch:                  getEnvIntDefault("TIER_PREMIUM_PHOTO_BATCH", 10),
		PhotoEnabled:                           getEnvBool("PHOTO_ENABLED", true),
		PhotoDir:                               getEnv("PHOTO_DIR", "uploads/photo"),
		PhotoMaxDocBytes:                       getEnvInt("PHOTO_MAX_DOC_BYTES", 8*1024*1024),
		PhotoMaxMegapixels:                     getEnvInt("PHOTO_MAX_MEGAPIXELS", 120),
		PhotoIngestTimeoutSeconds:              getEnvInt("PHOTO_INGEST_TIMEOUT_SECONDS", 60),
		PhotoPython:                            getEnv("PHOTO_PYTHON", "/opt/media-manipulator-ai/venvs/photo/bin/python"),
		PhotoRenderScript:                      getEnv("PHOTO_RENDER_SCRIPT", "/opt/media-manipulator-ai/scripts/photo_render.py"),
		PhotoRenderTimeoutSeconds:              getEnvInt("PHOTO_RENDER_TIMEOUT_SECONDS", 300),
		PhotoSubjectModel:                      getEnv("PHOTO_SUBJECT_MODEL", "isnet-general-use"),
		PhotoSubjectTimeoutSeconds:             getEnvInt("PHOTO_SUBJECT_TIMEOUT_SECONDS", 90),
		PhotoHealTimeoutSeconds:                getEnvInt("PHOTO_HEAL_TIMEOUT_SECONDS", 300),
		PhotoRenderConcurrency:                 getEnvInt("PHOTO_RENDER_CONCURRENCY", 2),

		// Operator allowlist — see the struct doc. Same loader as
		// DR_ALLOWED_EMAILS so membership is a plain lowercase compare.
		OperatorEmails: splitCSVLower(getEnv("OPERATOR_EMAILS", "")),

		// Billing — see the struct doc. Dark by default.
		BillingEnabled:                   getEnvBool("BILLING_ENABLED", false),
		StripeSecretKey:                  strings.TrimSpace(getEnv("STRIPE_SECRET_KEY", "")),
		StripeWebhookSecret:              strings.TrimSpace(getEnv("STRIPE_WEBHOOK_SECRET", "")),
		StripePricePremiumMonthly:        strings.TrimSpace(getEnv("STRIPE_PRICE_PREMIUM_MONTHLY", "")),
		StripePricePremiumYearly:         strings.TrimSpace(getEnv("STRIPE_PRICE_PREMIUM_YEARLY", "")),
		StripeAPIVersion:                 strings.TrimSpace(getEnv("STRIPE_API_VERSION", "")),
		StripePricePremiumMonthlyRetain7: strings.TrimSpace(getEnv("STRIPE_PRICE_PREMIUM_MONTHLY_RETAIN7", "")),
		StripePricePremiumMonthlyRetain6: strings.TrimSpace(getEnv("STRIPE_PRICE_PREMIUM_MONTHLY_RETAIN6", "")),
		StripePriceProMonthly:            strings.TrimSpace(getEnv("STRIPE_PRICE_PRO_MONTHLY", "")),
		StripePriceProYearly:             strings.TrimSpace(getEnv("STRIPE_PRICE_PRO_YEARLY", "")),
		StripeAutomaticTax:               getEnvBool("STRIPE_AUTOMATIC_TAX", false),
		BillingGraceDays:                 getEnvInt("BILLING_GRACE_DAYS", 7),
		PushEnabled:                      getEnvBool("PUSH_ENABLED", false),
		EmailEnabled:                     getEnvBool("EMAIL_ENABLED", false),
		EmailProviderAPIKey:              strings.TrimSpace(getEnv("EMAIL_PROVIDER_API_KEY", "")),
		EmailFrom:                        strings.TrimSpace(getEnv("EMAIL_FROM", "")),
		EmailReplyTo:                     strings.TrimSpace(getEnv("EMAIL_REPLY_TO", "")),
		EmailPublicBaseURL: strings.TrimRight(strings.TrimSpace(getEnv("EMAIL_PUBLIC_BASE_URL",
			getEnv("BILLING_PUBLIC_BASE_URL", "https://media-manipulator.com"))), "/"),
		EmailDigestInterval: time.Duration(getEnvInt("EMAIL_DIGEST_INTERVAL_HOURS", 24)) * time.Hour,

		BillingPublicBaseURL:      strings.TrimRight(strings.TrimSpace(getEnv("BILLING_PUBLIC_BASE_URL", "https://media-manipulator.com")), "/"),
		BillingPriceMonthlyUSD:    getEnvInt("BILLING_PRICE_MONTHLY_USD", 8),
		BillingPriceYearlyUSD:     getEnvInt("BILLING_PRICE_YEARLY_USD", 80),
		BillingPriceProMonthlyUSD: getEnvInt("BILLING_PRICE_PRO_MONTHLY_USD", 15),
		BillingPriceProYearlyUSD:  getEnvInt("BILLING_PRICE_PRO_YEARLY_USD", 150),
		BillingEURCountries:       ParseCountryList(getEnv("BILLING_EUR_COUNTRIES", DefaultBillingEURCountries)),

		// FFmpeg validation
		MaxVideoDurationSeconds: getEnvInt("MAX_VIDEO_DURATION_SECONDS", 7200),
		MaxVideoWidth:           getEnvInt("MAX_VIDEO_WIDTH", 3840),
		MaxVideoHeight:          getEnvInt("MAX_VIDEO_HEIGHT", 2160),
		MaxVideoPixels:          getEnvInt64("MAX_VIDEO_PIXELS", 8294400),
		MaxVideoFPS:             getEnvInt("MAX_VIDEO_FPS", 120),
		MaxAudioDurationSeconds: getEnvInt("MAX_AUDIO_DURATION_SECONDS", 14400),

		// GPU scheduler
		GPUSchedulerEnabled:                        getEnvBool("GPU_SCHEDULER_ENABLED", true),
		GPUSchedulerDevices:                        splitCSV(getEnv("GPU_SCHEDULER_DEVICES", "")),
		GPUSchedulerDefaultWhisperDevice:           getEnv("GPU_SCHEDULER_DEFAULT_WHISPER_DEVICE", ""),
		GPUSchedulerDefaultRealESRGANDevice:        getEnv("GPU_SCHEDULER_DEFAULT_REALESRGAN_DEVICE", ""),
		GPUSchedulerDefaultVLMDevice:               getEnv("GPU_SCHEDULER_DEFAULT_VLM_DEVICE", ""),
		GPUSchedulerWhisperConcurrencyPerDevice:    getEnvInt("GPU_SCHEDULER_WHISPER_CONCURRENCY_PER_DEVICE", 1),
		GPUSchedulerRealESRGANConcurrencyPerDevice: getEnvInt("GPU_SCHEDULER_REALESRGAN_CONCURRENCY_PER_DEVICE", 1),
		GPUSchedulerVLMConcurrencyPerDevice:        getEnvInt("GPU_SCHEDULER_VLM_CONCURRENCY_PER_DEVICE", 1),

		// Safety / compliance
		SafetyIncidentRetentionDays: getEnvInt("SAFETY_INCIDENT_RETENTION_DAYS", 365),

		// AI Video Restoration
		RestoreEnabled:                    getEnvBool("RESTORE_ENABLED", true),
		RestoreBasicVSRPPEnabled:          getEnvBool("RESTORE_BASICVSRPP_ENABLED", true),
		RestoreMaxClipSeconds:             getEnvFloat("RESTORE_MAX_CLIP_SECONDS", 15),
		RestoreRecommendedClipSeconds:     getEnvFloat("RESTORE_RECOMMENDED_CLIP_SECONDS", 10),
		RestoreMaxFrames:                  getEnvInt("RESTORE_MAX_FRAMES", 450),
		RestoreMaxSourceWidth:             getEnvInt("RESTORE_MAX_SOURCE_WIDTH", 1920),
		RestoreMaxSourceHeight:            getEnvInt("RESTORE_MAX_SOURCE_HEIGHT", 1080),
		RestoreMaxConcurrentJobs:          getEnvInt("RESTORE_MAX_CONCURRENT_JOBS", 1),
		RestoreModelTimeout:               time.Duration(getEnvInt("RESTORE_MODEL_TIMEOUT_SECONDS", 4500)) * time.Second,
		RestoreUploadTimeout:              time.Duration(getEnvInt("RESTORE_UPLOAD_TIMEOUT_SECONDS", 3*60*60)) * time.Second,
		RestoreResultPresignTTL:           time.Duration(getEnvInt("RESTORE_RESULT_PRESIGN_TTL_SECONDS", 21600)) * time.Second,
		RestoreRateLimitPerSessionPerHour: getEnvInt("RESTORE_RATE_LIMIT_PER_SESSION_PER_HOUR", 2),
		RestoreRateLimitPerIPPerHour:      getEnvInt("RESTORE_RATE_LIMIT_PER_IP_PER_HOUR", 4),
		AIRestoreCUDAGPU:                  getEnvIntDefault("AI_RESTORE_CUDA_GPU", 0),
		AIRestoreVulkanGPU:                getEnvIntDefault("AI_RESTORE_VULKAN_GPU", 1),
		AIRestorePython:                   getEnv("AI_RESTORE_PYTHON", "/opt/media-manipulator-ai/venvs/restore-sr/bin/python"),
		AIRestoreMMPython:                 getEnv("AI_RESTORE_MM_PYTHON", "/opt/media-manipulator-ai/venvs/restore-vsr-mm/bin/python"),
		AIRestoreFramesScript:             getEnv("AI_RESTORE_FRAMES_SCRIPT", "/opt/media-manipulator-ai/scripts/restore_frames.py"),
		AIRestoreVideoScript:              getEnv("AI_RESTORE_VIDEO_SCRIPT", "/opt/media-manipulator-ai/scripts/restore_video.py"),
		AIRestoreModelsDir:                getEnv("AI_RESTORE_MODELS_DIR", "/opt/media-manipulator-ai/models/restore"),
		AIRestoreReposDir:                 getEnv("AI_RESTORE_REPOS_DIR", "/opt/media-manipulator-ai/repos"),
		RestoreEstSecondsPerFrame: map[string]float64{
			"realesrgan": getEnvFloat("RESTORE_EST_SPF_REALESRGAN", 0.8),
			"swinir":     getEnvFloat("RESTORE_EST_SPF_SWINIR", 3.5),
			"hat":        getEnvFloat("RESTORE_EST_SPF_HAT", 5.0),
			"basicvsrpp": getEnvFloat("RESTORE_EST_SPF_BASICVSRPP", 1.0),
			"rvrt":       getEnvFloat("RESTORE_EST_SPF_RVRT", 3.0),
			"vrt":        getEnvFloat("RESTORE_EST_SPF_VRT", 7.0),
		},
		RestoreVRAMMiB: map[string]int64{
			"realesrgan": getEnvInt64("RESTORE_VRAM_MIB_REALESRGAN", 3000),
			"swinir":     getEnvInt64("RESTORE_VRAM_MIB_SWINIR", 9000),
			"hat":        getEnvInt64("RESTORE_VRAM_MIB_HAT", 10000),
			"basicvsrpp": getEnvInt64("RESTORE_VRAM_MIB_BASICVSRPP", 11000),
			"rvrt":       getEnvInt64("RESTORE_VRAM_MIB_RVRT", 12000),
			"vrt":        getEnvInt64("RESTORE_VRAM_MIB_VRT", 14000),
		},
		RestoreRequireFirebaseAuth:   getEnvBool("RESTORE_REQUIRE_FIREBASE_AUTH", false),
		FirebaseProjectID:            getEnv("FIREBASE_PROJECT_ID", ""),
		GoogleApplicationCredentials: getEnv("GOOGLE_APPLICATION_CREDENTIALS", ""),

		// Double Raven portal authz backstop (see struct doc). Lowercased at load
		// so the middleware can do a plain case-insensitive membership check.
		DRAllowedEmails: splitCSVLower(getEnv("DR_ALLOWED_EMAILS", "")),

		ImageRestoreEnabled:                    getEnvBool("IMAGE_RESTORE_ENABLED", true),
		ImageRestoreCodeFormerEnabled:          getEnvBool("IMAGE_RESTORE_CODEFORMER_ENABLED", false),
		ImageRestoreMaxSourceWidth:             getEnvInt("IMAGE_RESTORE_MAX_SOURCE_WIDTH", 12000),
		ImageRestoreMaxSourceHeight:            getEnvInt("IMAGE_RESTORE_MAX_SOURCE_HEIGHT", 12000),
		ImageRestoreMaxOutputPixels:            getEnvInt64("IMAGE_RESTORE_MAX_OUTPUT_PIXELS", 67108864),
		ImageRestoreMaxOutputs:                 getEnvInt("IMAGE_RESTORE_MAX_OUTPUTS", 12),
		ImageRestoreMaxConcurrentJobs:          getEnvInt("IMAGE_RESTORE_MAX_CONCURRENT_JOBS", 1),
		ImageRestoreModelTimeout:               time.Duration(getEnvInt("IMAGE_RESTORE_MODEL_TIMEOUT_SECONDS", 1800)) * time.Second,
		ImageRestoreRateLimitPerSessionPerHour: getEnvInt("IMAGE_RESTORE_RATE_LIMIT_PER_SESSION_PER_HOUR", 6),
		ImageRestoreRateLimitPerIPPerHour:      getEnvInt("IMAGE_RESTORE_RATE_LIMIT_PER_IP_PER_HOUR", 12),
		AIFaceRestorePython:                    getEnv("AI_FACE_RESTORE_PYTHON", "/opt/media-manipulator-ai/venvs/face-restore/bin/python"),
		AIFaceRestoreScript:                    getEnv("AI_FACE_RESTORE_SCRIPT", "/opt/media-manipulator-ai/scripts/restore_image_faces.py"),
		AIPrecleanPython:                       getEnv("AI_PRECLEAN_PYTHON", "/opt/media-manipulator-ai/venvs/preclean/bin/python"),
		AIPrecleanScript:                       getEnv("AI_PRECLEAN_SCRIPT", "/opt/media-manipulator-ai/scripts/preclean_image.py"),
		ImageRestoreEstSecondsPerMegapixel: map[string]float64{
			"fbcnn":      getEnvFloat("IMAGE_RESTORE_EST_SPM_FBCNN", 3),
			"scunet":     getEnvFloat("IMAGE_RESTORE_EST_SPM_SCUNET", 8),
			"nafnet":     getEnvFloat("IMAGE_RESTORE_EST_SPM_NAFNET", 6),
			"realesrgan": getEnvFloat("IMAGE_RESTORE_EST_SPM_REALESRGAN", 2),
			"swinir":     getEnvFloat("IMAGE_RESTORE_EST_SPM_SWINIR", 12),
			"hat":        getEnvFloat("IMAGE_RESTORE_EST_SPM_HAT", 18),
			"gfpgan":     getEnvFloat("IMAGE_RESTORE_EST_SPM_GFPGAN", 6),
			"codeformer": getEnvFloat("IMAGE_RESTORE_EST_SPM_CODEFORMER", 8),
		},
		ImageRestoreVRAMMiB: map[string]int64{
			"fbcnn":      getEnvInt64("IMAGE_RESTORE_VRAM_MIB_FBCNN", 3000),
			"scunet":     getEnvInt64("IMAGE_RESTORE_VRAM_MIB_SCUNET", 4000),
			"nafnet":     getEnvInt64("IMAGE_RESTORE_VRAM_MIB_NAFNET", 4000),
			"realesrgan": getEnvInt64("IMAGE_RESTORE_VRAM_MIB_REALESRGAN", 3000),
			"swinir":     getEnvInt64("IMAGE_RESTORE_VRAM_MIB_SWINIR", 9000),
			"hat":        getEnvInt64("IMAGE_RESTORE_VRAM_MIB_HAT", 10000),
			"gfpgan":     getEnvInt64("IMAGE_RESTORE_VRAM_MIB_GFPGAN", 5000),
			"codeformer": getEnvInt64("IMAGE_RESTORE_VRAM_MIB_CODEFORMER", 6000),
		},

		// Content Studio — getEnvIntDefault for the GPU index so device 0 is a
		// valid override (getEnvInt rejects <= 0).
		ContentStudioGPUIndex:      getEnvIntDefault("CONTENT_STUDIO_GPU_INDEX", 1),
		StudioCPUEncodeConcurrency: getEnvIntDefault("STUDIO_CPU_ENCODE_CONCURRENCY", 2),
		ContentStudioProxyHeight:   getEnvInt("CONTENT_STUDIO_PROXY_HEIGHT", 720),
		ContentStudioS3Prefix:      getEnv("CONTENT_STUDIO_S3_PREFIX", "studio"),
		ContentStudioFontFile:      getEnv("CONTENT_STUDIO_FONT_FILE", "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"),
		ContentStudioFontsDir:      getEnv("CONTENT_STUDIO_FONTS_DIR", "assets/fonts/studio"),

		// AI Document Scan
		DocumentScanEnabled:                    getEnvBool("DOCUMENT_SCAN_ENABLED", true),
		DocumentScanDocxEnabled:                getEnvBool("DOCUMENT_SCAN_DOCX_ENABLED", true),
		DocumentScanHandwritingEnabled:         getEnvBool("DOCUMENT_SCAN_HANDWRITING_ENABLED", true),
		DocumentScanSecondOpinionEnabled:       getEnvBool("DOCUMENT_SCAN_SECOND_OPINION_ENABLED", false),
		DocumentScanSummaryEnabled:             getEnvBool("DOCUMENT_SCAN_SUMMARY_ENABLED", false),
		AIDocumentOCRPython:                    getEnv("AI_DOCUMENT_OCR_PYTHON", "/opt/media-manipulator-ai/venvs/document-ocr/bin/python"),
		AIDocumentOCRScript:                    getEnv("AI_DOCUMENT_OCR_SCRIPT", "/opt/media-manipulator-ai/scripts/document_ocr.py"),
		AIDocumentOCRGPU:                       getEnvIntDefault("AI_DOCUMENT_OCR_GPU", 1),
		AIDocumentOCRSecondaryGPU:              getEnvIntDefault("AI_DOCUMENT_OCR_SECONDARY_GPU", 0),
		PandocBin:                              getEnv("PANDOC_BIN", "pandoc"),
		DocumentScanOllamaURL:                  getEnv("DOCUMENT_SCAN_OLLAMA_URL", getEnv("OLLAMA_URL", "http://localhost:11434")),
		OllamaVLMModel:                         getEnv("OLLAMA_VLM_MODEL", "qwen3-vl:8b-instruct-q8_0"),
		OllamaTextModel:                        getEnv("OLLAMA_TEXT_MODEL", "qwen3.5:9b-q8_0"),
		PaddleOCRVLEndpoint:                    getEnv("PADDLEOCR_VL_ENDPOINT", "http://127.0.0.1:8080/v1"),
		PaddleOCRVLModel:                       getEnv("PADDLEOCR_VL_MODEL", "PaddleOCR-VL-1.6-0.9B"),
		DocumentScanStructureEngine:            getEnv("DOCUMENT_SCAN_STRUCTURE_ENGINE", "paddleocr-vl"),
		DocumentScanSecondOpinionEngine:        getEnv("DOCUMENT_SCAN_SECOND_OPINION_ENGINE", "paddleocr-vl"),
		TrOCRModel:                             getEnv("TROCR_MODEL", "microsoft/trocr-large-handwritten"),
		DocumentScanLanguages:                  splitCSV(getEnv("DOCUMENT_SCAN_LANGUAGES", "eng")),
		DocumentScanMaxImages:                  getEnvInt("DOCUMENT_SCAN_MAX_IMAGES", 50),
		DocumentScanMaxPages:                   getEnvInt("DOCUMENT_SCAN_MAX_PAGES", 100),
		DocumentScanMaxImageBytes:              getEnvInt64("DOCUMENT_SCAN_MAX_IMAGE_BYTES", 25*1024*1024),
		DocumentScanModelTimeout:               time.Duration(getEnvInt("DOCUMENT_SCAN_MODEL_TIMEOUT_SECONDS", 2400)) * time.Second,
		DocumentScanMaxConcurrentJobs:          getEnvInt("DOCUMENT_SCAN_MAX_CONCURRENT_JOBS", 1),
		DocumentScanRateLimitPerSessionPerHour: getEnvInt("DOCUMENT_SCAN_RATE_LIMIT_PER_SESSION_PER_HOUR", 20),
		DocumentScanRateLimitPerIPPerHour:      getEnvInt("DOCUMENT_SCAN_RATE_LIMIT_PER_IP_PER_HOUR", 40),

		// Video summary (MM74).
		VideoSummary: loadVideoSummaryConfig(),

		// Medi (MM104).
		Assistant: loadAssistantConfig(),
		Burst:     loadBurstConfig(),
		Lab:       loadLabConfig(),
		Reviews:   loadReviewsConfig(),
		Admin:     loadAdminConfig(),
		Feedback:  loadFeedbackConfig(),
		Waitlist:  loadWaitlistConfig(),
		Connector: loadConnectorConfig(),

		// DR AI Chat Test Lab (see struct doc). The key is the one true secret
		// here — never log or echo it.
		OpenRouterAPIKey:  getEnv("OPENROUTER_API_KEY", ""),
		OpenRouterBaseURL: getEnv("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1"),
		// Gemini/Qwen/Grok additions are deliberately EXACT ids, not google//
		// qwen//xai/ prefixes — those providers publish unrelated models
		// (embeddings, image gen, code variants) that would pollute the
		// picker. Gemini `-preview` slugs drift over time: docs/dr-chatlab-
		// stats-feedback-verification.md has a catalog curl to confirm each
		// slug resolves; a slug missing from the live catalog is silently
		// absent from the picker. (Embedding models for the entity-resolution
		// pipeline are a separate future feature — different endpoint, not
		// this allowlist.)
		// NOTE: OpenRouter's xAI provider slug is HYPHENATED — x-ai, per
		// openrouter.ai/x-ai — an unhyphenated xai/… rule matches nothing.
		DRChatLabModelRules: splitCSVLower(getEnv("DR_CHATLAB_MODEL_RULES",
			"anthropic/,openai/,z-ai/glm-5.2,moonshotai/kimi-k2.6,"+
				"google/gemini-3.1-pro-preview,google/gemini-3-pro-preview,google/gemini-3.1-flash-lite,google/gemini-3.5-flash,qwen/qwen3.7-plus,"+
				"google/gemini-3-flash-preview,google/gemini-2.5-flash,google/gemini-2.0-flash-001,qwen/qwen3.6-plus,qwen/qwen3.6-flash,qwen/qwen3.7-max,qwen/qwen3-vl-235b-a22b-instruct,"+
				"x-ai/grok-4.5,x-ai/grok-4.3")),
		DRChatLabTitleModel:      getEnv("DR_CHATLAB_TITLE_MODEL", ""),
		DRChatLabMaxOutputTokens: getEnvInt("DR_CHATLAB_MAX_OUTPUT_TOKENS", 8192),
		DRChatLabAttributionURL:  getEnv("DR_CHATLAB_ATTRIBUTION_URL", "https://media-manipulator.com"),

		DRChatLabMemoryModel:       getEnv("DR_CHATLAB_MEMORY_MODEL", ""),
		DRChatLabMemoryMaxChars:    getEnvInt("DR_CHATLAB_MEMORY_MAX_CHARS", 8192),
		DRChatLabMemoryJobHour:     getEnvInt("DR_CHATLAB_MEMORY_JOB_HOUR", 4),
		DRChatLabMemoryJobTZ:       getEnv("DR_CHATLAB_MEMORY_JOB_TZ", "America/Denver"),
		DRChatLabToolMaxRounds:     getEnvInt("DR_CHATLAB_TOOL_MAX_ROUNDS", 5),
		DRChatLabAssetReadCapBytes: getEnvInt("DR_CHATLAB_ASSET_READ_CAP_BYTES", 49152),

		// DR Portal desktop app installer keys (see struct doc — literal spaces).
		DRDesktopMacArm64Key: getEnv("DR_DESKTOP_MAC_ARM64_KEY", "double-raven/desktop/mac/apple/Double Raven Portal-0.1.0-arm64.dmg"),
		DRDesktopMacIntelKey: getEnv("DR_DESKTOP_MAC_INTEL_KEY", "double-raven/desktop/mac/intel/Double Raven Portal-0.1.0.dmg"),
		DRDesktopWindowsKey:  getEnv("DR_DESKTOP_WINDOWS_KEY", "double-raven/desktop/windows/Double Raven Portal Setup 0.1.0.exe"),
	}
	applyProTierDefaults(cfg)
	applyVoicesConfig(cfg)
	applyStudioOutputConfig(cfg)
	applyRestoreConfig(cfg)
	return cfg
}

// applyProTierDefaults fills the Pro caps that default to the resolved Premium
// value (MM39, design PRO_TIER.md §2.3): only ops, AI ops and exports differ.
// Reading Premium after it is resolved keeps Pro >= Premium when an operator
// retunes only TIER_PREMIUM_*.
func applyProTierDefaults(c *Config) {
	c.TierProMaxFileBytes = getEnvInt64("TIER_PRO_MAX_FILE_BYTES", c.TierPremiumMaxFileBytes)
	c.TierProMaxVideoSeconds = getEnvInt("TIER_PRO_MAX_VIDEO_SECONDS", c.TierPremiumMaxVideoSeconds)
	c.TierProMaxOutputHeight = getEnvInt("TIER_PRO_MAX_OUTPUT_HEIGHT", c.TierPremiumMaxOutputHeight)
	c.TierProMaxLadderHeight = getEnvInt("TIER_PRO_MAX_LADDER_HEIGHT", c.TierPremiumMaxLadderHeight)
	c.TierProStudioProjects = getEnvIntDefault("TIER_PRO_STUDIO_PROJECTS", c.TierPremiumStudioProjects)
	c.TierProRetentionHours = getEnvInt("TIER_PRO_RETENTION_HOURS", c.TierPremiumRetentionHours)
	c.TierProStudioVersionAutoKeep = getEnvInt("TIER_PRO_STUDIO_VERSION_AUTO_KEEP", c.TierPremiumStudioVersionAutoKeep)

	// Motion (MM49): Pro's own row. The formats default lists only what Pro
	// adds; the registry unions it with Premium's set, so Pro can never lose a
	// Premium format. The duration cap follows Premium (0 = none) unless set.
	c.TierProVectorExportsPerDay = getEnvInt("TIER_PRO_VECTOR_EXPORTS_PER_DAY", 150)
	c.TierProVectorFormats = splitCSVLower(getEnv("TIER_PRO_VECTOR_FORMATS", "png_sequence,mp4,webm"))
	c.TierProVectorProjects = getEnvIntDefault("TIER_PRO_VECTOR_PROJECTS", -1)
	c.TierProVectorMaxDurationMs = getEnvIntDefault("TIER_PRO_VECTOR_MAX_DURATION_MS", c.TierPremiumVectorMaxDurationMs)
	c.TierProVectorVideoMaxHeight = getEnvIntDefault("TIER_PRO_VECTOR_VIDEO_MAX_HEIGHT", 2160)
	c.TierProVectorVideoMaxFps = getEnvIntDefault("TIER_PRO_VECTOR_VIDEO_MAX_FPS", 60)
	c.TierProVectorVideoMaxSeconds = getEnvIntDefault("TIER_PRO_VECTOR_VIDEO_MAX_SECONDS", 60)

	// Aperture (MM95): Pro's own row (unlimited projects, 120 MP, batch 25).
	c.TierProPhotoProjects = getEnvIntDefault("TIER_PRO_PHOTO_PROJECTS", -1)
	c.TierProPhotoMaxMegapixels = getEnvInt("TIER_PRO_PHOTO_MAX_MEGAPIXELS", 120)
	c.TierProPhotoBatch = getEnvIntDefault("TIER_PRO_PHOTO_BATCH", 25)
	// MM103: Pro saves unlimited presets (proposed; env-overridable).
	c.TierProPhotoPresets = getEnvIntDefault("TIER_PRO_PHOTO_PRESETS", -1)
	c.TierProPhotoContentLayers = getEnvIntDefault("TIER_PRO_PHOTO_CONTENT_LAYERS", 32)
}

// clampDuration bounds d to [lo, hi].
func clampDuration(d, lo, hi time.Duration) time.Duration {
	if d < lo {
		return lo
	}
	if d > hi {
		return hi
	}
	return d
}

// The two ways to make an AI upscale 8x (MM195, AI_UPSCALE_8X_METHOD).
const (
	// Upscale8xMethodX4X2 is 4x, then the model's own 2x pass. Only a model
	// with real 2x weights can do it; the others run Upscale8xMethodX4X4Half.
	Upscale8xMethodX4X2 = "x4x2"
	// Upscale8xMethodX4X4Half is 4x, 4x again, then halved with a Lanczos
	// filter.
	Upscale8xMethodX4X4Half = "x4x4half"
)

// normalizeUpscale8xMethod returns a known 8x method; anything else is x4x2,
// with a warning.
func normalizeUpscale8xMethod(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case Upscale8xMethodX4X2, Upscale8xMethodX4X4Half:
		return v
	}
	log.Printf("WARN: AI_UPSCALE_8X_METHOD=%q is not x4x2 or x4x4half; using x4x2", raw)
	return Upscale8xMethodX4X2
}

func getEnv(key, defaultValue string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return defaultValue
}

func getEnvInt(key string, defaultValue int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return defaultValue
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return defaultValue
	}
	return parsed
}

func getEnvIntDefault(key string, defaultValue int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return defaultValue
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return defaultValue
	}
	return parsed
}

func getEnvBool(key string, defaultValue bool) bool {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return defaultValue
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return defaultValue
	}
	return parsed
}

func getEnvInt64(key string, defaultValue int64) int64 {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return defaultValue
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed <= 0 {
		return defaultValue
	}
	return parsed
}

func getEnvFloat(key string, defaultValue float64) float64 {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return defaultValue
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || parsed <= 0 {
		return defaultValue
	}
	return parsed
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	out := make([]string, 0)
	for _, part := range strings.Split(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// splitCSVLower is splitCSV plus ASCII-lowercasing. Used for case-insensitive
// allowlists such as DR_ALLOWED_EMAILS so membership checks are a plain compare.
func splitCSVLower(raw string) []string {
	parts := splitCSV(raw)
	for i, p := range parts {
		parts[i] = strings.ToLower(p)
	}
	return parts
}

// NormalizePublicAPIBaseURL (also applied by handlers on a hand-built Config) trims whitespace and trailing slashes and strips a
// single trailing "/api" (the relative paths it prefixes already start with
// /api/), logging a WARN when it does. Empty falls back to the default.
func NormalizePublicAPIBaseURL(raw string) string {
	v := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.HasSuffix(v, "/api") {
		v = strings.TrimRight(strings.TrimSuffix(v, "/api"), "/")
		log.Printf("WARN: PUBLIC_API_BASE_URL ends with /api; stripped (download paths already start with /api/)")
	}
	if v == "" {
		return "https://api.media-manipulator.com"
	}
	return v
}

// applyStudioOutputConfig fills the Darkroom output rows (MM118). Decided
// ladder (Mitch 2026-11-05): anonymous MP4 H.264 + AAC and MP3/WAV; free adds
// H.265 (anonymous loses it); Premium adds MOV, MKV and Advanced; Pro equals
// Premium until MM119/MM120 extend it.
func applyStudioOutputConfig(c *Config) {
	c.TierAnonStudioFormats = splitCSVLower(getEnv("TIER_ANON_STUDIO_FORMATS", "mp4,h264,aac,mp3,wav,pcm_s16le"))
	c.TierFreeStudioFormats = splitCSVLower(getEnv("TIER_FREE_STUDIO_FORMATS", "hevc"))
	c.TierPremiumStudioFormats = splitCSVLower(getEnv("TIER_PREMIUM_STUDIO_FORMATS", "mov,mkv,webm,opus,vp9,vorbis,subs_embedded"))
	// MM120 (decided Q3): AV1, ProRes 422, FLAC and 24-bit PCM are Pro only.
	c.TierProStudioFormats = splitCSVLower(getEnv("TIER_PRO_STUDIO_FORMATS", "av1,prores,flac,pcm_s24le"))
	c.TierAnonStudioAdvanced = getEnvBool("TIER_ANON_STUDIO_ADVANCED", false)
	c.TierFreeStudioAdvanced = getEnvBool("TIER_FREE_STUDIO_ADVANCED", false)
	c.TierPremiumStudioAdvanced = getEnvBool("TIER_PREMIUM_STUDIO_ADVANCED", true)
	c.TierProStudioAdvanced = getEnvBool("TIER_PRO_STUDIO_ADVANCED", true)
	// MM122 (decided Q10): the per-word caption editor is Premium+; saved
	// caption looks Premium 10, Pro unlimited, none for anonymous or free.
	c.TierAnonCaptionWordEdit = getEnvBool("TIER_ANON_CAPTION_WORD_EDIT", false)
	c.TierFreeCaptionWordEdit = getEnvBool("TIER_FREE_CAPTION_WORD_EDIT", false)
	c.TierPremiumCaptionWordEdit = getEnvBool("TIER_PREMIUM_CAPTION_WORD_EDIT", true)
	c.TierProCaptionWordEdit = getEnvBool("TIER_PRO_CAPTION_WORD_EDIT", true)
	c.TierAnonCaptionLooks = getEnvIntDefault("TIER_ANON_CAPTION_LOOKS", 0)
	c.TierFreeCaptionLooks = getEnvIntDefault("TIER_FREE_CAPTION_LOOKS", 0)
	c.TierPremiumCaptionLooks = getEnvIntDefault("TIER_PREMIUM_CAPTION_LOOKS", 10)
	c.TierProCaptionLooks = getEnvIntDefault("TIER_PRO_CAPTION_LOOKS", -1)
	c.RateLimitCaptionLooksPerSessionPerHour = getEnvInt("RATE_LIMIT_CAPTION_LOOKS_PER_SESSION_PER_HOUR", 200)
	c.RateLimitCaptionLooksPerIPPerHour = getEnvInt("RATE_LIMIT_CAPTION_LOOKS_PER_IP_PER_HOUR", 400)
}
