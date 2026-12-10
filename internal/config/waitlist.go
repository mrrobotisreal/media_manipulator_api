package config

// WaitlistConfig is the app waitlist configuration (MM180). There is no
// switch: POST /api/waitlist mounts always (the legal text ships with the UI
// form in the same deploy). The two limits are the `waitlist` limiter bucket
// per hour, like the contact form's.
type WaitlistConfig struct {
	// PerSessionPerHour / PerIPPerHour bound POST /api/waitlist
	// (WAITLIST_PER_SESSION_PER_HOUR 3, WAITLIST_PER_IP_PER_HOUR 10).
	PerSessionPerHour int
	PerIPPerHour      int
}

func loadWaitlistConfig() WaitlistConfig {
	return WaitlistConfig{
		PerSessionPerHour: getEnvInt("WAITLIST_PER_SESSION_PER_HOUR", 3),
		PerIPPerHour:      getEnvInt("WAITLIST_PER_IP_PER_HOUR", 10),
	}
}
