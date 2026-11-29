package telemetry

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
	"github.com/mrrobotisreal/media_manipulator_api/internal/reviews"
)

// MM149 reviews (docs/design/REVIEWS.md §5-§6, ADR-0022): mm_reviews (one live
// review per account, approved by hand) and mm_review_prompt_state (the
// server-side ask ladder). Reviews are user-controlled published content: they
// are never ledgered in mm_retained_objects, the retention sweeper never
// touches them, the account export lists them (reviews.json) and the account
// delete removes them (DeleteUserSettingsAndGrants; the mm_users cascade is
// the backstop). The rules themselves (qualification, ladder, text) live in
// the pure internal/reviews package; this file only reads and writes rows.

// Review statuses (mm_reviews.status).
const (
	ReviewPending  = "pending"
	ReviewApproved = "approved"
	ReviewRejected = "rejected"
	ReviewPrivate  = "private"
)

// IsReviewRejectReason reports whether r is a valid mm_reviews.reject_reason.
func IsReviewRejectReason(r string) bool {
	switch r {
	case "spam", "personal_info", "off_topic", "abusive", "duplicate", "other":
		return true
	}
	return false
}

// Review is one mm_reviews row. Empty strings are NULL columns.
type Review struct {
	ID            string
	UserID        string
	Rating        int
	Body          string // "" = star-only
	Locale        string
	Tool          string // "" = site-wide
	JobID         string
	DisplayMode   string
	DisplayName   string // "" = anonymous / no name known
	Role          string
	TierAtSubmit  string
	ConsentPublic bool
	Status        string
	RejectReason  string
	Featured      bool
	FeaturedRank  *int
	IsStaff       bool
	HasLink       bool
	Source        string
	ModeratedBy   string
	ModeratedAt   *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
	EditedAt      *time.Time
	DeletedAt     *time.Time
}

// ReviewUpsert is PUT /api/reviews/me after the handler normalised and
// validated it (reviews.NormalizeBody etc.).
type ReviewUpsert struct {
	UserID        string
	Rating        int
	Body          string
	Locale        string
	Tool          string
	JobID         string
	DisplayMode   string
	DisplayName   string
	Role          string
	TierAtSubmit  string
	ConsentPublic bool
	IsStaff       bool
	HasLink       bool
	Source        string
}

// ReviewStatusFor is the status a submit or an edit lands in: private without
// public consent or without a body, else pending (Mitch approves every public
// review by hand).
func ReviewStatusFor(consentPublic bool, body string) string {
	if !consentPublic || body == "" {
		return ReviewPrivate
	}
	return ReviewPending
}

// Errors of the review routes.
var (
	ErrReviewNotFound = errors.New("review not found")
	// ErrReviewFeaturedNeedsApproved: featured=true on a review that is not
	// (or would not be) approved.
	ErrReviewFeaturedNeedsApproved = errors.New("featured requires status approved")
	// ErrReviewRejectNeedsReason: status rejected without a reject_reason.
	ErrReviewRejectNeedsReason = errors.New("rejection requires reject_reason")
	// ErrReviewNotPublishable: approving a review without public consent or
	// without text (private feedback stays private).
	ErrReviewNotPublishable = errors.New("private feedback cannot be approved")
	// ErrReviewBadStatus: an admin status outside pending|approved|rejected.
	ErrReviewBadStatus = errors.New("invalid status")
)

const reviewColumns = `id::text, user_id::text, rating, coalesce(body, ''), locale, coalesce(tool, ''),
	coalesce(job_id, ''), display_mode, coalesce(display_name, ''), coalesce(role, ''), tier_at_submit,
	consent_public, status, coalesce(reject_reason, ''), featured, featured_rank, is_staff, has_link, source,
	coalesce(moderated_by, ''), moderated_at, created_at, updated_at, edited_at, deleted_at`

