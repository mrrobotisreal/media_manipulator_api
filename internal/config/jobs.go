package config

import (
	"log"
	"strconv"
	"strings"
)

// loadJobsNormalSeconds reads JOBS_NORMAL_SECONDS (AA09): optional per-family
// overrides of the normal job duration table in internal/services
// (job_family.go), as `family=seconds,family=seconds`. Unset means the code
// defaults apply. Malformed pairs are skipped with a WARN; whether a family
// exists is checked where the table lives (services.NormalJobDurations).
func loadJobsNormalSeconds() map[string]int {
	return ParseJobsNormalSeconds(getEnv("JOBS_NORMAL_SECONDS", ""))
}

// ParseJobsNormalSeconds parses `family=seconds,...`. Keys are lowercased;
// a pair without `=`, with an empty family, or with a non-positive or
// non-integer value is skipped with a WARN. Empty input returns nil.
func ParseJobsNormalSeconds(raw string) map[string]int {
	var out map[string]int
	for _, part := range splitCSV(raw) {
		key, val, ok := strings.Cut(part, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		secs, err := strconv.Atoi(strings.TrimSpace(val))
		if !ok || key == "" || err != nil || secs <= 0 {
			log.Printf("WARN: JOBS_NORMAL_SECONDS: ignoring %q (want family=seconds, seconds > 0)", part)
			continue
		}
		if out == nil {
			out = map[string]int{}
		}
		out[key] = secs
	}
	return out
}
