package telemetry

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
	"github.com/mrrobotisreal/media_manipulator_api/internal/reviews"
)

// MM149: SQL pins for the review store, the pure moderation rules, and a real
// round trip when MM_REVIEWS_TEST_DSN points at a throwaway, migrated database
// (its name must end in _tmp or _it: the test inserts and deletes rows).
func TestReviewSQLPins(t *testing.T) {
	if !strings.Contains(reviewFeaturedSQL, reviewPublicWhere) || !strings.Contains(reviewFeaturedCountSQL, reviewPublicWhere) {
		t.Error("the public read must use the public predicate")
	}
	for _, want := range []string{"status = 'approved'", "featured", "NOT is_staff", "deleted_at IS NULL"} {
		if !strings.Contains(reviewPublicWhere, want) {
			t.Errorf("public predicate is missing %q", want)
		}
	}
	for _, want := range []string{"featured = false", "featured_rank = NULL", "reject_reason = NULL", "edited_at = now()", "(xmax = 0)", "WHERE deleted_at IS NULL DO UPDATE"} {
		if !strings.Contains(reviewUpsertSQL, want) {
			t.Errorf("upsert is missing %q", want)
		}
	}
	if strings.Contains(reviewUpsertSQL, "tier_at_submit = EXCLUDED") {
		t.Error("an edit keeps the plan at the time of the review")
	}
	if !strings.Contains(reviewQualificationSQL, "WHERE user_id = $1::uuid") || strings.Count(reviewQualificationSQL, "FROM ") != 1 {
		t.Error("qualification is one query over mm_conversion_jobs by user_id")
	}
	if !strings.Contains(promptStateForUpdate, "FOR UPDATE") {
		t.Error("prompt events lock the state row")
	}
	s := &Store{}
	if _, _, err := s.UpsertReview(context.Background(), ReviewUpsert{}); err != ErrNoStore {
		t.Errorf("upsert without a pool: %v", err)
	}
	if _, _, err := s.FeaturedReviews(context.Background(), "en", 1); err != ErrNoStore {
		t.Errorf("featured without a pool: %v", err)
	}
}

func TestReviewStatusFor(t *testing.T) {
	if ReviewStatusFor(true, "a body") != ReviewPending || ReviewStatusFor(false, "a body") != ReviewPrivate || ReviewStatusFor(true, "") != ReviewPrivate {
		t.Fatal("status: pending only with consent and a body")
	}
}

// The outbox row is written on create only and carries no text or identity.
func TestReviewOutboxEventOnCreateOnly(t *testing.T) {
	r := &Review{ID: uuid.NewString(), UserID: uuid.NewString(), Rating: 4, Body: "secret words", Locale: "de",
		Tool: "caption_translator", JobID: "job-1", DisplayName: "Mitch W.", TierAtSubmit: "pro", ConsentPublic: true}
	if _, ok := reviewOutboxEvent(false, r); ok {
		t.Fatal("an edit must not write review_submitted")
	}
	ev, ok := reviewOutboxEvent(true, r)
	if !ok || ev.Type != notifyoutbox.TypeReviewSubmitted {
		t.Fatalf("create: %+v %v", ev, ok)
	}
	want := notifyoutbox.ReviewSubmittedPayload{Rating: 4, HasText: true, ConsentPublic: true, Locale: "de", Tool: "caption_translator", Tier: "pro"}
	if ev.Payload.(notifyoutbox.ReviewSubmittedPayload) != want {
		t.Errorf("payload = %+v", ev.Payload)
	}
}

// fakeSP is a savepoint whose insert fails or succeeds.
type fakeSP struct {
	err                  error
	committed, rolledBak bool
	sql                  []string
}

func (f *fakeSP) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.sql = append(f.sql, sql)
	return pgconn.CommandTag{}, f.err
}
func (f *fakeSP) QueryRow(context.Context, string, ...any) pgx.Row { return nil }
func (f *fakeSP) Commit(context.Context) error                     { f.committed = true; return nil }
func (f *fakeSP) Rollback(context.Context) error                   { f.rolledBak = true; return nil }

