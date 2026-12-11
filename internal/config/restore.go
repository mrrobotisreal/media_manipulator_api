package config

import "math"

// AI video restoration per plan and the long-video mode (MM236).
//
// The defaults are the numbers Mitch confirmed on 2026-12-11: anonymous keeps
// RESTORE_MAX_CLIP_SECONDS (15) for a comparison, every account gets
// restoreAccountClipSeconds (30, never below the anonymous clip), Premium and
// Pro get the long mode (5 and 10 minutes), one AI job covers
// RESTORE_MAX_CLIP_SECONDS of clip (so every clip the old limit allowed still
// costs one), a part is RESTORE_MAX_FRAMES frames (so every clip the old limit
// allowed is one part and runs exactly as before), and a job refuses to start
// below 40 GB free. Every number is an env override.

// Confirmed defaults (MM236, Mitch 2026-12-11).
const (
	restoreAccountClipSeconds = 30
	restorePremiumLongSeconds = 300
	restoreProLongSeconds     = 600
	restoreMinFreeDiskGB      = 40
)

// RestoreTierRow is one public plan's restoration allowance.
type RestoreTierRow struct {
	// ClipSeconds is the longest comparison clip (Compare mode, up to six
	// models), env TIER_<T>_RESTORE_CLIP_SECONDS.
	ClipSeconds int
	// LongSeconds is the longest long-video run (one model on a long stretch),
	// env TIER_<T>_RESTORE_LONG_SECONDS; 0 = not in the plan. Anonymous is
	// always 0: a run of that length needs an account to hold its charge.
	LongSeconds int
}

// RestoreTierConfig is the four public plans' rows.
type RestoreTierConfig struct {
	Anon, Free, Premium, Pro RestoreTierRow
}

func loadRestoreTierRow(prefix string, def RestoreTierRow) RestoreTierRow {
	return RestoreTierRow{
		ClipSeconds: getEnvInt(prefix+"_RESTORE_CLIP_SECONDS", def.ClipSeconds),
		LongSeconds: getEnvIntDefault(prefix+"_RESTORE_LONG_SECONDS", def.LongSeconds),
	}
}

// applyRestoreConfig fills the MM236 block. Called from Load after the main
// literal, so it can default to RESTORE_MAX_CLIP_SECONDS / RESTORE_MAX_FRAMES.
func applyRestoreConfig(c *Config) {
	base := int(math.Round(c.RestoreMaxClipSeconds))
	if base < 1 {
		base = 1
	}
	account := restoreAccountClipSeconds
	if account < base {
		account = base
	}
	c.RestoreTiers = RestoreTierConfig{
		Anon:    loadRestoreTierRow("TIER_ANON", RestoreTierRow{ClipSeconds: base}),
		Free:    loadRestoreTierRow("TIER_FREE", RestoreTierRow{ClipSeconds: account}),
		Premium: loadRestoreTierRow("TIER_PREMIUM", RestoreTierRow{ClipSeconds: account, LongSeconds: restorePremiumLongSeconds}),
		Pro:     loadRestoreTierRow("TIER_PRO", RestoreTierRow{ClipSeconds: account, LongSeconds: restoreProLongSeconds}),
	}
	c.RestoreTiers.Anon.LongSeconds = 0
	for _, row := range []*RestoreTierRow{&c.RestoreTiers.Anon, &c.RestoreTiers.Free, &c.RestoreTiers.Premium, &c.RestoreTiers.Pro} {
		if row.LongSeconds < 0 {
			row.LongSeconds = 0
		}
	}
	c.RestoreOperatorLongSeconds = getEnvIntDefault("RESTORE_OPERATOR_LONG_SECONDS", 0)
	c.RestoreAIJobSeconds = getEnvFloat("RESTORE_AI_JOB_SECONDS", c.RestoreMaxClipSeconds)
	c.RestoreChunkFrames = getEnvInt("RESTORE_CHUNK_FRAMES", c.RestoreMaxFrames)
	c.RestoreLongMaxConcurrentJobs = getEnvInt("RESTORE_LONG_MAX_CONCURRENT_JOBS", 1)
	c.RestoreLongModels = splitCSVLower(getEnv("RESTORE_LONG_MODELS", "realesrgan,basicvsrpp"))
	c.RestoreLongMaxSourceWidth = getEnvInt("RESTORE_LONG_MAX_SOURCE_WIDTH", 1280)
	c.RestoreLongMaxSourceHeight = getEnvInt("RESTORE_LONG_MAX_SOURCE_HEIGHT", 720)
	c.RestoreMinFreeDiskGB = getEnvIntDefault("RESTORE_MIN_FREE_DISK_GB", restoreMinFreeDiskGB)
}

// RestoreFramesPerSecondBasis is the frame rate the frame cap assumes:
// RESTORE_MAX_FRAMES over RESTORE_MAX_CLIP_SECONDS (30 by default). A plan's
// frame cap is its length limit times this, so a 60 fps source gets half the
// seconds, as it always has.
func (c *Config) RestoreFramesPerSecondBasis() float64 {
	if c == nil || c.RestoreMaxClipSeconds <= 0 || c.RestoreMaxFrames <= 0 {
		return 30
	}
	return float64(c.RestoreMaxFrames) / c.RestoreMaxClipSeconds
}

// RestoreFrameCap is the frame cap of a run whose length limit is seconds.
func (c *Config) RestoreFrameCap(seconds float64) int {
	if seconds <= 0 {
		return 0
	}
	return int(math.Round(seconds * c.RestoreFramesPerSecondBasis()))
}

// RestoreLongOffered reports whether any public plan includes the long mode.
func (c *Config) RestoreLongOffered() bool {
	if c == nil {
		return false
	}
	t := c.RestoreTiers
	return t.Free.LongSeconds > 0 || t.Premium.LongSeconds > 0 || t.Pro.LongSeconds > 0
}

// RestoreLongModelAllowed reports whether id may run in long mode.
func (c *Config) RestoreLongModelAllowed(id string) bool {
	if c == nil {
		return false
	}
	for _, m := range c.RestoreLongModels {
		if m == id {
			return true
		}
	}
	return false
}
