package telemetry

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrrobotisreal/media_manipulator_api/internal/feedback"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
	"github.com/mrrobotisreal/media_manipulator_api/internal/reviews"
)

// MM164 tool feedback (docs/design/TOOL_FEEDBACK.md §4-§5, ADR-0023):
// mm_tool_feedback, a private thumbs up / down per result per viewer (guests by
// session) and the general "Send feedback" box, read only in admin. The rules
// (vocabulary, normalisation, buckets, the notify rule) live in the pure
// internal/feedback package; this file reads and writes rows.
//
// Retention: not ledgered in mm_retained_objects. The cleanup purger's
// tool_feedback_text rule nulls body, reply_email and session_id after 2
// years (purge_store.go); account deletion anonymises the author's rows
// (anonymiseUserFeedback, in DeleteUserSettingsAndGrants); the account export
// lists them (ExportToolFeedbackForUser).

// ToolFeedback is one mm_tool_feedback row. Empty strings are NULL columns.
type ToolFeedback struct {
	ID              string
	Kind            string
	Verdict         string
	GeneralKind     string
	Reasons         []string
	Body            string
	ReplyEmail      string
	JobID           string
	Tool            string
	Mode            string
	MediaKind       string
	JobStatus       string
	JobErrorCode    string
	DurationMS      *int
	InputSizeBucket string
	PagePath        string
	Surface         string
	UserID          string
	SessionID       string
	Tier            string
	Locale          string
	Status          string
	AdminNote       string
	HasLink         bool
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// FeedbackJobFacts are the job facts copied onto a result record by the server
// (never sent by the client).
type FeedbackJobFacts struct {
	Tool            string
	Mode            string
	MediaKind       string
	Status          string
	ErrorCode       string
	DurationMS      *int
	InputSizeBucket string
}

// FeedbackJobRow is what mm_conversion_jobs knows about a job for feedback:
// the raw error message is read only to classify it (feedback.ErrorCode) and is
// never stored on the feedback row.
type FeedbackJobRow struct {
	Status       string
	Tool         string
	Mode         string
	MediaKind    string
	DurationMS   *int
	ErrorMessage string
	InputBytes   int64
}

// JobFeedbackUpsert is PUT /api/feedback/jobs/:jobId after the handler checked
// ownership and validated the body. The Set* flags carry the "field present in
// the body" bit: an omitted field keeps the stored value (reasons are reset when
// the verdict changes), a present one replaces it ("" clears).
type JobFeedbackUpsert struct {
	JobID string
	// UserID is set for a signed-in viewer; SessionID for a guest (only one of
	// the two is the viewer key).
	UserID        string
	SessionID     string
	Verdict       string
	Reasons       []string
	SetReasons    bool
	Body          string
	SetBody       bool
	ReplyEmail    string
	SetReplyEmail bool
	Surface       string
	Locale        string
	Tier          string
	Facts         FeedbackJobFacts
}

// viewerKey is the unique index's COALESCE(user_id::text, session_id).
func (in JobFeedbackUpsert) viewerKey() string {
	if in.UserID != "" {
		return in.UserID
	}
	return in.SessionID
}

// MergeJobFeedback computes the row a PUT leaves (pure; the store calls it under
// the row lock). prev is the viewer's existing record for the job, nil on a
// first answer.
//
//   - verdict, surface, locale, tier and the job facts always come from in;
//   - reasons: replaced when sent, else kept while the verdict is unchanged and
//     cleared when it changes (a down's reasons never ride along to an up);
//   - body and reply_email: replaced when sent, else kept;
//   - reply_email is dropped for a signed-in viewer (guests only);
//   - has_link is recomputed from the body;
//   - an update that adds text where there was none puts the record back to
//     status 'new' (it is news for the inbox again).
func MergeJobFeedback(prev *ToolFeedback, in JobFeedbackUpsert) ToolFeedback {
	var next ToolFeedback
	if prev != nil {
		next = *prev
		next.Reasons = append([]string(nil), prev.Reasons...)
	} else {
		next.Status = feedback.StatusNew
		next.UserID, next.SessionID = in.UserID, ""
		if in.UserID == "" {
			next.SessionID = in.SessionID
		}
	}
	next.Kind, next.JobID, next.GeneralKind, next.PagePath = feedback.KindResult, in.JobID, "", ""
	switch {
	case in.SetReasons:
		next.Reasons = append([]string(nil), in.Reasons...)
	case prev == nil || prev.Verdict != in.Verdict:
		next.Reasons = nil
	}
	if next.Reasons == nil {
		next.Reasons = []string{}
	}
	next.Verdict = in.Verdict
	if in.SetBody {
		next.Body = in.Body
	}
	if in.SetReplyEmail {
		next.ReplyEmail = in.ReplyEmail
	}
	if next.UserID != "" {
		next.ReplyEmail = ""
	}
	next.HasLink = next.Body != "" && reviews.HasLink(next.Body)
	next.Surface, next.Locale, next.Tier = in.Surface, in.Locale, in.Tier
	f := in.Facts
	next.Tool, next.Mode, next.MediaKind = f.Tool, f.Mode, f.MediaKind
	next.JobStatus, next.JobErrorCode, next.DurationMS, next.InputSizeBucket = f.Status, f.ErrorCode, f.DurationMS, f.InputSizeBucket
	if prev != nil && prev.Body == "" && next.Body != "" {
		next.Status = feedback.StatusNew
	}
	return next
}

// GeneralFeedbackInsert is POST /api/feedback/general after validation.
type GeneralFeedbackInsert struct {
	GeneralKind string
	Body        string
	HasLink     bool
	ReplyEmail  string
	PagePath    string
	Surface     string
	UserID      string
	SessionID   string
	Tier        string
	Locale      string
}

// FeedbackFilter narrows GET /api/admin/feedback. Empty / nil = any.
type FeedbackFilter struct {
	Kind    string
	Verdict string
	Tool    string
	Reason  string
	Status  string
	Since   *time.Time
	HasText *bool
	Limit   int
}

// FeedbackCursor is the keyset position (created_at DESC, id DESC) of the last
// row of the previous page.
type FeedbackCursor struct {
	CreatedAt time.Time
	ID        string
}

// AdminFeedback is a record plus the author's email when signed in ("" for a
// guest, an anonymised row or a deleted account).
type AdminFeedback struct {
	ToolFeedback
	AuthorEmail string
}

// FeedbackPatch is PATCH /api/admin/feedback/:id. Nil = unchanged; SetNote
// applies AdminNote ("" clears it).
type FeedbackPatch struct {
	Status    *string
	SetNote   bool
	AdminNote string
}

// ErrFeedbackNotFound: no record with that id (admin patch).
var ErrFeedbackNotFound = errors.New("feedback not found")

// feedbackCols lists the selected columns, qualified with prefix ("" or "f.").
func feedbackCols(p string) string {
	return fmt.Sprintf(`%[1]sid::text, %[1]skind, coalesce(%[1]sverdict, ''), coalesce(%[1]sgeneral_kind, ''), %[1]sreasons,
	coalesce(%[1]sbody, ''), coalesce(%[1]sreply_email, ''), coalesce(%[1]sjob_id, ''), coalesce(%[1]stool, ''), coalesce(%[1]smode, ''),
	coalesce(%[1]smedia_kind, ''), coalesce(%[1]sjob_status, ''), coalesce(%[1]sjob_error_code, ''), %[1]sduration_ms,
	coalesce(%[1]sinput_size_bucket, ''), coalesce(%[1]spage_path, ''), %[1]ssurface, coalesce(%[1]suser_id::text, ''),
	coalesce(%[1]ssession_id, ''), %[1]stier, %[1]slocale, %[1]sstatus, coalesce(%[1]sadmin_note, ''), %[1]shas_link,
	%[1]screated_at, %[1]supdated_at`, p)
}

var feedbackColumns = feedbackCols("")

func feedbackDest(f *ToolFeedback) []any {
	return []any{&f.ID, &f.Kind, &f.Verdict, &f.GeneralKind, &f.Reasons, &f.Body, &f.ReplyEmail, &f.JobID, &f.Tool, &f.Mode,
		&f.MediaKind, &f.JobStatus, &f.JobErrorCode, &f.DurationMS, &f.InputSizeBucket, &f.PagePath, &f.Surface, &f.UserID,
		&f.SessionID, &f.Tier, &f.Locale, &f.Status, &f.AdminNote, &f.HasLink, &f.CreatedAt, &f.UpdatedAt}
}

func scanFeedback(row pgx.Row) (*ToolFeedback, error) {
	var f ToolFeedback
	if err := row.Scan(feedbackDest(&f)...); err != nil {
		return nil, err
	}
	if f.Reasons == nil {
		f.Reasons = []string{}
	}
	return &f, nil
}

func reasonsArg(r []string) []string {
	if r == nil {
		return []string{}
	}
	return r
}

const feedbackViewerWhere = `kind = 'result' AND job_id = $1 AND COALESCE(user_id::text, session_id) = $2`

var (
	feedbackForViewerSQL = `SELECT ` + feedbackColumns + ` FROM mm_tool_feedback WHERE ` + feedbackViewerWhere
	feedbackLockSQL      = feedbackForViewerSQL + ` FOR UPDATE`

	// feedbackInsertSQL inserts a new record; ON CONFLICT DO NOTHING turns a
	// concurrent first answer for the same job and viewer into "no row", which
	// UpsertJobFeedback answers by locking and updating the winner.
	feedbackInsertSQL = `INSERT INTO mm_tool_feedback (kind, verdict, general_kind, reasons, body, reply_email, job_id, tool, mode,
	media_kind, job_status, job_error_code, duration_ms, input_size_bucket, page_path, surface, user_id, session_id, tier, locale,
	status, has_link)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17::uuid, $18, $19, $20, $21, $22)
ON CONFLICT DO NOTHING
RETURNING ` + feedbackColumns

	feedbackUpdateSQL = `UPDATE mm_tool_feedback SET verdict = $2, reasons = $3, body = $4, reply_email = $5, tool = $6, mode = $7,
	media_kind = $8, job_status = $9, job_error_code = $10, duration_ms = $11, input_size_bucket = $12, surface = $13, tier = $14,
	locale = $15, status = $16, has_link = $17, updated_at = now()
WHERE id = $1::uuid RETURNING ` + feedbackColumns

	feedbackAdminLockSQL  = `SELECT ` + feedbackColumns + ` FROM mm_tool_feedback WHERE id = $1::uuid FOR UPDATE`
	feedbackAdminPatchSQL = `UPDATE mm_tool_feedback SET status = $2, admin_note = $3, updated_at = now() WHERE id = $1::uuid RETURNING ` + feedbackColumns

	feedbackExportSQL = `SELECT ` + feedbackColumns + ` FROM mm_tool_feedback WHERE user_id = $1::uuid ORDER BY created_at DESC, id DESC`

	// feedbackJobRowSQL reads the job facts. The input size comes from the
	// job's input asset row when one was recorded.
	feedbackJobRowSQL = `SELECT j.status, coalesce(j.tool, ''), coalesce(j.mode, ''), coalesce(j.media_kind, ''), j.duration_ms,
	coalesce(j.error_message, ''),
	coalesce((SELECT a.size_bytes FROM mm_media_assets a WHERE a.media_asset_id = j.input_asset_id), 0)
FROM mm_conversion_jobs j WHERE j.job_id = $1::uuid`
)

// feedbackAnonymiseUserSQL is the account-delete hook (design §4 retention):
// the author's rows lose user_id, body, reply_email (and any session id), so
// the counts survive anonymised.
const feedbackAnonymiseUserSQL = `UPDATE mm_tool_feedback
SET user_id = NULL, body = NULL, reply_email = NULL, session_id = NULL, has_link = false, updated_at = now()
WHERE user_id = $1::uuid`

const feedbackTableExistsSQL = `SELECT to_regclass('public.mm_tool_feedback') IS NOT NULL`

// FeedbackJobRow loads the job facts for a feedback record. found=false when
// mm_conversion_jobs has no row (or jobID is not a uuid).
func (s *Store) FeedbackJobRow(ctx context.Context, jobID string) (FeedbackJobRow, bool, error) {
	var r FeedbackJobRow
	if !s.Enabled() {
		return r, false, ErrNoStore
	}
	if uuidOrNil(jobID) == nil {
		return r, false, nil
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	err := s.Pool.QueryRow(ctx, feedbackJobRowSQL, jobID).Scan(&r.Status, &r.Tool, &r.Mode, &r.MediaKind, &r.DurationMS,
		&r.ErrorMessage, &r.InputBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// JobFeedbackFor returns the viewer's record for a job, nil when there is none.
// The viewer is userID when set, else sessionID.
func (s *Store) JobFeedbackFor(ctx context.Context, jobID, userID, sessionID string) (*ToolFeedback, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	key := userID
	if key == "" {
		key = sessionID
	}
	if key == "" {
		return nil, nil
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	f, err := scanFeedback(s.Pool.QueryRow(ctx, feedbackForViewerSQL, jobID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return f, err
}

// feedbackOutboxEvent is the tool_feedback_received row of a write, when
// feedback.ShouldNotify says so: kind, verdict, tool, reasons_count, has_text,
// tier. No text, no reasons, no job, user or session id.
func feedbackOutboxEvent(created, prevHadText bool, f *ToolFeedback) (notifyoutbox.Event, bool) {
	if f == nil || !feedback.ShouldNotify(created, prevHadText, f.Body != "", f.Verdict) {
		return notifyoutbox.Event{}, false
	}
	// The payload has no general-kind field: for a general record the kind
	// (idea|problem|other) rides in verdict, which the MM165 monitor reads for
	// its "Feedback: Idea" title. The row itself keeps verdict NULL.
	verdict := f.Verdict
	if f.Kind == feedback.KindGeneral {
		verdict = f.GeneralKind
	}
	return notifyoutbox.Event{Type: notifyoutbox.TypeToolFeedbackReceived, OccurredAt: f.UpdatedAt, Payload: notifyoutbox.ToolFeedbackReceivedPayload{
		Kind: f.Kind, Verdict: verdict, Tool: f.Tool, ReasonsCount: len(f.Reasons), HasText: f.Body != "", Tier: f.Tier,
	}}, true
}

func feedbackInsertArgs(f ToolFeedback) []any {
	return []any{f.Kind, nullText(f.Verdict), nullText(f.GeneralKind), reasonsArg(f.Reasons), nullText(f.Body), nullText(f.ReplyEmail),
		nullText(f.JobID), nullText(f.Tool), nullText(f.Mode), nullText(f.MediaKind), nullText(f.JobStatus), nullText(f.JobErrorCode),
		f.DurationMS, nullText(f.InputSizeBucket), nullText(f.PagePath), f.Surface, uuidOrNil(f.UserID), nullText(f.SessionID),
		f.Tier, f.Locale, f.Status, f.HasLink}
}

// UpsertJobFeedback creates or updates the viewer's record for a job under a row
// lock and, when feedback.ShouldNotify says so, writes the
// tool_feedback_received outbox row in the same transaction (under a
// savepoint: a failed insert keeps the feedback). Returns created.
func (s *Store) UpsertJobFeedback(ctx context.Context, in JobFeedbackUpsert) (*ToolFeedback, bool, error) {
	if !s.Enabled() {
		return nil, false, ErrNoStore
	}
	if in.viewerKey() == "" {
		return nil, false, errors.New("feedback: no viewer key")
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var out *ToolFeedback
	created, prevHadText := false, false
	for attempt := 0; attempt < 2 && out == nil; attempt++ {
		prev, err := scanFeedback(tx.QueryRow(ctx, feedbackLockSQL, in.JobID, in.viewerKey()))
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			next := MergeJobFeedback(nil, in)
			out, err = scanFeedback(tx.QueryRow(ctx, feedbackInsertSQL, feedbackInsertArgs(next)...))
			if errors.Is(err, pgx.ErrNoRows) {
				out = nil // a concurrent first answer won: lock it and update
				continue
			}
			if err != nil {
				return nil, false, err
			}
			created = true
		case err != nil:
			return nil, false, err
		default:
			next := MergeJobFeedback(prev, in)
			prevHadText = prev.Body != ""
			out, err = scanFeedback(tx.QueryRow(ctx, feedbackUpdateSQL, prev.ID, next.Verdict, reasonsArg(next.Reasons),
				nullText(next.Body), nullText(next.ReplyEmail), nullText(next.Tool), nullText(next.Mode), nullText(next.MediaKind),
				nullText(next.JobStatus), nullText(next.JobErrorCode), next.DurationMS, nullText(next.InputSizeBucket), next.Surface,
				next.Tier, next.Locale, next.Status, next.HasLink))
			if err != nil {
				return nil, false, err
			}
		}
	}
	if out == nil {
		return nil, false, errors.New("feedback: upsert lost twice")
	}
	if ev, ok := feedbackOutboxEvent(created, prevHadText, out); ok {
		if err := insertOutboxUnderSavepoint(ctx, func(ctx context.Context) (savepointTx, error) { return tx.Begin(ctx) }, ev); err != nil {
			s.logErr("notify outbox feedback row (feedback kept)", err, "type", notifyoutbox.TypeToolFeedbackReceived)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return out, created, nil
}

// InsertGeneralFeedback stores one general record and its tool_feedback_received
// outbox row (a general record always has text) in one transaction.
func (s *Store) InsertGeneralFeedback(ctx context.Context, in GeneralFeedbackInsert) (*ToolFeedback, error) {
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
	row := ToolFeedback{Kind: feedback.KindGeneral, GeneralKind: in.GeneralKind, Reasons: []string{}, Body: in.Body,
		ReplyEmail: in.ReplyEmail, PagePath: in.PagePath, Surface: in.Surface, UserID: in.UserID, SessionID: in.SessionID,
		Tier: in.Tier, Locale: in.Locale, Status: feedback.StatusNew, HasLink: in.HasLink}
	if in.UserID != "" {
		row.SessionID, row.ReplyEmail = "", ""
	}
	out, err := scanFeedback(tx.QueryRow(ctx, feedbackInsertSQL, feedbackInsertArgs(row)...))
	if err != nil {
		return nil, err
	}
	if ev, ok := feedbackOutboxEvent(true, false, out); ok {
		if err := insertOutboxUnderSavepoint(ctx, func(ctx context.Context) (savepointTx, error) { return tx.Begin(ctx) }, ev); err != nil {
			s.logErr("notify outbox feedback row (feedback kept)", err, "type", notifyoutbox.TypeToolFeedbackReceived)
		}
	}
	return out, tx.Commit(ctx)
}

// feedbackAdminListSQL is one keyset page, newest first, with the author's
// email. $1 kind, $2 verdict, $3 tool, $4 reason, $5 status (” = any), $6 since
// (NULL any), $7 has_text (NULL any), $8/$9 the cursor (NULL = first page), $10
// limit.
var feedbackAdminListSQL = `SELECT ` + feedbackCols("f.") + `, coalesce(u.email, '')
FROM mm_tool_feedback f LEFT JOIN mm_users u ON u.id = f.user_id
WHERE ($1 = '' OR f.kind = $1)
  AND ($2 = '' OR f.verdict = $2)
  AND ($3 = '' OR f.tool = $3)
  AND ($4 = '' OR $4 = ANY (f.reasons))
  AND ($5 = '' OR f.status = $5)
  AND ($6::timestamptz IS NULL OR f.created_at >= $6::timestamptz)
  AND ($7::boolean IS NULL OR (f.body IS NOT NULL) = $7::boolean)
  AND ($8::timestamptz IS NULL OR (f.created_at, f.id) < ($8::timestamptz, $9::uuid))
ORDER BY f.created_at DESC, f.id DESC
LIMIT $10`

// AdminListFeedback returns one keyset page (f.Limit rows at most).
func (s *Store) AdminListFeedback(ctx context.Context, f FeedbackFilter, cur *FeedbackCursor) ([]AdminFeedback, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var at, id any
	if cur != nil {
		at, id = cur.CreatedAt, cur.ID
	}
	var since any
	if f.Since != nil {
		since = *f.Since
	}
	rows, err := s.Pool.Query(ctx, feedbackAdminListSQL, f.Kind, f.Verdict, f.Tool, f.Reason, f.Status, since, f.HasText, at, id, f.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminFeedback{}
	for rows.Next() {
		var a AdminFeedback
		if err := rows.Scan(append(feedbackDest(&a.ToolFeedback), &a.AuthorEmail)...); err != nil {
			return out, err
		}
		if a.Reasons == nil {
			a.Reasons = []string{}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AdminPatchFeedback sets the inbox status and/or the admin note of one record.
func (s *Store) AdminPatchFeedback(ctx context.Context, id string, p FeedbackPatch) (*ToolFeedback, error) {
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
	cur, err := scanFeedback(tx.QueryRow(ctx, feedbackAdminLockSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrFeedbackNotFound
	}
	if err != nil {
		return nil, err
	}
	status, note := cur.Status, cur.AdminNote
	if p.Status != nil {
		status = *p.Status
	}
	if p.SetNote {
		note = p.AdminNote
	}
	out, err := scanFeedback(tx.QueryRow(ctx, feedbackAdminPatchSQL, id, status, nullText(note)))
	if err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

// --- summary ------------------------------------------------------------------

// FeedbackToolCounts are one tool's result answers in the current period and
// the up/down of the previous one.
type FeedbackToolCounts struct {
	Tool             string
	Up, Down, Failed int
	PrevUp, PrevDown int
	ReasonCounts     map[string]int
	JobsCompleted    int
}

// FeedbackToolSummary is one row of GET /api/admin/feedback/summary.
type FeedbackToolSummary struct {
	Tool           string
	Up             int
	Down           int
	FailedReported int
	DownRate       *float64
	PrevDownRate   *float64
	TopReasons     []feedback.ReasonCount
	JobsCompleted  int
}

// FeedbackTotals are the same figures over every tool.
type FeedbackTotals struct {
	Up             int
	Down           int
	FailedReported int
	DownRate       *float64
	PrevDownRate   *float64
	JobsCompleted  int
	General        int
}

// FeedbackSummary is GET /api/admin/feedback/summary.
type FeedbackSummary struct {
	Days      int
	From, To  time.Time
	Tools     []FeedbackToolSummary
	Totals    FeedbackTotals
	NewByKind map[string]int
}

// BuildFeedbackSummary is the summary maths (pure): per tool down_rate =
// down / (up + down) for the period and the previous one (nil when no vote),
// the top three reasons, and the completed jobs; tools sorted by name. general
// is the period's general records.
func BuildFeedbackSummary(tools []FeedbackToolCounts, general int) ([]FeedbackToolSummary, FeedbackTotals) {
	out := make([]FeedbackToolSummary, 0, len(tools))
	var t FeedbackTotals
	var prevUp, prevDown int
	for _, c := range tools {
		out = append(out, FeedbackToolSummary{
			Tool: c.Tool, Up: c.Up, Down: c.Down, FailedReported: c.Failed,
			DownRate: feedback.DownRate(c.Up, c.Down), PrevDownRate: feedback.DownRate(c.PrevUp, c.PrevDown),
			TopReasons: feedback.TopReasons(c.ReasonCounts, 3), JobsCompleted: c.JobsCompleted,
		})
		t.Up += c.Up
		t.Down += c.Down
		t.FailedReported += c.Failed
		t.JobsCompleted += c.JobsCompleted
		prevUp += c.PrevUp
		prevDown += c.PrevDown
	}
	t.DownRate, t.PrevDownRate = feedback.DownRate(t.Up, t.Down), feedback.DownRate(prevUp, prevDown)
	t.General = general
	sort.Slice(out, func(i, j int) bool { return out[i].Tool < out[j].Tool })
	return out, t
}

const (
	// feedbackSummaryCountsSQL: result answers per tool, $1 = period start,
	// $2 = previous period start, $3 = now.
	feedbackSummaryCountsSQL = `SELECT coalesce(tool, ''),
	count(*) FILTER (WHERE verdict = 'up' AND created_at >= $1),
	count(*) FILTER (WHERE verdict = 'down' AND created_at >= $1),
	count(*) FILTER (WHERE verdict = 'failed' AND created_at >= $1),
	count(*) FILTER (WHERE verdict = 'up' AND created_at < $1),
	count(*) FILTER (WHERE verdict = 'down' AND created_at < $1)
FROM mm_tool_feedback
WHERE kind = 'result' AND created_at >= $2 AND created_at < $3
GROUP BY 1`
	feedbackSummaryReasonsSQL = `SELECT coalesce(f.tool, ''), r, count(*)
FROM mm_tool_feedback f, unnest(f.reasons) AS r
WHERE f.kind = 'result' AND f.created_at >= $1 AND f.created_at < $2
GROUP BY 1, 2`
	// feedbackSummaryJobsSQL counts the period's completed jobs of the tools that
	// got answers (mm_conversion_jobs_tool_idx), so the response rate shows.
	feedbackSummaryJobsSQL = `SELECT tool, count(*) FROM mm_conversion_jobs
WHERE tool = ANY ($1::text[]) AND status = 'completed' AND created_at >= $2 AND created_at < $3
GROUP BY tool`
	feedbackSummaryGeneralSQL = `SELECT count(*) FROM mm_tool_feedback WHERE kind = 'general' AND created_at >= $1 AND created_at < $2`
	feedbackSummaryNewSQL     = `SELECT kind, count(*) FROM mm_tool_feedback WHERE status = 'new' GROUP BY kind`
)

// FeedbackSummary aggregates the last `days` days up to now, per tool, against
// the `days` before that. Tools are those with a result answer in the current
// period; new counts are every record still in status 'new', by kind.
func (s *Store) FeedbackSummary(ctx context.Context, days int, now time.Time) (*FeedbackSummary, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	if days <= 0 {
		days = 7
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	now = now.UTC()
	start := now.AddDate(0, 0, -days)
	prevStart := start.AddDate(0, 0, -days)

	rows, err := s.Pool.Query(ctx, feedbackSummaryCountsSQL, start, prevStart, now)
	if err != nil {
		return nil, err
	}
	byTool := map[string]*FeedbackToolCounts{}
	var order []string
	for rows.Next() {
		c := &FeedbackToolCounts{ReasonCounts: map[string]int{}}
		if err := rows.Scan(&c.Tool, &c.Up, &c.Down, &c.Failed, &c.PrevUp, &c.PrevDown); err != nil {
			rows.Close()
			return nil, err
		}
		if c.Up+c.Down+c.Failed == 0 { // only a previous-period answer
			continue
		}
		byTool[c.Tool] = c
		order = append(order, c.Tool)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rr, err := s.Pool.Query(ctx, feedbackSummaryReasonsSQL, start, now)
	if err != nil {
		return nil, err
	}
	for rr.Next() {
		var tool, reason string
		var n int
		if err := rr.Scan(&tool, &reason, &n); err != nil {
			rr.Close()
			return nil, err
		}
		if c := byTool[tool]; c != nil {
			c.ReasonCounts[reason] = n
		}
	}
	rr.Close()
	if err := rr.Err(); err != nil {
		return nil, err
	}
	if len(order) > 0 {
		jr, err := s.Pool.Query(ctx, feedbackSummaryJobsSQL, order, start, now)
		if err != nil {
			return nil, err
		}
		for jr.Next() {
			var tool string
			var n int
			if err := jr.Scan(&tool, &n); err != nil {
				jr.Close()
				return nil, err
			}
			if c := byTool[tool]; c != nil {
				c.JobsCompleted = n
			}
		}
		jr.Close()
		if err := jr.Err(); err != nil {
			return nil, err
		}
	}
	var general int
	if err := s.Pool.QueryRow(ctx, feedbackSummaryGeneralSQL, start, now).Scan(&general); err != nil {
		return nil, err
	}
	counts := make([]FeedbackToolCounts, 0, len(order))
	for _, t := range order {
		counts = append(counts, *byTool[t])
	}
	tools, totals := BuildFeedbackSummary(counts, general)
	out := &FeedbackSummary{Days: days, From: start, To: now, Tools: tools, Totals: totals,
		NewByKind: map[string]int{feedback.KindResult: 0, feedback.KindGeneral: 0}}
	if err := s.groupCounts(ctx, feedbackSummaryNewSQL, func(k string, n int) { out.NewByKind[k] = n }); err != nil {
		return nil, err
	}
	return out, nil
}

// --- account export / delete ---------------------------------------------------

// ExportToolFeedbackForUser lists every record the account authored (guest
// records keyed by a session cannot be attributed and are not listed). A
// binary deployed before the add_tool_feedback migration exports nothing
// rather than failing the export.
func (s *Store) ExportToolFeedbackForUser(ctx context.Context, userID string) ([]ToolFeedback, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var exists bool
	if err := s.Pool.QueryRow(ctx, feedbackTableExistsSQL).Scan(&exists); err != nil {
		return nil, err
	}
	out := []ToolFeedback{}
	if !exists {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx, feedbackExportSQL, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		f, err := scanFeedback(rows)
		if err != nil {
			return out, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

// anonymiseUserFeedback clears the author from their feedback inside the
// account-delete transaction (DeleteUserSettingsAndGrants): user_id, body,
// reply_email and session_id go, the verdicts and reasons stay as counts. The
// table is probed first so a pre-migration binary keeps deleting accounts.
func anonymiseUserFeedback(ctx context.Context, tx reviewDeleteTx, userID string) (int64, error) {
	var exists bool
	if err := tx.QueryRow(ctx, feedbackTableExistsSQL).Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, feedbackAnonymiseUserSQL, userID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
