package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
	"github.com/mrrobotisreal/media_manipulator_api/internal/validation"
)

// maxUploadBytes is the byte cap to apply to one caller's request body.
//
// Two ceilings apply and the tighter one wins: MAX_FILE_SIZE_BYTES is the
// deployment's absolute ceiling — what the disk, the memory budget and the
// command timeouts can actually survive — and the caller's tier allowance is
// the product limit sold on the pricing page. Premium cannot exceed the
// deployment ceiling, and no tier can raise it.
//
// When no tier has been resolved (the tier system is off, or the route is not
// under /api) this returns the configured ceiling unchanged, which is exactly
// the pre-tier behaviour.
func maxUploadBytes(c *gin.Context, cfg *config.Config) int64 {
	if cfg == nil {
		return 0
	}
	ceiling := cfg.MaxFileSize
	res, ok := middleware.ResolveTier(c)
	if !ok || res.Limits.MaxFileBytes <= 0 {
		return ceiling
	}
	if ceiling <= 0 || res.Limits.MaxFileBytes < ceiling {
		return res.Limits.MaxFileBytes
	}
	return ceiling
}

// tierValidationLimits is the caller's tier allowance in the shape the
// validation package wants, or nil when no tier has been resolved. nil means
// "deployment ceiling only", which is how the service behaved before tiers.
func tierValidationLimits(c *gin.Context) *validation.Limits {
	res, ok := middleware.ResolveTier(c)
	if !ok {
		return nil
	}
	return &validation.Limits{MaxVideoSeconds: res.Limits.MaxVideoSeconds}
}

// videoUploadBytes is the byte cap for a presigned video upload
// (/api/video-upload/*): the tighter of the deployment's
// MAX_VIDEO_UPLOAD_SIZE_BYTES and the caller's plan cap. The same tighter-wins
// rule maxUploadBytes gives the multipart route (MM185: the presigned route used
// to apply only the deployment ceiling, so a plan's file-size cap could be
// passed by uploading through it).
func videoUploadBytes(c *gin.Context, cfg *config.Config) int64 {
	if cfg == nil {
		return 0
	}
	ceiling := cfg.MaxVideoUpload
	res, ok := middleware.ResolveTier(c)
	if !ok || res.Limits.MaxFileBytes <= 0 {
		return ceiling
	}
	if ceiling <= 0 || res.Limits.MaxFileBytes < ceiling {
		return res.Limits.MaxFileBytes
	}
	return ceiling
}

// videoTooLargeBody is the 413 body for a video over its byte cap. The plan
// message names the plan only when the plan's cap is the one that bit.
func videoTooLargeBody(c *gin.Context, cfg *config.Config, limit int64) gin.H {
	if res, ok := middleware.ResolveTier(c); ok && res.Limits.MaxFileBytes > 0 && res.Limits.MaxFileBytes == limit && (cfg == nil || limit < cfg.MaxVideoUpload) {
		return gin.H{"error": "Video is larger than your plan allows", "reason": "plan_file_size", "limitBytes": limit}
	}
	return gin.H{"error": "Video exceeds maximum upload size", "reason": "file_size", "limitBytes": limit}
}

// probeUpload runs ffprobe once over a stored audio or video upload. nil for
// any other file, and when the probe fails or cannot be read: a failed probe
// is not evidence of an oversized file and must not block a conversion.
func probeUpload(ctx context.Context, cfg *config.Config, fileType models.FileType, path string) *validation.ProbeReport {
	if cfg == nil || (fileType != models.FileTypeVideo && fileType != models.FileTypeAudio) {
		return nil
	}
	report, err := validation.Probe(ctx, "ffprobe", path, cfg.CommandTimeout)
	if err != nil {
		return nil
	}
	return report
}

// overLimit checks a probe report against the duration and resolution caps
// (plan and deployment, tighter wins). nil report = nothing to check. A
// failed probe is not evidence of an oversized file and must not block a
// conversion (probeUpload returns nil then).
func overLimit(c *gin.Context, cfg *config.Config, report *validation.ProbeReport) *validation.Rejection {
	if report == nil {
		return nil
	}
	var rejection *validation.Rejection
	if errors.As(validation.ValidateVideo(cfg, tierValidationLimits(c), report), &rejection) {
		return rejection
	}
	return nil
}