// reviewColumnsR is reviewColumns qualified with the table alias r.
const reviewColumnsR = `r.id::text, r.user_id::text, r.rating, coalesce(r.body, ''), r.locale, coalesce(r.tool, ''),
	coalesce(r.job_id, ''), r.display_mode, coalesce(r.display_name, ''), coalesce(r.role, ''), r.tier_at_submit,
	r.consent_public, r.status, coalesce(r.reject_reason, ''), r.featured, r.featured_rank, r.is_staff, r.has_link, r.source,
	coalesce(r.moderated_by, ''), r.moderated_at, r.created_at, r.updated_at, r.edited_at, r.deleted_at`

func reviewDest(r *Review) []any {
	return []any{&r.ID, &r.UserID, &r.Rating, &r.Body, &r.Locale, &r.Tool, &r.JobID, &r.DisplayMode,
		&r.DisplayName, &r.Role, &r.TierAtSubmit, &r.ConsentPublic, &r.Status, &r.RejectReason, &r.Featured,
		&r.FeaturedRank, &r.IsStaff, &r.HasLink, &r.Source, &r.ModeratedBy, &r.ModeratedAt, &r.CreatedAt,
		&r.UpdatedAt, &r.EditedAt, &r.DeletedAt}
}

func scanReview(row pgx.Row) (*Review, error) {
	var r Review
	if err := row.Scan(reviewDest(&r)...); err != nil {
		return nil, err
	}
	return &r, nil
}

func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

