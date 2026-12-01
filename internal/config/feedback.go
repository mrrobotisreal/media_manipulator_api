package config

// FeedbackConfig is the tool feedback configuration (MM164,
// docs/design/TOOL_FEEDBACK.md §5, ADR-0023). With FEEDBACK_ENABLED unset (the
// default) no /api/feedback route and no /api/admin/feedback route mounts, so
// the UI hides every surface on 404. It stays off until the legal copy ships
// (MM154).
type FeedbackConfig struct {
	Enabled bool
	// PutPerUserPerHour / PutPerIPPerHour bound PUT /api/feedback/jobs/:jobId
	// (FEEDBACK_PUT_PER_USER_PER_HOUR 60, per signed-in user or guest session;
	// FEEDBACK_PUT_PER_IP_PER_HOUR 120).
	PutPerUserPerHour int
	PutPerIPPerHour   int
	// GeneralPerUserPerHour / GeneralPerIPPerHour bound POST
	// /api/feedback/general (FEEDBACK_GENERAL_PER_USER_PER_HOUR 5,
	// FEEDBACK_GENERAL_PER_IP_PER_HOUR 10).
	GeneralPerUserPerHour int
	GeneralPerIPPerHour   int
}

func loadFeedbackConfig() FeedbackConfig {
	return FeedbackConfig{
		Enabled:               getEnvBool("FEEDBACK_ENABLED", false),
		PutPerUserPerHour:     getEnvInt("FEEDBACK_PUT_PER_USER_PER_HOUR", 60),
		PutPerIPPerHour:       getEnvInt("FEEDBACK_PUT_PER_IP_PER_HOUR", 120),
		GeneralPerUserPerHour: getEnvInt("FEEDBACK_GENERAL_PER_USER_PER_HOUR", 5),
		GeneralPerIPPerHour:   getEnvInt("FEEDBACK_GENERAL_PER_IP_PER_HOUR", 10),
	}
}