// refuseTarget is the MM185 early refusal for a compress-to-a-target-size
// job, answered before any encoding: the options must suit a target (JPG or
// WebP images; MP4, MOV, MKV or WebM with H.264, H.265 or VP9 video; no fixed
// quality number or bitrate beside it), and a video's target must be large
// enough for its length. The too-small answer carries the smallest size that
// would work so the page can say "the smallest possible is about N MB".
// Writes the response and returns its message when it refused ("" = go on).
func refuseTarget(c *gin.Context, fileType models.FileType, options map[string]interface{}, report *validation.ProbeReport) string {
	if _, ok := services.TargetSizeOf(options); !ok {
		return ""
	}
	var err error
	switch fileType {
	case models.FileTypeVideo:
		err = services.PrecheckVideoTarget(options, report)
	case models.FileTypeImage:
		err = services.PrecheckImageTarget(options)
	default:
		err = errors.New("a target size works with videos and images only")
	}
	if err == nil {
		return ""
	}
	var small *services.TargetTooSmallError
	if errors.As(err, &small) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":        small.Error(),
			"reason":       "target_too_small",
			"minimumBytes": small.MinimumBytes,
			"targetBytes":  small.TargetBytes,
		})
		return small.Error()
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "reason": "target_invalid"})
	return err.Error()
}

// gpuPriorityFor is the scheduler priority this caller's jobs run at. Premium
// buys a place at the front of the GPU queue; everyone else shares one queue.
func gpuPriorityFor(c *gin.Context) int {
	if res, ok := middleware.ResolveTier(c); ok && res.Limits.PriorityGPU {
		return services.GPUPriorityPremium
	}
	return services.GPUPriorityStandard
}

// ladderAccessFor is the transcode-ladder slice this caller may select from.
// Unresolved tier or missing registry both degrade to the anonymous ladder —
// the same rungs every caller got before tiers existed.
func ladderAccessFor(c *gin.Context, registry *tiers.Registry) services.LadderAccess {
	res, ok := middleware.ResolveTier(c)
	if !ok || registry == nil {
		return services.AnonymousLadderAccess()
	}
	return services.LadderAccessFor(res.Tier, registry)
}

// outputHeightRefusal is the single handler-side entry to the output-height
// rule (tiers.EnforceOutputHeight). It returns nil when the caller may render
// requestedHeight, or when no tier has been resolved (tier system off, or a
// route outside /api): the same "no tier-derived limit" fallback as every other
// helper here.
func outputHeightRefusal(c *gin.Context, requestedHeight int) *tiers.Refusal {
	res, ok := middleware.ResolveTier(c)
	if !ok {
		return nil
	}
	return tiers.EnforceOutputHeight(res.Tier, res.Limits, requestedHeight)
}

// refuseOutputHeight writes the 403 output_height_limited body and reports
// whether it did. Callers return immediately when it is true.
func refuseOutputHeight(c *gin.Context, requestedHeight int) bool {
	refusal := outputHeightRefusal(c, requestedHeight)
	if refusal == nil {
		return false
	}
	c.AbortWithStatusJSON(http.StatusForbidden, refusal)
	return true
}

// requestedOutputHeight derives the rendered height a conversion request asks
// for, from its raw options map (JSON numbers arrive as float64), BEFORE any
// work starts. Rules, documented once here:
//
//   - An explicit height wins (video/image `height`, waveform `waveform.height`,
//     AI frame interpolation `ai.frameInterpolation.maxHeight`); the max of the
//     explicit values present is used.
//   - A width-only request has no knowable height before probing (a portrait
//     photo and a 16:9 video differ), so it is NOT enforced: guessing an aspect
//     ratio would wrongly refuse e.g. a Premium 3840-wide portrait image.
//     Video width is independently capped at 4096 by validateVideoOptions, so a
//     width-only video can exceed the Premium cap by at most 2304-2160 lines.
//   - Nothing requested (source passthrough) yields 0 and is never refused.
func requestedOutputHeight(options map[string]interface{}) int {
	if options == nil {
		return 0
	}
	best := 0
	consider := func(h int) {
		if h > best {
			best = h
		}
	}
	consider(optionInt(options, "height"))
	if nested, ok := options["waveform"].(map[string]interface{}); ok {
		consider(optionInt(nested, "height"))
	}
	if ai, ok := options["ai"].(map[string]interface{}); ok {
		if fi, ok := ai["frameInterpolation"].(map[string]interface{}); ok {
			consider(optionInt(fi, "maxHeight"))
		}
	}
	return best
}

func optionInt(options map[string]interface{}, key string) int {
	switch v := options[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

// ExportHeightGate is the pre-quota half of the Studio export height rule. The
// quota dispatcher runs it BEFORE RequireQuota, so a refused export never
// spends the export allowance. lookup returns the persisted project height for
// the request (ok=false when it cannot be determined, in which case the gate
// stays out of the way and ExportProject itself decides).
func ExportHeightGate(lookup func(c *gin.Context) (int, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		if height, ok := lookup(c); ok {
			refuseOutputHeight(c, height)
		}
	}
}
