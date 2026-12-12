package telemetry

import (
	"context"
	"strings"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// MM237: the allowance a running job's request spent, held in Postgres so an
// API restart cannot lose it. Before MM237 the only record of "this job owes
// these units back if it fails" was the *middleware.QuotaCharge in the job
// manager's memory, so a job cut off by a restart (a deploy in the middle of an
// MM236 long restoration: up to 40 AI jobs) kept every unit and delivered
// nothing. Migration 20261211001_add_quota_holds.
//
// A hold row is removed exactly once, and only these three statements remove
// it: ReleaseQuotaHolds (the job completed: nothing comes back),
// RefundQuotaHolds (the job failed, its request was refused, or a restart cut
// it off: the units come back in the same statement). Two refunds of the same
// job can race; Postgres lets exactly one DELETE see the row, so the other
// gives back nothing.

// QuotaHold is the units of one metric, for one subject on one UTC day, that a
// job's request spent.
type QuotaHold struct {
	SubjectKind models.UsageSubjectKind
	SubjectKey  string
	Metric      string
	Day         time.Time
	Units       int
}

const (
	quotaHoldsTableExistsSQL = `SELECT to_regclass('public.mm_quota_holds') IS NOT NULL`

	// holdQuotaSQL replaces the job's row for that (subject, metric, day): a job
	// takes its charge once, and a repeat describes the same units.
	holdQuotaSQL = `
INSERT INTO mm_quota_holds (job_id, subject_kind, subject_key, metric, day, units)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (job_id, subject_kind, subject_key, metric, day) DO UPDATE SET units = EXCLUDED.units`

	// refundQuotaHoldsSQL deletes the job's holds and gives their units back to
	// the day each was charged on, in one statement. The sum comes from the
	// DELETE, so it is what this call removed (0 when another call got there
	// first). The counter floors at zero like DecrementUsage, and a missing
	// counter row is nothing to give back.
	refundQuotaHoldsSQL = `
WITH h AS (
	DELETE FROM mm_quota_holds WHERE job_id = $1
	RETURNING subject_kind, subject_key, metric, day, units
), u AS (
	UPDATE mm_usage_counters c
	SET count = GREATEST(c.count - h.units, 0), updated_at = now()
	FROM h
	WHERE c.subject_kind = h.subject_kind AND c.subject_key = h.subject_key
	  AND c.metric = h.metric AND c.day = h.day
	RETURNING 1
)
SELECT coalesce(sum(units), 0)::int FROM h`

	releaseQuotaHoldsSQL = `DELETE FROM mm_quota_holds WHERE job_id = $1`

	// quotaHoldJobsSQL lists the jobs that still hold units. At boot every one
	// of them belongs to the previous process (the API runs one process).
	quotaHoldJobsSQL = `SELECT DISTINCT job_id FROM mm_quota_holds LIMIT 10000`

	// failInterruptedJobsSQL ends every job row the previous process left
	// unfinished. Run at boot, before the HTTP server accepts a request, so no
	// row of this process exists yet; created_at < now() says so in the SQL.
	// A row whose job still holds units gets $1 (the sweep refunds it next, so
	// the message may say so); any other row gets $2, which promises nothing
	// (a job from before MM237, or one whose hold could not be written).
	failInterruptedJobsSQL = `
UPDATE mm_conversion_jobs j
SET status = 'failed',
    error_message = CASE WHEN EXISTS (SELECT 1 FROM mm_quota_holds h WHERE h.job_id = j.job_id::text)
                         THEN $1 ELSE $2 END,
    completed_at = COALESCE(completed_at, now()), updated_at = now()
WHERE status IN ('pending', 'queued', 'processing') AND created_at < now()
RETURNING job_id::text`
)

// QuotaHoldsReady reports whether migration 20261211001 has run. Until it has,
// the job manager keeps the pre-MM237 in-memory refund only.
func (s *Store) QuotaHoldsReady(ctx context.Context) bool {
	if !s.Enabled() {
		return false
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var ok bool
	if err := s.Pool.QueryRow(ctx, quotaHoldsTableExistsSQL).Scan(&ok); err != nil {
		return false
	}
	return ok
}

// HoldQuota records the units a job's request spent. All rows or none.
func (s *Store) HoldQuota(ctx context.Context, jobID string, holds []QuotaHold) error {
	if !s.Enabled() {
		return ErrNoStore
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" || len(holds) == 0 {
		return nil
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, h := range holds {
		if h.Units <= 0 {
			continue
		}
		if _, err := tx.Exec(ctx, holdQuotaSQL, jobID, string(h.SubjectKind), h.SubjectKey, h.Metric,
			h.Day.UTC().Format("2006-01-02"), h.Units); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// RefundQuotaHolds gives every unit the job still holds back, once, and
// returns how many units this call gave back.
func (s *Store) RefundQuotaHolds(ctx context.Context, jobID string) (int, error) {
	if !s.Enabled() {
		return 0, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var n int
	err := s.Pool.QueryRow(ctx, refundQuotaHoldsSQL, strings.TrimSpace(jobID)).Scan(&n)
	return n, err
}

// ReleaseQuotaHolds drops a completed job's holds: its units stay counted.
func (s *Store) ReleaseQuotaHolds(ctx context.Context, jobID string) error {
	if !s.Enabled() {
		return ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	_, err := s.Pool.Exec(ctx, releaseQuotaHoldsSQL, strings.TrimSpace(jobID))
	return err
}

// QuotaHoldJobs lists the job ids that still hold units.
func (s *Store) QuotaHoldJobs(ctx context.Context) ([]string, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	rows, err := s.Pool.Query(ctx, quotaHoldJobsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return out, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// FailInterruptedJobs marks every unfinished job row failed (heldMessage when
// the job still holds units, plainMessage otherwise) and returns their ids.
func (s *Store) FailInterruptedJobs(ctx context.Context, heldMessage, plainMessage string) ([]string, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	rows, err := s.Pool.Query(ctx, failInterruptedJobsSQL, heldMessage, plainMessage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return out, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// releaseCompletedQuotaHoldsSQL drops the holds of jobs whose durable row says
// completed: a release that could not reach the database when the job
// finished must not turn into a refund at the next boot.
const releaseCompletedQuotaHoldsSQL = `
DELETE FROM mm_quota_holds h
USING mm_conversion_jobs j
WHERE j.job_id::text = h.job_id AND j.status = 'completed'`

// ReleaseCompletedQuotaHolds releases every hold whose job completed and
// returns how many hold rows went.
func (s *Store) ReleaseCompletedQuotaHolds(ctx context.Context) (int64, error) {
	if !s.Enabled() {
		return 0, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tag, err := s.Pool.Exec(ctx, releaseCompletedQuotaHoldsSQL)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