const (
	reviewForUserSQL = `SELECT ` + reviewColumns + ` FROM mm_reviews WHERE user_id = $1::uuid AND deleted_at IS NULL`

	// reviewUpsertSQL creates the live review or edits it. An edit re-renders
	// everything the author controls, resets moderation (status from the
	// handler: pending or private; featured off, rank and reject reason
	// cleared) and stamps edited_at; it keeps id, created_at, tier_at_submit
	// (the plan at the time of the review, design §10) and source (where the
	// review first came from). (xmax = 0) is true only for a fresh INSERT.
	reviewUpsertSQL = `
INSERT INTO mm_reviews (user_id, rating, body, locale, tool, job_id, display_mode, display_name, role,
	tier_at_submit, consent_public, status, is_staff, has_link, source)
VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
ON CONFLICT (user_id) WHERE deleted_at IS NULL DO UPDATE SET
	rating = EXCLUDED.rating,
	body = EXCLUDED.body,
	locale = EXCLUDED.locale,
	tool = EXCLUDED.tool,
	job_id = EXCLUDED.job_id,
	display_mode = EXCLUDED.display_mode,
	display_name = EXCLUDED.display_name,
	role = EXCLUDED.role,
	consent_public = EXCLUDED.consent_public,
	status = EXCLUDED.status,
	is_staff = EXCLUDED.is_staff,
	has_link = EXCLUDED.has_link,
	reject_reason = NULL,
	featured = false,
	featured_rank = NULL,
	updated_at = now(),
	edited_at = now()
RETURNING ` + reviewColumns + `, (xmax = 0)`

	reviewSubmittedStateSQL = `
INSERT INTO mm_review_prompt_state (user_id, last_action, updated_at) VALUES ($1::uuid, 'submitted', now())
ON CONFLICT (user_id) DO UPDATE SET last_action = 'submitted', updated_at = now()`

	reviewSoftDeleteSQL = `UPDATE mm_reviews SET deleted_at = now(), featured = false, updated_at = now()
WHERE user_id = $1::uuid AND deleted_at IS NULL`

	// reviewPublicWhere is the only predicate a public read may use.
	reviewPublicWhere = `status = 'approved' AND featured AND NOT is_staff AND deleted_at IS NULL`

	// reviewFeaturedSQL orders the viewer's locale first (exact, then the same
	// primary language: "pt" matches "pt-br"), then featured_rank, then the
	// newest moderation.
	reviewFeaturedSQL = `SELECT ` + reviewColumns + ` FROM mm_reviews WHERE ` + reviewPublicWhere + `
ORDER BY CASE WHEN lower(locale) = lower($1) THEN 0
              WHEN split_part(lower(locale), '-', 1) = split_part(lower($1), '-', 1) THEN 1
              ELSE 2 END,
         featured_rank ASC NULLS LAST, moderated_at DESC NULLS LAST, id
LIMIT $2`
	reviewFeaturedCountSQL = `SELECT count(*) FROM mm_reviews WHERE ` + reviewPublicWhere

	// reviewQualificationSQL is the one indexed query over mm_conversion_jobs
	// (mm_conversion_jobs_user_idx) behind the qualification rules: completed
	// count, distinct UTC days with a completed job, newest failure.
	reviewQualificationSQL = `SELECT
	count(*) FILTER (WHERE status = 'completed'),
	count(DISTINCT ((coalesce(completed_at, created_at) AT TIME ZONE 'UTC')::date)) FILTER (WHERE status = 'completed'),
	max(updated_at) FILTER (WHERE status = 'failed')
FROM mm_conversion_jobs WHERE user_id = $1::uuid`

	promptStateSQL         = `SELECT shows, last_shown_at, coalesce(last_action, ''), next_eligible_at, opted_out FROM mm_review_prompt_state WHERE user_id = $1::uuid`
	promptStateEnsureSQL   = `INSERT INTO mm_review_prompt_state (user_id) VALUES ($1::uuid) ON CONFLICT (user_id) DO NOTHING`
	promptStateForUpdate   = promptStateSQL + ` FOR UPDATE`
	promptStateWriteSQL    = `UPDATE mm_review_prompt_state SET shows = $2, last_shown_at = $3, last_action = $4, next_eligible_at = $5, opted_out = $6, updated_at = now() WHERE user_id = $1::uuid`
	reviewExportSQL        = `SELECT ` + reviewColumns + ` FROM mm_reviews WHERE user_id = $1::uuid ORDER BY created_at DESC`
	reviewDeleteUserSQL    = `DELETE FROM mm_reviews WHERE user_id = $1::uuid`
	promptDeleteUserSQL    = `DELETE FROM mm_review_prompt_state WHERE user_id = $1::uuid`
	reviewAdminLockSQL     = `SELECT ` + reviewColumns + ` FROM mm_reviews WHERE id = $1::uuid AND deleted_at IS NULL FOR UPDATE`
	reviewAdminPatchSQL    = `UPDATE mm_reviews SET status = $2, reject_reason = $3, featured = $4, featured_rank = $5, locale = $6, moderated_by = $7, moderated_at = now(), updated_at = now() WHERE id = $1::uuid RETURNING ` + reviewColumns
	reviewSummaryStatusSQL = `SELECT status, count(*) FROM mm_reviews WHERE deleted_at IS NULL GROUP BY status`
	// The histogram and average cover every live, non-staff review that is
	// approved, pending or private (design §6): rejected ones are spam or
	// abuse, staff ones are tests.
	reviewSummaryRatingSQL = `SELECT rating, count(*) FROM mm_reviews
WHERE deleted_at IS NULL AND NOT is_staff AND status IN ('approved', 'pending', 'private') GROUP BY rating`
	reviewSummaryPromptSQL = `SELECT coalesce(sum(shows), 0), count(*) FILTER (WHERE opted_out), count(*) FILTER (WHERE shows >= $1)
FROM mm_review_prompt_state`
)

