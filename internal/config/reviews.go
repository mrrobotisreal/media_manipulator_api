package config

import "strings"

// ReviewsConfig is the reviews configuration (MM149, docs/design/REVIEWS.md
// §3.1 and §6, ADR-0022). With REVIEWS_ENABLED unset (the default) no
// /api/reviews route mounts, so the UI hides every surface on 404. The
// /api/admin group is independent: it mounts whenever API_ADMIN_EMAILS is set.
type ReviewsConfig struct {
	// Enabled is REVIEWS_ENABLED. It stays off until the legal copy ships (MM154).
	Enabled bool
	// MinAccountAgeHours, MinCompletedJobs, MinDistinctDays, FailCooldownMin and
	// PromptLifetimeMax are the qualification thresholds (design §3.1, confirmed
	// by Mitch 2026-11-29). Zero is allowed and turns a rule off.
	MinAccountAgeHours int
	MinCompletedJobs   int
	MinDistinctDays    int
	FailCooldownMin    int
	PromptLifetimeMax  int
	// MarqueeMin is REVIEWS_MARQUEE_MIN, echoed by GET /api/admin/reviews/summary
	// so the admin page can say "k to go". The UI owns the real threshold.
	MarqueeMin int
	// MeWritesPerUserPerHour bounds PUT/DELETE /api/reviews/me
	// (REVIEWS_ME_PER_USER_PER_HOUR, design §6: 10/h per user);
	// PromptEventsPerUserPerHour bounds POST /api/reviews/prompt-events
	// (REVIEWS_PROMPT_EVENTS_PER_USER_PER_HOUR: 30/h per user).
	MeWritesPerUserPerHour     int
	PromptEventsPerUserPerHour int
}

// AdminConfig is the first product-data admin surface (MM149, design §6 D4).
type AdminConfig struct {
	// Emails is API_ADMIN_EMAILS, lowercased. Empty means /api/admin does not
	// mount at all. A caller passes only with a verified Firebase email on it.
	Emails []string
	// RequestsPerUserPerHour is the /api/admin group's own rate bucket
	// (API_ADMIN_PER_USER_PER_HOUR). Operators are exempt like every bucket.
	RequestsPerUserPerHour int
	// FirebaseProjectID is API_ADMIN_FIREBASE_PROJECT_ID (MM149 follow-up): the
	// dedicated admin Firebase project the admin panel signs in to. Set, the
	// group verifies the Bearer token itself against this project and does not
	// require email_verified (that project has no public sign-up). Unset (or
	// equal to FIREBASE_PROJECT_ID), the group uses the site principal and
	// requires a verified email. A project id is not a secret.
	FirebaseProjectID string
}

func nonNegativeEnvInt(key string, def int) int {
	if v := getEnvIntDefault(key, def); v >= 0 {
		return v
	}
	return def
}

func loadReviewsConfig() ReviewsConfig {
	return ReviewsConfig{
		Enabled:            getEnvBool("REVIEWS_ENABLED", false),
		MinAccountAgeHours: nonNegativeEnvInt("REVIEW_MIN_ACCOUNT_AGE_HOURS", 48),
		MinCompletedJobs:   nonNegativeEnvInt("REVIEW_MIN_COMPLETED_JOBS", 3),
		MinDistinctDays:    nonNegativeEnvInt("REVIEW_MIN_DISTINCT_DAYS", 2),
		FailCooldownMin:    nonNegativeEnvInt("REVIEW_FAIL_COOLDOWN_MIN", 60),
		PromptLifetimeMax:  nonNegativeEnvInt("REVIEW_PROMPT_LIFETIME_MAX", 3),
		MarqueeMin:         nonNegativeEnvInt("REVIEWS_MARQUEE_MIN", 8),

		MeWritesPerUserPerHour:     getEnvInt("REVIEWS_ME_PER_USER_PER_HOUR", 10),
		PromptEventsPerUserPerHour: getEnvInt("REVIEWS_PROMPT_EVENTS_PER_USER_PER_HOUR", 30),
	}
}

func loadAdminConfig() AdminConfig {
	return AdminConfig{
		Emails:                 splitCSVLower(getEnv("API_ADMIN_EMAILS", "")),
		RequestsPerUserPerHour: getEnvInt("API_ADMIN_PER_USER_PER_HOUR", 1200),
		FirebaseProjectID:      strings.TrimSpace(getEnv("API_ADMIN_FIREBASE_PROJECT_ID", "")),
	}
}
