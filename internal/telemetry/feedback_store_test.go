package telemetry

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrrobotisreal/media_manipulator_api/internal/feedback"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
)

// MM164: SQL pins and the pure rules of the feedback store, plus a real round
// trip when MM_FEEDBACK_TEST_DSN points at a throwaway, migrated database (its
// name must contain _tmp or _it: the test inserts and deletes rows).

func TestFeedbackSQLPins(t *testing.T) {
	if !strings.Contains(feedbackViewerWhere, "COALESCE(user_id::text, session_id) = $2") || !strings.Contains(feedbackViewerWhere, "kind = 'result'") {
		t.Error("the viewer key must match the unique index expression")
	}
	if !strings.Contains(feedbackLockSQL, "FOR UPDATE") {
		t.Error("an upsert locks the viewer's row")
	}
	if !strings.Contains(feedbackInsertSQL, "ON CONFLICT DO NOTHING") {
		t.Error("a racing first answer must not fail the request")
	}
	for _, want := range []string{"user_id = NULL", "body = NULL", "reply_email = NULL", "WHERE user_id = $1::uuid"} {
		if !strings.Contains(feedbackAnonymiseUserSQL, want) {
			t.Errorf("anonymise is missing %q", want)
		}
	}
	if strings.Contains(feedbackAnonymiseUserSQL, "DELETE") {
		t.Error("account delete anonymises; the counts stay")
	}
	if !strings.Contains(feedbackJobRowSQL, "FROM mm_conversion_jobs j WHERE j.job_id = $1::uuid") {
		t.Error("job facts come from mm_conversion_jobs by job_id")
	}
	if !strings.Contains(feedbackSummaryJobsSQL, "status = 'completed'") || !strings.Contains(feedbackSummaryJobsSQL, "mm_conversion_jobs") {
		t.Error("jobs_completed counts completed jobs")
	}
	s := &Store{}
	if _, _, err := s.UpsertJobFeedback(context.Background(), JobFeedbackUpsert{}); err != ErrNoStore {
		t.Errorf("upsert without a pool: %v", err)
	}
	if _, err := s.FeedbackSummary(context.Background(), 7, time.Now()); err != ErrNoStore {
		t.Errorf("summary without a pool: %v", err)
	}
}

// The upsert changing a vote: reasons follow the verdict, text and email are
// kept unless sent, the job facts always come from the server.
func TestMergeJobFeedback(t *testing.T) {
	facts := FeedbackJobFacts{Tool: "ai_remove_background", Mode: "ai", MediaKind: "image", Status: "completed", InputSizeBucket: "<10MB"}
	in := JobFeedbackUpsert{JobID: "j1", SessionID: "sess-1", Verdict: "down", Reasons: []string{"quality"}, SetReasons: true,
		Body: "edges are bad", SetBody: true, ReplyEmail: "a@example.com", SetReplyEmail: true, Surface: "result", Locale: "en",
		Tier: "anonymous", Facts: facts}
	first := MergeJobFeedback(nil, in)
	if first.Kind != "result" || first.SessionID != "sess-1" || first.UserID != "" || first.Status != "new" ||
		strings.Join(first.Reasons, ",") != "quality" || first.Body != "edges are bad" || first.ReplyEmail != "a@example.com" ||
		first.Tool != "ai_remove_background" || first.JobStatus != "completed" {
		t.Fatalf("first = %+v", first)
	}
	first.Status = "read"

	// Switch to up without reasons: the down's reasons go, the note stays.
	up := MergeJobFeedback(&first, JobFeedbackUpsert{JobID: "j1", SessionID: "sess-1", Verdict: "up", Surface: "result", Locale: "en", Tier: "anonymous", Facts: facts})
	if up.Verdict != "up" || len(up.Reasons) != 0 || up.Reasons == nil || up.Body != "edges are bad" || up.Status != "read" {
		t.Fatalf("up = %+v", up)
	}
	// Same verdict, reasons omitted: kept.
	again := MergeJobFeedback(&first, JobFeedbackUpsert{JobID: "j1", SessionID: "sess-1", Verdict: "down", Surface: "result", Locale: "en", Tier: "anonymous", Facts: facts})
	if strings.Join(again.Reasons, ",") != "quality" {
		t.Fatalf("again = %+v", again)
	}
	// Body sent empty clears it.
	cleared := MergeJobFeedback(&first, JobFeedbackUpsert{JobID: "j1", SessionID: "sess-1", Verdict: "down", SetBody: true, Surface: "result", Locale: "en", Tier: "anonymous", Facts: facts})
	if cleared.Body != "" || cleared.HasLink {
		t.Fatalf("cleared = %+v", cleared)
	}
	// Text added to a bare record: back to new for the inbox.
	bare := first
	bare.Body = ""
	added := MergeJobFeedback(&bare, JobFeedbackUpsert{JobID: "j1", SessionID: "sess-1", Verdict: "down", Body: "see www.example.com", SetBody: true, Surface: "result", Locale: "en", Tier: "anonymous", Facts: facts})
	if added.Status != "new" || !added.HasLink {
		t.Fatalf("added = %+v", added)
	}
	// A signed-in viewer never keeps a reply email and has no session.
	signed := MergeJobFeedback(nil, JobFeedbackUpsert{JobID: "j1", UserID: "u1", SessionID: "sess-1", Verdict: "up", ReplyEmail: "x@example.com", SetReplyEmail: true, Surface: "result", Locale: "en", Tier: "free", Facts: facts})
	if signed.UserID != "u1" || signed.SessionID != "" || signed.ReplyEmail != "" {
		t.Fatalf("signed = %+v", signed)
	}
}