// ReviewForUser returns the user's live review, or nil when there is none.
func (s *Store) ReviewForUser(ctx context.Context, userID string) (*Review, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	r, err := scanReview(s.Pool.QueryRow(ctx, reviewForUserSQL, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// reviewOutboxEvent is the review_submitted outbox row of a CREATED review
// (never an edit): rating, has_text, consent_public, locale, tool, tier. No
// text, no display name, no user or job id.
func reviewOutboxEvent(created bool, r *Review) (notifyoutbox.Event, bool) {
	if !created || r == nil {
		return notifyoutbox.Event{}, false
	}
	return notifyoutbox.Event{Type: notifyoutbox.TypeReviewSubmitted, OccurredAt: r.CreatedAt, Payload: notifyoutbox.ReviewSubmittedPayload{
		Rating: r.Rating, HasText: r.Body != "", ConsentPublic: r.ConsentPublic,
		Locale: r.Locale, Tool: r.Tool, Tier: r.TierAtSubmit,
	}}, true
}

// UpsertReview creates or edits the user's live review, sets the prompt state
// to submitted and, on create only, writes the review_submitted outbox row,
// all in one transaction. The outbox row goes under a SAVEPOINT like the
// sign-up row: a failed insert rolls back to it, the review still commits and
// the failure is logged (type only) and counted. Returns created.
func (s *Store) UpsertReview(ctx context.Context, in ReviewUpsert) (*Review, bool, error) {
	if !s.Enabled() {
		return nil, false, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var r Review
	var created bool
	dest := append(reviewDest(&r), &created)
	status := ReviewStatusFor(in.ConsentPublic, in.Body)
	if err := tx.QueryRow(ctx, reviewUpsertSQL, in.UserID, in.Rating, nullText(in.Body), in.Locale, nullText(in.Tool),
		nullText(in.JobID), in.DisplayMode, nullText(in.DisplayName), nullText(in.Role), in.TierAtSubmit,
		in.ConsentPublic, status, in.IsStaff, in.HasLink, in.Source).Scan(dest...); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(ctx, reviewSubmittedStateSQL, in.UserID); err != nil {
		return nil, false, err
	}
	if ev, ok := reviewOutboxEvent(created, &r); ok {
		if err := insertOutboxUnderSavepoint(ctx, func(ctx context.Context) (savepointTx, error) { return tx.Begin(ctx) }, ev); err != nil {
			s.logErr("notify outbox review row (review kept)", err, "type", notifyoutbox.TypeReviewSubmitted)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return &r, created, nil
}

// insertOutboxUnderSavepoint inserts ev under a savepoint of the caller's
// transaction; on failure it rolls back to the savepoint (the outer
// transaction stays committable) and returns the error. Insert counts its own
// failure; a failed SAVEPOINT is counted here.
func insertOutboxUnderSavepoint(ctx context.Context, begin func(context.Context) (savepointTx, error), ev notifyoutbox.Event) error {
	sp, err := begin(ctx)
	if err != nil {
		notifyoutbox.RecordWriteFailure(ev.Type)
		return err
	}
	if err := notifyoutbox.Insert(ctx, sp, ev); err != nil {
		_ = sp.Rollback(ctx)
		return err
	}
	return sp.Commit(ctx)
}

// SoftDeleteReview stamps deleted_at on the user's live review (it leaves every
// public read at once; the marquee drops it on the next cache turn). Returns
// whether a review was deleted. Idempotent.
func (s *Store) SoftDeleteReview(ctx context.Context, userID string) (bool, error) {
	if !s.Enabled() {
		return false, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tag, err := s.Pool.Exec(ctx, reviewSoftDeleteSQL, userID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *Store) reviewRows(ctx context.Context, q string, args ...any) ([]Review, error) {
	rows, err := s.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Review{}
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return out, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// FeaturedReviews is the public read: approved, featured, not staff, not
// deleted, viewer locale first. total is the count of every such review.
func (s *Store) FeaturedReviews(ctx context.Context, locale string, limit int) ([]Review, int, error) {
	if !s.Enabled() {
		return nil, 0, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	out, err := s.reviewRows(ctx, reviewFeaturedSQL, locale, limit)
	if err != nil {
		return nil, 0, err
	}
	var total int
	if err := s.Pool.QueryRow(ctx, reviewFeaturedCountSQL).Scan(&total); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ReviewQualification reads the user's job history for the qualification rules.
func (s *Store) ReviewQualification(ctx context.Context, userID string) (reviews.Qualification, error) {
	if !s.Enabled() {
		return reviews.Qualification{}, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var q reviews.Qualification
	err := s.Pool.QueryRow(ctx, reviewQualificationSQL, userID).Scan(&q.CompletedJobs, &q.DistinctDays, &q.LastFailureAt)
	return q, err
}

func scanPromptState(row pgx.Row) (reviews.PromptState, error) {
	var p reviews.PromptState
	err := row.Scan(&p.Shows, &p.LastShownAt, &p.LastAction, &p.NextEligibleAt, &p.OptedOut)
	if errors.Is(err, pgx.ErrNoRows) {
		return reviews.PromptState{}, nil
	}
	return p, err
}

// PromptState returns the user's ladder state (the zero value when never asked).
func (s *Store) PromptState(ctx context.Context, userID string) (reviews.PromptState, error) {
	if !s.Enabled() {
		return reviews.PromptState{}, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	return scanPromptState(s.Pool.QueryRow(ctx, promptStateSQL, userID))
}

// ApplyPromptEvent applies one prompt event (reviews.Apply) under a row lock,
// so two tabs cannot both count a show. Returns the new state and whether it
// changed (a shown within 12 h changes nothing and writes nothing).
func (s *Store) ApplyPromptEvent(ctx context.Context, userID, action, surface string, now time.Time) (reviews.PromptState, bool, error) {
	if !s.Enabled() {
		return reviews.PromptState{}, false, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return reviews.PromptState{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, promptStateEnsureSQL, userID); err != nil {
		return reviews.PromptState{}, false, err
	}
	cur, err := scanPromptState(tx.QueryRow(ctx, promptStateForUpdate, userID))
	if err != nil {
		return reviews.PromptState{}, false, err
	}
	next, changed := reviews.Apply(cur, action, surface, now)
	if !changed {
		return cur, false, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, promptStateWriteSQL, userID, next.Shows, next.LastShownAt, nullText(next.LastAction),
		next.NextEligibleAt, next.OptedOut); err != nil {
		return reviews.PromptState{}, false, err
	}
	return next, true, tx.Commit(ctx)
}

// ReviewExport is reviews.json of the account export.
type ReviewExport struct {
	Reviews []Review
	Prompt  reviews.PromptState
}

// ExportReviewsForUser lists every review row the user has (a soft-deleted one
// is still held until the account goes, so it is listed with its deletedAt)
// and the prompt state, for the account data export.
func (s *Store) ExportReviewsForUser(ctx context.Context, userID string) (*ReviewExport, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	// A binary deployed before the add_reviews migration must not turn every
	// account export into a 503: no tables = nothing to export.
	var exists bool
	if err := s.Pool.QueryRow(ctx, reviewTablesExistSQL).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return &ReviewExport{Reviews: []Review{}}, nil
	}
	rows, err := s.reviewRows(ctx, reviewExportSQL, userID)
	if err != nil {
		return nil, err
	}
	p, err := scanPromptState(s.Pool.QueryRow(ctx, promptStateSQL, userID))
	if err != nil {
		return nil, err
	}
	return &ReviewExport{Reviews: rows, Prompt: p}, nil
}

// reviewDeleteTx is the slice of pgx.Tx the account-delete hook uses; a unit
// test fakes it.
type reviewDeleteTx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

const reviewTablesExistSQL = `SELECT to_regclass('public.mm_reviews') IS NOT NULL AND to_regclass('public.mm_review_prompt_state') IS NOT NULL`

// deleteUserReviews removes every review row and the prompt state of a user
// inside the account-delete transaction (DeleteUserSettingsAndGrants). The
// mm_users cascade is the backstop. Returns the review rows removed.
//
// The tables are probed first: a binary deployed before the add_reviews
// migration must not break account deletion (a failed statement would abort
// the whole transaction).
func deleteUserReviews(ctx context.Context, tx reviewDeleteTx, userID string) (int64, error) {
	var exists bool
	if err := tx.QueryRow(ctx, reviewTablesExistSQL).Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, reviewDeleteUserSQL, userID)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, promptDeleteUserSQL, userID); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ReviewFilter narrows GET /api/admin/reviews. Empty / nil = any.
type ReviewFilter struct {
	Status   string
	Rating   int
	Featured *bool
	Limit    int
}

// ReviewCursor is the keyset position (created_at DESC, id DESC) of the last
// row of the previous page.
type ReviewCursor struct {
	CreatedAt time.Time
	ID        string
}

// AdminReview is a review plus what Mitch needs to judge it.
type AdminReview struct {
	Review
	AuthorEmail         string
	AuthorTierNow       string
	AuthorCompletedJobs int
	AuthorSignupAt      time.Time
}

// reviewAdminListSQL is one keyset page of live reviews, newest first, with
// the author's email, current tier, completed-job count and signup date.
// $1 status (empty = any), $2 rating (0 any), $3 featured (NULL any), $4/$5 the
// cursor (NULL = first page), $6 limit.
const reviewAdminListSQL = `SELECT ` + reviewColumnsR + `,
	coalesce(u.email, ''), u.tier, u.created_at,
	(SELECT count(*) FROM mm_conversion_jobs j WHERE j.user_id = r.user_id AND j.status = 'completed')
FROM mm_reviews r JOIN mm_users u ON u.id = r.user_id
WHERE r.deleted_at IS NULL
  AND ($1 = '' OR r.status = $1)
  AND ($2 = 0 OR r.rating = $2)
  AND ($3::boolean IS NULL OR r.featured = $3::boolean)
  AND ($4::timestamptz IS NULL OR (r.created_at, r.id) < ($4::timestamptz, $5::uuid))
ORDER BY r.created_at DESC, r.id DESC
LIMIT $6`

// AdminListReviews returns one keyset page.
func (s *Store) AdminListReviews(ctx context.Context, f ReviewFilter, cur *ReviewCursor) ([]AdminReview, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var at, id any
	if cur != nil {
		at, id = cur.CreatedAt, cur.ID
	}
	rows, err := s.Pool.Query(ctx, reviewAdminListSQL, f.Status, f.Rating, f.Featured, at, id, f.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminReview{}
	for rows.Next() {
		var a AdminReview
		dest := append(reviewDest(&a.Review), &a.AuthorEmail, &a.AuthorTierNow, &a.AuthorSignupAt, &a.AuthorCompletedJobs)
		if err := rows.Scan(dest...); err != nil {
			return out, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ReviewPatch is PATCH /api/admin/reviews/:id. Nil = unchanged. FeaturedRank
// is applied when SetRank (nil clears it).
type ReviewPatch struct {
	Status       *string
	RejectReason *string
	Featured     *bool
	SetRank      bool
	FeaturedRank *int
	Locale       *string
}

// ApplyReviewPatch computes the moderated row (pure; the store calls it under
// the row lock). Rules: status is pending|approved|rejected; approving needs
// public consent and a body; rejecting needs a reason (and keeps it), any
// other status clears it; featured=true needs the resulting status approved;
// leaving approved unfeatures and clears the rank.
func ApplyReviewPatch(cur Review, p ReviewPatch) (Review, error) {
	next := cur
	if p.Status != nil {
		switch *p.Status {
		case ReviewPending, ReviewApproved, ReviewRejected:
		default:
			return cur, ErrReviewBadStatus
		}
		next.Status = *p.Status
	}
	if p.RejectReason != nil {
		next.RejectReason = *p.RejectReason
	}
	if p.Locale != nil {
		next.Locale = *p.Locale
	}
	switch next.Status {
	case ReviewRejected:
		if !IsReviewRejectReason(next.RejectReason) {
			return cur, ErrReviewRejectNeedsReason
		}
	default:
		next.RejectReason = ""
	}
	if next.Status == ReviewApproved && cur.Status != ReviewApproved && (!next.ConsentPublic || next.Body == "") {
		return cur, ErrReviewNotPublishable
	}
	if p.Featured != nil {
		if *p.Featured && next.Status != ReviewApproved {
			return cur, ErrReviewFeaturedNeedsApproved
		}
		next.Featured = *p.Featured
	}
	if p.SetRank {
		next.FeaturedRank = p.FeaturedRank
	}
	if next.Status != ReviewApproved {
		next.Featured = false
	}
	if !next.Featured {
		next.FeaturedRank = nil
	}
	return next, nil
}

// AdminPatchReview moderates one live review and stamps moderated_by/at.
func (s *Store) AdminPatchReview(ctx context.Context, id string, p ReviewPatch, moderator string) (*Review, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, err := scanReview(tx.QueryRow(ctx, reviewAdminLockSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrReviewNotFound
	}
	if err != nil {
		return nil, err
	}
	next, err := ApplyReviewPatch(*cur, p)
	if err != nil {
		return nil, err
	}
	r, err := scanReview(tx.QueryRow(ctx, reviewAdminPatchSQL, id, next.Status, nullText(next.RejectReason), next.Featured,
		next.FeaturedRank, next.Locale, nullText(moderator)))
	if err != nil {
		return nil, err
	}
	return r, tx.Commit(ctx)
}

// ReviewSummary is GET /api/admin/reviews/summary (marquee_min is added by
// the handler from config).
type ReviewSummary struct {
	CountsByStatus  map[string]int
	Featured        int
	RatingHistogram map[int]int
	// AvgRatingAll is nil when there is no rating in the histogram set.
	AvgRatingAll *float64
	ShownTotal   int64
	OptedOut     int
	Capped       int
}

// ReviewSummary aggregates the queue, the featured count, the rating
// histogram and the prompt ladder. lifetimeMax is REVIEW_PROMPT_LIFETIME_MAX.
func (s *Store) ReviewSummary(ctx context.Context, lifetimeMax int) (*ReviewSummary, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	out := &ReviewSummary{
		CountsByStatus:  map[string]int{ReviewPending: 0, ReviewApproved: 0, ReviewRejected: 0, ReviewPrivate: 0},
		RatingHistogram: map[int]int{1: 0, 2: 0, 3: 0, 4: 0, 5: 0},
	}
	if err := s.groupCounts(ctx, reviewSummaryStatusSQL, func(k string, n int) { out.CountsByStatus[k] = n }); err != nil {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, reviewSummaryRatingSQL)
	if err != nil {
		return nil, err
	}
	var sum, n int
	for rows.Next() {
		var rating, c int
		if err := rows.Scan(&rating, &c); err != nil {
			rows.Close()
			return nil, err
		}
		out.RatingHistogram[rating] = c
		sum += rating * c
		n += c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if n > 0 {
		avg := float64(sum) / float64(n)
		out.AvgRatingAll = &avg
	}
	if err := s.Pool.QueryRow(ctx, reviewFeaturedCountSQL).Scan(&out.Featured); err != nil {
		return nil, err
	}
	if lifetimeMax < 1 {
		lifetimeMax = 1
	}
	if err := s.Pool.QueryRow(ctx, reviewSummaryPromptSQL, lifetimeMax).Scan(&out.ShownTotal, &out.OptedOut, &out.Capped); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) groupCounts(ctx context.Context, q string, put func(string, int)) error {
	rows, err := s.Pool.Query(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return err
		}
		put(k, n)
	}
	return rows.Err()
}