func TestReviewOutboxSavepoint(t *testing.T) {
	ev, _ := reviewOutboxEvent(true, &Review{Rating: 5, Locale: "en", TierAtSubmit: "free"})
	ok := &fakeSP{}
	if err := insertOutboxUnderSavepoint(context.Background(), func(context.Context) (savepointTx, error) { return ok, nil }, ev); err != nil || !ok.committed || len(ok.sql) != 1 || !strings.Contains(ok.sql[0], "mm_notify_outbox") {
		t.Fatalf("insert: %v %+v", err, ok)
	}
	bad := &fakeSP{err: errors.New("boom")}
	if err := insertOutboxUnderSavepoint(context.Background(), func(context.Context) (savepointTx, error) { return bad, nil }, ev); err == nil || !bad.rolledBak || bad.committed {
		t.Fatalf("a failed insert rolls back to the savepoint: %v %+v", err, bad)
	}
}

func TestApplyReviewPatch(t *testing.T) {
	pending := Review{Status: ReviewPending, ConsentPublic: true, Body: "a real body of text", Locale: "en"}
	s := func(v string) *string { return &v }
	b := func(v bool) *bool { return &v }
	rank := 2
	cases := []struct {
		name string
		cur  Review
		p    ReviewPatch
		err  error
		chk  func(Review) bool
	}{
		{"approve", pending, ReviewPatch{Status: s(ReviewApproved)}, nil, func(r Review) bool { return r.Status == ReviewApproved && !r.Featured }},
		{"approve and feature in one go", pending, ReviewPatch{Status: s(ReviewApproved), Featured: b(true), SetRank: true, FeaturedRank: &rank}, nil,
			func(r Review) bool { return r.Featured && r.FeaturedRank != nil && *r.FeaturedRank == 2 }},
		{"feature a pending review", pending, ReviewPatch{Featured: b(true)}, ErrReviewFeaturedNeedsApproved, nil},
		{"reject without a reason", pending, ReviewPatch{Status: s(ReviewRejected)}, ErrReviewRejectNeedsReason, nil},
		{"reject with a bad reason", pending, ReviewPatch{Status: s(ReviewRejected), RejectReason: s("ugly")}, ErrReviewRejectNeedsReason, nil},
		{"reject with a reason", pending, ReviewPatch{Status: s(ReviewRejected), RejectReason: s("spam")}, nil, func(r Review) bool { return r.RejectReason == "spam" }},
		{"approving clears the reason", Review{Status: ReviewRejected, RejectReason: "spam", ConsentPublic: true, Body: "x"}, ReviewPatch{Status: s(ReviewApproved)}, nil,
			func(r Review) bool { return r.RejectReason == "" }},
		{"private feedback cannot be approved", Review{Status: ReviewPrivate, ConsentPublic: false, Body: "x"}, ReviewPatch{Status: s(ReviewApproved)}, ErrReviewNotPublishable, nil},
		{"star-only cannot be approved", Review{Status: ReviewPrivate, ConsentPublic: true}, ReviewPatch{Status: s(ReviewApproved)}, ErrReviewNotPublishable, nil},
		{"admin cannot set private", pending, ReviewPatch{Status: s(ReviewPrivate)}, ErrReviewBadStatus, nil},
		{"unapproving unfeatures", Review{Status: ReviewApproved, Featured: true, FeaturedRank: &rank, ConsentPublic: true, Body: "x"}, ReviewPatch{Status: s(ReviewPending)}, nil,
			func(r Review) bool { return !r.Featured && r.FeaturedRank == nil }},
		{"unfeature clears rank", Review{Status: ReviewApproved, Featured: true, FeaturedRank: &rank}, ReviewPatch{Featured: b(false)}, nil,
			func(r Review) bool { return !r.Featured && r.FeaturedRank == nil }},
		{"locale fix", pending, ReviewPatch{Locale: s("pt-br")}, nil, func(r Review) bool { return r.Locale == "pt-br" && r.Status == ReviewPending }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ApplyReviewPatch(tc.cur, tc.p)
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if tc.chk != nil && !tc.chk(got) {
				t.Errorf("result = %+v", got)
			}
		})
	}
}

