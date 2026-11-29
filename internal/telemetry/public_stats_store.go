package telemetry

import "context"

// publicJobsCompletedSQL is the MM145 public jobs counter, in one round trip.
//
// mm_conversion_jobs already carries every server-run job (conversions,
// studio_export, photo_export, voice_tts, captions...), so studio_exports is
// deliberately NOT added: its renders are jobs with tool='studio_export' and
// would be counted twice. vector_exports (Motion) is browser-built but
// server-counted and never becomes a job, so it is added. Operator rows are
// included (real work). The status filter rides mm_conversion_jobs_status_idx.
const publicJobsCompletedSQL = `SELECT
	(SELECT count(*) FROM mm_conversion_jobs WHERE status = 'completed')
	+ (SELECT count(*) FROM vector_exports)`

// PublicJobsCompleted returns the all-time completed-work count shown on the
// public site (GET /api/stats/public). ErrNoStore when the DB is disabled.
func (s *Store) PublicJobsCompleted(ctx context.Context) (int64, error) {
	if !s.Enabled() {
		return 0, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var n int64
	if err := s.Pool.QueryRow(ctx, publicJobsCompletedSQL).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}
