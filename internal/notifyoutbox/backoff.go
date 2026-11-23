package notifyoutbox

import "time"

// backoffSchedule is the wait before the next delivery attempt after the
// n-th failure (API_OUTBOX §2): 10 s, 30 s, 2 min, 10 min, then hourly for
// ever. A row is never dropped.
var backoffSchedule = []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute}

// Backoff returns the delay after the attempts-th failed attempt (1-based;
// values below 1 read as 1).
func Backoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts <= len(backoffSchedule) {
		return backoffSchedule[attempts-1]
	}
	return time.Hour
}