func TestFeedbackOutboxEvent(t *testing.T) {
	f := &ToolFeedback{Kind: "result", Verdict: "down", Tool: "convert", Reasons: []string{"quality", "too_slow"}, Body: "secret words",
		ReplyEmail: "a@example.com", SessionID: "sess", UserID: uuid.NewString(), Tier: "free", JobID: uuid.NewString()}
	ev, ok := feedbackOutboxEvent(true, false, f)
	if !ok || ev.Type != notifyoutbox.TypeToolFeedbackReceived {
		t.Fatalf("down with text: %+v %v", ev, ok)
	}
	want := notifyoutbox.ToolFeedbackReceivedPayload{Kind: "result", Verdict: "down", Tool: "convert", ReasonsCount: 2, HasText: true, Tier: "free"}
	if ev.Payload.(notifyoutbox.ToolFeedbackReceivedPayload) != want {
		t.Errorf("payload = %+v", ev.Payload)
	}
	if _, ok := feedbackOutboxEvent(true, false, &ToolFeedback{Kind: "result", Verdict: "up", Tier: "free"}); ok {
		t.Error("a quiet up never writes a row")
	}
	if _, ok := feedbackOutboxEvent(true, false, &ToolFeedback{Kind: "result", Verdict: "failed", Tier: "anonymous"}); !ok {
		t.Error("a failure report always writes a row")
	}
	gen, ok := feedbackOutboxEvent(true, false, &ToolFeedback{Kind: "general", GeneralKind: "idea", Body: "batch mode", Tier: "anonymous", Reasons: []string{}})
	if !ok || gen.Payload.(notifyoutbox.ToolFeedbackReceivedPayload) != (notifyoutbox.ToolFeedbackReceivedPayload{Kind: "general", Verdict: "idea", HasText: true, Tier: "anonymous"}) {
		t.Errorf("general payload carries its kind in verdict (MM165 title): %+v", gen.Payload)
	}
	if _, ok := feedbackOutboxEvent(false, true, f); ok {
		t.Error("editing existing text writes no second row")
	}
}

// Summary maths: down_rate, previous period, jobs_completed, totals.
func TestBuildFeedbackSummary(t *testing.T) {
	tools, tot := BuildFeedbackSummary([]FeedbackToolCounts{
		{Tool: "convert", Up: 6, Down: 2, Failed: 1, PrevUp: 1, PrevDown: 1, ReasonCounts: map[string]int{"quality": 2, "too_slow": 1}, JobsCompleted: 40},
		{Tool: "ai_remove_background", Up: 0, Down: 0, Failed: 3, ReasonCounts: map[string]int{"failed_on_file": 3}, JobsCompleted: 5},
	}, 4)
	if len(tools) != 2 || tools[0].Tool != "ai_remove_background" {
		t.Fatalf("tools sorted by name: %+v", tools)
	}
	c := tools[1]
	if c.DownRate == nil || *c.DownRate != 0.25 || c.PrevDownRate == nil || *c.PrevDownRate != 0.5 || c.JobsCompleted != 40 ||
		len(c.TopReasons) != 2 || c.TopReasons[0].Reason != "quality" || c.FailedReported != 1 {
		t.Fatalf("convert = %+v", c)
	}
	if a := tools[0]; a.DownRate != nil || a.PrevDownRate != nil || a.FailedReported != 3 {
		t.Fatalf("failures only: %+v", a)
	}
	if tot.Up != 6 || tot.Down != 2 || tot.FailedReported != 4 || tot.JobsCompleted != 45 || tot.General != 4 ||
		*tot.DownRate != 0.25 || *tot.PrevDownRate != 0.5 {
		t.Fatalf("totals = %+v", tot)
	}
}

