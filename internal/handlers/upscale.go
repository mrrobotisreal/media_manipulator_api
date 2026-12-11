package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
)

// upscaleScaleOption is an AI upscale job's requested size: 4 when the field is
// absent or 0 (the converter's default), else the number sent. ok is false for
// anything that is not a whole number.
func upscaleScaleOption(options map[string]interface{}) (int, bool) {
	ai, _ := options["ai"].(map[string]interface{})
	switch v := ai["upscaleScale"].(type) {
	case nil:
		return 4, true
	case float64:
		if v != float64(int(v)) {
			return 0, false
		}
		if v == 0 {
			return 4, true
		}
		return int(v), true
	case int:
		if v == 0 {
			return 4, true
		}
		return v, true
	}
	return 0, false
}

// invalidUpscaleScale is the 400 message for an AI upscale whose upscaleScale
// is not 2, 4 or 8, or is 8 while AI_UPSCALE_8X_ENABLED is off (MM195); "" for
// every other job and for a size that can run. Like the stem count, it is
// checked before any allowance is spent or byte saved.
func invalidUpscaleScale(options map[string]interface{}, cfg *config.Config) string {
	if !isUpscaleJob(options) {
		return ""
	}
	scale, ok := upscaleScaleOption(options)
	switch {
	case !ok || (scale != 2 && scale != 4 && scale != 8):
		return "unsupported upscale size: use 2, 4 or 8"
	case scale == 8 && (cfg == nil || !cfg.AIUpscale8xEnabled):
		return services.Upscale8xOffMessage
	}
	return ""
}

// isUpscaleJob reports whether the options ask for an enabled AI upscale.
func isUpscaleJob(options map[string]interface{}) bool {
	op, enabled := aiOperation(&models.ConversionJob{Options: options})
	return enabled && op == services.AIImageOpUpscale
}

// refuseUpscaleOutput is the MM195 result limit on /upload: an AI upscale whose
// result would be over AI_UPSCALE_MAX_OUTPUT_PIXELS is refused with 422
// upscale_too_large before a job exists or a GPU is asked for, so the unit
// spent on the request is given back with the 4xx. The body names the image's
// size, the limit and the largest size that fits (0 when none does). It writes
// the response and reports whether it refused. A source whose size cannot be
// read is not evidence of an oversized result and goes on.
func refuseUpscaleOutput(c *gin.Context, cfg *config.Config, options map[string]interface{}, path string) bool {
	if cfg == nil || !isUpscaleJob(options) {
		return false
	}
	scale, ok := upscaleScaleOption(options)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), cfg.CommandTimeout)
	defer cancel()
	w, h, err := services.ImagePixelSize(ctx, path)
	if err != nil {
		return false
	}
	var tooLarge *services.UpscaleTooLargeError
	if !errors.As(services.CheckUpscaleOutput(w, h, scale, cfg.AIUpscaleMaxOutputPixels, cfg.AIUpscale8xEnabled), &tooLarge) {
		return false
	}
	c.JSON(http.StatusUnprocessableEntity, gin.H{
		"error":        tooLarge.Error(),
		"reason":       "upscale_too_large",
		"width":        tooLarge.Width,
		"height":       tooLarge.Height,
		"scale":        tooLarge.Scale,
		"maxPixels":    tooLarge.MaxPixels,
		"largestScale": tooLarge.LargestScale,
	})
	return true
}
