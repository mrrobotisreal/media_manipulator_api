package main

import (
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/handlers"
)

// publicFeatures is the MM190 GET /api/features answer, read from the same
// handlers that decide whether /api/reviews/* and /api/feedback/* mount, so
// the endpoint can never say "on" for a route that is not there. main builds
// both handlers before setupRouter; nil (tests) reports off, as it mounts
// nothing. Stems6 (MM201) is the same cfg value /upload checks before it
// accepts a six-stem split, and Speakers (MM200) is TRANSCRIBE_SPEAKERS_ENABLED,
// the same cfg value /upload checks before it accepts speaker labels; nil cfg
// reports off for both. Voices (MM207) is the voices handler's own switch;
// nil (tests) reports off.
func publicFeatures(cfg *config.Config) handlers.Features {
	return handlers.Features{
		Reviews:  reviewHandler.Enabled(),
		Feedback: feedbackHandler.Enabled(),
		Stems6:   cfg != nil && cfg.Demucs6SEnabled,
		Speakers: cfg != nil && cfg.TranscribeSpeakersEnabled,
		// MM209: open to everyone only when the connector actually mounted.
		Connector: cfg != nil && cfg.Connector.Public && connectorServer != nil,
		// MM207: VOICES_ENABLED with a URL, read from the handler main mounts.
		Voices: voicesHandler.Enabled(),
	}
}