func TestFeedbackStorePostgres(t *testing.T) {
	dsn := os.Getenv("MM_FEEDBACK_TEST_DSN")
	if dsn == "" {
		t.Skip("MM_FEEDBACK_TEST_DSN not set; the real SQL is not exercised")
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
	user := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO mm_users (id, firebase_uid, email, created_at) VALUES ($1::uuid, $2, $3, now())`, user, "fb-"+user, user+"@example.com"); err != nil {
		t.Fatal(err)
	}
	tool := "fbtest_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	var jobs []string
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM mm_tool_feedback WHERE tool = $1 OR user_id = $2::uuid OR job_id = ANY($3::text[])`, tool, user, jobs)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_conversion_jobs WHERE job_id = ANY($1::uuid[])`, jobs)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_users WHERE id = $1::uuid`, user)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_notify_outbox WHERE type = 'tool_feedback_received'`)
	}()
	newJob := func(status, created string, uid any, errMsg string) string {
		id := uuid.NewString()
		jobs = append(jobs, id)
		if _, err := pool.Exec(ctx, `INSERT INTO mm_conversion_jobs (job_id, status, tool, mode, media_kind, user_id, duration_ms, error_message, created_at, updated_at)
			VALUES ($1::uuid, $2, $3, 'm', 'image', $4::uuid, 1500, NULLIF($5, ''), `+created+`, `+created+`)`, id, status, tool, uid, errMsg); err != nil {
			t.Fatal(err)
		}
		return id
	}
	outbox := func() int {
		var n int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM mm_notify_outbox WHERE type = 'tool_feedback_received'`).Scan(&n)
		return n
	}
	before := outbox()

	jUser := newJob("completed", "now() - interval '1 day'", user, "")
	jGuest := newJob("completed", "now() - interval '1 day'", nil, "")
	jFail := newJob("failed", "now() - interval '1 day'", nil, "ffmpeg: Invalid data found when processing input")
	newJob("completed", "now() - interval '2 days'", nil, "") // a completed job nobody answered
	jOld := newJob("completed", "now() - interval '10 days'", nil, "")

	row, ok, err := s.FeedbackJobRow(ctx, jFail)
	if err != nil || !ok || row.Status != "failed" || row.Tool != tool || row.ErrorMessage == "" || row.DurationMS == nil {
		t.Fatalf("job row: %+v %v %v", row, ok, err)
	}
	if _, ok, _ := s.FeedbackJobRow(ctx, "not-a-uuid"); ok {
		t.Fatal("a non-uuid job is not found")
	}
	facts := func(id, status string) FeedbackJobFacts {
		r, _, _ := s.FeedbackJobRow(ctx, id)
		return FeedbackJobFacts{Tool: r.Tool, Mode: r.Mode, MediaKind: r.MediaKind, Status: status, DurationMS: r.DurationMS,
			ErrorCode: feedback.ErrorCode(status, r.ErrorMessage)}
	}

	// A quiet up (no outbox), then a change to down with text (one outbox row).
	in := JobFeedbackUpsert{JobID: jUser, UserID: user, Verdict: "up", Surface: "result", Locale: "en", Tier: "free", Facts: facts(jUser, "completed")}
	f1, created, err := s.UpsertJobFeedback(ctx, in)
	if err != nil || !created || f1.Verdict != "up" || f1.UserID != user || outbox() != before {
		t.Fatalf("up: %+v %v %v outbox %d", f1, created, err, outbox()-before)
	}
	in.Verdict, in.Reasons, in.SetReasons, in.Body, in.SetBody = "down", []string{"quality"}, true, "jagged edges", true
	f2, created, err := s.UpsertJobFeedback(ctx, in)
	if err != nil || created || f2.ID != f1.ID || f2.Verdict != "down" || f2.Body != "jagged edges" || outbox() != before+1 {
		t.Fatalf("change: %+v %v %v outbox %d", f2, created, err, outbox()-before)
	}
	// Editing the text again writes no second row.
	in.Body = "jagged edges everywhere"
	if _, _, err := s.UpsertJobFeedback(ctx, in); err != nil || outbox() != before+1 {
		t.Fatalf("edit: %v outbox %d", err, outbox()-before)
	}
	if got, err := s.JobFeedbackFor(ctx, jUser, user, ""); err != nil || got == nil || got.ID != f1.ID {
		t.Fatalf("read back: %+v %v", got, err)
	}
	if got, _ := s.JobFeedbackFor(ctx, jUser, "", "someone-else"); got != nil {
		t.Fatal("another viewer sees nothing")
	}

	// Guest answers on the same job from two sessions are two records.
	g := JobFeedbackUpsert{JobID: jGuest, SessionID: "sess-a", Verdict: "up", Surface: "result", Locale: "de", Tier: "anonymous", Facts: facts(jGuest, "completed")}
	if _, created, err := s.UpsertJobFeedback(ctx, g); err != nil || !created {
		t.Fatal(err)
	}
	g.SessionID = "sess-b"
	g.Verdict = "down"
	g.Reasons, g.SetReasons = []string{"too_slow"}, true
	if _, created, err := s.UpsertJobFeedback(ctx, g); err != nil || !created {
		t.Fatal(err)
	}
	// A failure report writes the outbox row even without text.
	fr := JobFeedbackUpsert{JobID: jFail, SessionID: "sess-a", Verdict: "failed", Reasons: []string{"failed_on_file"}, SetReasons: true,
		ReplyEmail: "guest@example.com", SetReplyEmail: true, Surface: "failed", Locale: "en", Tier: "anonymous", Facts: facts(jFail, "failed")}
	ff, _, err := s.UpsertJobFeedback(ctx, fr)
	if err != nil || ff.JobErrorCode != "corrupt_input" || ff.ReplyEmail != "guest@example.com" || outbox() != before+2 {
		t.Fatalf("failed: %+v %v outbox %d", ff, err, outbox()-before)
	}
	// Previous period: one up and one down 10 days ago.
	for i, v := range []string{"up", "down"} {
		if _, err := pool.Exec(ctx, `INSERT INTO mm_tool_feedback (kind, verdict, reasons, job_id, tool, surface, session_id, tier, locale, created_at)
			VALUES ('result', $1, '{}', $2, $3, 'result', $4, 'anonymous', 'en', now() - interval '10 days')`, v, jOld, tool, "old-"+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}

	// General box: always an outbox row.
	gen, err := s.InsertGeneralFeedback(ctx, GeneralFeedbackInsert{GeneralKind: "idea", Body: "Add a batch mode please", PagePath: "/tools/convert",
		Surface: "footer", SessionID: "sess-a", Tier: "anonymous", Locale: "en", ReplyEmail: "guest@example.com"})
	if err != nil || gen.Kind != "general" || gen.Verdict != "" || outbox() != before+3 {
		t.Fatalf("general: %+v %v outbox %d", gen, err, outbox()-before)
	}

	// Summary over 7 days.
	sum, err := s.FeedbackSummary(ctx, 7, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var mine *FeedbackToolSummary
	for i := range sum.Tools {
		if sum.Tools[i].Tool == tool {
			mine = &sum.Tools[i]
		}
	}
	if mine == nil || mine.Up != 1 || mine.Down != 2 || mine.FailedReported != 1 || mine.JobsCompleted != 3 ||
		mine.DownRate == nil || *mine.DownRate < 0.66 || *mine.DownRate > 0.67 || mine.PrevDownRate == nil || *mine.PrevDownRate != 0.5 {
		t.Fatalf("summary row = %+v", mine)
	}
	if len(mine.TopReasons) != 3 {
		t.Errorf("top reasons = %+v", mine.TopReasons)
	}
	if sum.NewByKind["general"] < 1 || sum.NewByKind["result"] < 4 {
		t.Errorf("new by kind = %v", sum.NewByKind)
	}

	// Admin list filters and keyset; patch.
	yes := true
	list, err := s.AdminListFeedback(ctx, FeedbackFilter{Tool: tool, HasText: &yes, Limit: 10}, nil)
	if err != nil || len(list) != 1 || list[0].AuthorEmail != user+"@example.com" {
		t.Fatalf("has_text list: %+v %v", list, err)
	}
	list, err = s.AdminListFeedback(ctx, FeedbackFilter{Tool: tool, Reason: "failed_on_file", Limit: 10}, nil)
	if err != nil || len(list) != 1 || list[0].ID != ff.ID || list[0].AuthorEmail != "" {
		t.Fatalf("reason list: %+v %v", list, err)
	}
	page1, _ := s.AdminListFeedback(ctx, FeedbackFilter{Tool: tool, Limit: 2}, nil)
	page2, _ := s.AdminListFeedback(ctx, FeedbackFilter{Tool: tool, Limit: 10}, &FeedbackCursor{CreatedAt: page1[1].CreatedAt, ID: page1[1].ID})
	if len(page1) != 2 || len(page2) != 4 {
		t.Fatalf("keyset: %d then %d", len(page1), len(page2))
	}
	st := "actioned"
	p, err := s.AdminPatchFeedback(ctx, ff.ID, FeedbackPatch{Status: &st, SetNote: true, AdminNote: "fixed the decoder"})
	if err != nil || p.Status != "actioned" || p.AdminNote != "fixed the decoder" {
		t.Fatalf("patch: %+v %v", p, err)
	}
	if _, err := s.AdminPatchFeedback(ctx, uuid.NewString(), FeedbackPatch{Status: &st}); !errors.Is(err, ErrFeedbackNotFound) {
		t.Fatalf("patch missing: %v", err)
	}

	// Retention: back-date the guest failure report past 2 years and purge.
	if _, err := pool.Exec(ctx, `UPDATE mm_tool_feedback SET created_at = now() - interval '25 months', body = 'old note' WHERE id = $1::uuid`, ff.ID); err != nil {
		t.Fatal(err)
	}
	n, err := s.PurgeBatch(ctx, PurgeToolFeedbackText, time.Now().AddDate(-2, 0, 0), 1000, false)
	if err != nil || n < 1 {
		t.Fatalf("purge: %d %v", n, err)
	}
	var body, email, sess *string
	var verdict string
	_ = pool.QueryRow(ctx, `SELECT body, reply_email, session_id, verdict FROM mm_tool_feedback WHERE id = $1::uuid`, ff.ID).Scan(&body, &email, &sess, &verdict)
	if body != nil || email != nil || sess != nil || verdict != "failed" {
		t.Fatalf("after purge: %v %v %v %s", body, email, sess, verdict)
	}
	if n, _ := s.PurgeBatch(ctx, PurgeToolFeedbackText, time.Now().AddDate(-2, 0, 0), 1000, true); n != 0 {
		t.Errorf("a repeat finds nothing, got %d", n)
	}

	// Export, then account delete anonymises (the counts survive).
	exp, err := s.ExportToolFeedbackForUser(ctx, user)
	if err != nil || len(exp) != 1 || exp[0].Body != "jagged edges everywhere" {
		t.Fatalf("export: %+v %v", exp, err)
	}
	if _, _, err := s.DeleteUserSettingsAndGrants(ctx, user); err != nil {
		t.Fatal(err)
	}
	if exp, _ := s.ExportToolFeedbackForUser(ctx, user); len(exp) != 0 {
		t.Fatalf("after delete the account has no feedback: %+v", exp)
	}
	var cnt int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM mm_tool_feedback WHERE id = $1::uuid AND user_id IS NULL AND body IS NULL AND verdict = 'down'`, f1.ID).Scan(&cnt)
	if cnt != 1 {
		t.Fatal("the anonymised row stays as a count")
	}
}

// A binary deployed before 20261201001_add_tool_feedback runs must keep account
// export and deletion working (MM_FEEDBACK_PREMIGRATION_TEST_DSN: a throwaway
// database migrated up to, but not including, add_tool_feedback).
func TestFeedbackHooksBeforeMigration(t *testing.T) {
	dsn := os.Getenv("MM_FEEDBACK_PREMIGRATION_TEST_DSN")
	if dsn == "" {
		t.Skip("MM_FEEDBACK_PREMIGRATION_TEST_DSN not set")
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
	if exp, err := s.ExportToolFeedbackForUser(ctx, u); err != nil || len(exp) != 0 {
		t.Fatalf("export before migration: %+v %v", exp, err)
	}
	if _, _, err := s.DeleteUserSettingsAndGrants(ctx, u); err != nil {
		t.Fatalf("account delete before migration: %v", err)
	}
}
