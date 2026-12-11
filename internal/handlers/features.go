package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// Public feature switches (MM190). GET /api/features is public, always mounted
// and always 200: {"reviews": <bool>, "feedback": <bool>, "stems6": <bool>},
// cached for five
// minutes. It replaces the UI's old "is feedback on?" probe, which asked for a
// job that cannot exist (GET /api/feedback/jobs/feedback-probe) and read the
// 404, so every tab showed one failed request in its console and in any audit.
//
// It reports only switches that already change what any visitor sees: whether
// /api/reviews/* (REVIEWS_ENABLED) and /api/feedback/* (FEEDBACK_ENABLED) are
// mounted, (MM201) whether a six-stem split is accepted
// (AI_DEMUCS_6S_ENABLED), so the vocal remover shows "6" only when /upload
// would run it, (MM200, "speakers") whether transcription accepts speaker
// labels (TRANSCRIBE_SPEAKERS_ENABLED), so the option shows only when /upload
// would run it, (MM209) whether the AI app connector is open to everyone,
// (MM207) whether the AI voice tools are switched on (VOICES_ENABLED), and
// (MM195) whether the AI upscaler offers 8x (AI_UPSCALE_8X_ENABLED), how each
// model makes it, and the upscale result limit (AI_UPSCALE_MAX_OUTPUT_PIXELS),
// so the form shows 8x only when /upload would run it and disables a size the
// chosen image is too large for.
// No auth, no session, no personal data: the same answer for everyone, never
// quota-charged and outside every route bucket (the global per-IP guard still
// applies).

const featuresCacheControl = "public, max-age=300"

// Features is the exact JSON the UI reads. A new switch is a new field; a
// client ignores the ones it does not know.
type Features struct {
	Reviews  bool `json:"reviews"`
	Feedback bool `json:"feedback"`
	// Stems6 is AI_DEMUCS_6S_ENABLED (MM201): split_stems accepts stems: 6.
	Stems6 bool `json:"stems6"`
	// Speakers is TRANSCRIBE_SPEAKERS_ENABLED (MM200): transcription accepts
	// speakers: true.
	Speakers bool `json:"speakers"`
	// Connector is MCP_ENABLED and MCP_PUBLIC (MM209): any signed-in account
	// can connect an AI app, so the pricing page shows its daily row and
	// Darkroom its "Connect an AI app" panel. False while operators only.
	Connector bool `json:"connector"`
	// Voices is VOICES_ENABLED with a VOICES_URL (MM207), the same switch the
	// voices handler checks before it calls mm-voices: the voice cloning,
	// designer and converter tools can run. It is the configuration, not the
	// service's live health (capabilities reports that per caller), so the
	// /voices page can lead with the tools only while they are switched on.
	Voices bool `json:"voices"`
	// Upscale8x is AI_UPSCALE_8X_ENABLED (MM195): the AI upscaler accepts
	// upscaleScale 8, so the form offers 8x.
	Upscale8x bool `json:"upscale8x"`
	// Upscale8xMethod is how each model makes 8x while Upscale8x is on, model
	// name -> "x4x2" | "x4x4half" (AI_UPSCALE_8X_METHOD; x4x2 only for a model
	// with real 2x weights), so the form can say which. Empty (omitted) while
	// 8x is off.
	Upscale8xMethod map[string]string `json:"upscale8xMethod,omitempty"`
	// UpscaleMaxOutputPixels is AI_UPSCALE_MAX_OUTPUT_PIXELS (MM195), the
	// largest upscale result in pixels, so the form can disable a size the
	// chosen image is too large for before it is sent.
	UpscaleMaxOutputPixels int64 `json:"upscaleMaxOutputPixels"`
	// Upscale2xMethod is how each model makes 2x (MM235), model name ->
	// "native" (its own 2x weights: realesr-animevideov3) | "x4half" (4x, then
	// halved with Lanczos-3: the models with only 4x weights). Always reported:
	// 2x is always on. For clients that want to say how 2x is made; the web
	// form does not, because the result looks like 4x resized either way.
	Upscale2xMethod map[string]string `json:"upscale2xMethod,omitempty"`
}

// FeaturesHandler serves GET /api/features. The switches are read once, at
// startup, like the routes they describe.
type FeaturesHandler struct {
	features Features
}

// NewFeaturesHandler builds the handler for one fixed answer.
func NewFeaturesHandler(f Features) *FeaturesHandler { return &FeaturesHandler{features: f} }

// Register mounts the route on r.
func (h *FeaturesHandler) Register(r gin.IRoutes) { r.GET("/features", h.Get) }

// Get answers 200 with the switches.
func (h *FeaturesHandler) Get(c *gin.Context) {
	c.Header("Cache-Control", featuresCacheControl)
	c.JSON(http.StatusOK, h.features)
}