func TestReviewStorePostgres(t *testing.T) {
	dsn := os.Getenv("MM_REVIEWS_TEST_DSN")
	if dsn == "" {
		t.Skip("MM_REVIEWS_TEST_DSN not set; the real SQL is not exercised")
	}
	if !strings.Contains(dsn, "_tmp") && !strings.Contains(dsn, "_it") {
		t.Fatal("refusing a DSN that is not a throwaway (_tmp / _it) database")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := &Store{Pool: pool, WriteTimeout: 5 * time.Second}
	a, b := uuid.NewString(), uuid.NewString()
	for _, u := range []string{a, b} {
		if _, err := pool.Exec(ctx, `INSERT INTO mm_users (id, firebase_uid, email, created_at) VALUES ($1::uuid, $2, $3, now() - interval '5 days')`, u, "fb-"+u, u+"@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM mm_conversion_jobs WHERE user_id = ANY($1::uuid[])`, []string{a, b})
		_, _ = pool.Exec(ctx, `DELETE FROM mm_users WHERE id = ANY($1::uuid[])`, []string{a, b})
		_, _ = pool.Exec(ctx, `DELETE FROM mm_notify_outbox WHERE type = 'review_submitted'`)
	}()

	// Qualification: 3 completed on 2 UTC days and one failure.
	for i, j := range []struct{ status, at string }{{"completed", "now() - interval '3 days'"}, {"completed", "now() - interval '3 days'"}, {"completed", "now() - interval '1 day'"}, {"failed", "now() - interval '10 minutes'"}} {
		if _, err := pool.Exec(ctx, `INSERT INTO mm_conversion_jobs (job_id, status, user_id, created_at, updated_at, completed_at) VALUES ($1::uuid, $2, $3::uuid, `+j.at+`, `+j.at+`, `+j.at+`)`, uuid.NewString(), j.status, a); err != nil {
			t.Fatalf("job %d: %v", i, err)
		}
	}
	q, err := s.ReviewQualification(ctx, a)
	if err != nil || q.CompletedJobs != 3 || q.DistinctDays != 2 || q.LastFailureAt == nil {
		t.Fatalf("qualification = %+v %v", q, err)
	}

	// Prompt ladder: shown, a second shown within 12 h is a no-op, not now.
	now := time.Now().UTC()
	st, changed, err := s.ApplyPromptEvent(ctx, a, reviews.ActionShown, reviews.SurfaceResult, now)
	if err != nil || !changed || st.Shows != 1 {
		t.Fatalf("shown: %+v %v %v", st, changed, err)
	}
	if st, changed, _ = s.ApplyPromptEvent(ctx, a, reviews.ActionShown, reviews.SurfaceResult, now.Add(time.Hour)); changed || st.Shows != 1 {
		t.Fatalf("second shown within 12 h: %+v %v", st, changed)
	}
	if _, _, err = s.ApplyPromptEvent(ctx, a, reviews.ActionNotNow, reviews.SurfaceResult, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.PromptState(ctx, a); got.Shows != 1 || got.LastAction != reviews.ActionNotNow || got.NextEligibleAt == nil {
		t.Fatalf("after not now: %+v", got)
	}

	// Create writes one outbox row; an edit writes none and resets moderation.
	countOutbox := func() int {
		var n int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM mm_notify_outbox WHERE type = 'review_submitted'`).Scan(&n)
		return n
	}
	before := countOutbox()
	in := ReviewUpsert{UserID: a, Rating: 4, Body: "Works great for subtitles every week", Locale: "de", Tool: "caption_translator",
		DisplayMode: "name_initial", DisplayName: "Ann B.", TierAtSubmit: "free", ConsentPublic: true, Source: "result"}
	r, created, err := s.UpsertReview(ctx, in)
	if err != nil || !created || r.Status != ReviewPending || countOutbox() != before+1 {
		t.Fatalf("create: %+v %v %v outbox %d", r, created, err, countOutbox()-before)
	}
	if st, _ := s.PromptState(ctx, a); st.LastAction != reviews.ActionSubmitted {
		t.Errorf("prompt state after submit: %+v", st)
	}
	rank := 1
	if _, err := s.AdminPatchReview(ctx, r.ID, ReviewPatch{Featured: boolPtr(true)}, "admin@example.com"); !errors.Is(err, ErrReviewFeaturedNeedsApproved) {
		t.Fatalf("feature a pending review: %v", err)
	}
	m, err := s.AdminPatchReview(ctx, r.ID, ReviewPatch{Status: strPtr(ReviewApproved), Featured: boolPtr(true), SetRank: true, FeaturedRank: &rank}, "admin@example.com")
	if err != nil || !m.Featured || m.ModeratedBy != "admin@example.com" || m.ModeratedAt == nil {
		t.Fatalf("approve+feature: %+v %v", m, err)
	}
	pub, total, err := s.FeaturedReviews(ctx, "de", 10)
	if err != nil || total < 1 || len(pub) < 1 || pub[0].ID != r.ID {
		t.Fatalf("featured: %d %d %v", len(pub), total, err)
	}
	in.Body, in.TierAtSubmit = "", "pro"
	e, created, err := s.UpsertReview(ctx, in)
	if err != nil || created || e.ID != r.ID || e.Status != ReviewPrivate || e.Featured || e.FeaturedRank != nil || e.EditedAt == nil || e.TierAtSubmit != "free" {
		t.Fatalf("edit: %+v %v %v", e, created, err)
	}
	if countOutbox() != before+1 {
		t.Error("an edit must not write review_submitted")
	}
	if _, err := s.AdminPatchReview(ctx, r.ID, ReviewPatch{Status: strPtr(ReviewApproved)}, "admin@example.com"); !errors.Is(err, ErrReviewNotPublishable) {
		t.Errorf("approving private feedback: %v", err)
	}

	// Admin list, summary.
	list, err := s.AdminListReviews(ctx, ReviewFilter{Limit: 10}, nil)
	found := false
	for _, x := range list {
		if x.ID == r.ID && x.AuthorEmail == a+"@example.com" && x.AuthorCompletedJobs == 3 {
			found = true
		}
	}
	if err != nil || !found {
		t.Fatalf("admin list: %v %+v", err, list)
	}
	if page, err := s.AdminListReviews(ctx, ReviewFilter{Limit: 10}, &ReviewCursor{CreatedAt: list[len(list)-1].CreatedAt, ID: list[len(list)-1].ID}); err != nil || len(page) > len(list) {
		t.Fatalf("second page: %v", err)
	}
	if sum, err := s.ReviewSummary(ctx, 3); err != nil || sum.CountsByStatus[ReviewPrivate] < 1 || sum.ShownTotal < 1 {
		t.Fatalf("summary: %+v %v", sum, err)
	}

	// Soft delete frees the slot; a new review is a create again.
	if ok, err := s.SoftDeleteReview(ctx, a); err != nil || !ok {
		t.Fatalf("soft delete: %v", err)
	}
	if got, _ := s.ReviewForUser(ctx, a); got != nil {
		t.Fatal("deleted review still live")
	}
	in.Body = "Second review after deleting the first one"
	if _, created, err := s.UpsertReview(ctx, in); err != nil || !created {
		t.Fatalf("recreate: %v %v", created, err)
	}

	// Export lists both rows and the state; account delete removes everything.
	exp, err := s.ExportReviewsForUser(ctx, a)
	if err != nil || len(exp.Reviews) != 2 || exp.Prompt.LastAction != reviews.ActionSubmitted {
		t.Fatalf("export: %+v %v", exp, err)
	}
	if _, _, err := s.DeleteUserSettingsAndGrants(ctx, a); err != nil {
		t.Fatal(err)
	}
	if exp, _ := s.ExportReviewsForUser(ctx, a); len(exp.Reviews) != 0 || exp.Prompt.Shows != 0 {
		t.Fatalf("after account delete: %+v", exp)
	}
}

func boolPtr(b bool) *bool    { return &b }
func strPtr(s string) *string { return &s }

// A binary deployed before 20261129001_add_reviews runs must keep account
// export and account deletion working (MM_REVIEWS_PREMIGRATION_TEST_DSN: a
// throwaway database migrated up to, but not including, add_reviews).
func TestReviewHooksBeforeMigration(t *testing.T) {
	dsn := os.Getenv("MM_REVIEWS_PREMIGRATION_TEST_DSN")
	if dsn == "" {
		t.Skip("MM_REVIEWS_PREMIGRATION_TEST_DSN not set")
	}
	if !strings.Contains(dsn, "_tmp") && !strings.Contains(dsn, "_it") {
		t.Fatal("refusing a DSN that is not a throwaway (_tmp / _it) database")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := &Store{Pool: pool, WriteTimeout: 5 * time.Second}
	u := uuid.NewString()
	if exp, err := s.ExportReviewsForUser(ctx, u); err != nil || len(exp.Reviews) != 0 {
		t.Fatalf("export before migration: %+v %v", exp, err)
	}
	if _, _, err := s.DeleteUserSettingsAndGrants(ctx, u); err != nil {
		t.Fatalf("account delete before migration: %v", err)
	}
}
