package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/feedback"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// fakeFeedbackStore mirrors telemetry/feedback_store.go (the real SQL runs in
// TestFeedbackStorePostgres): records keyed by job + viewer, MergeJobFeedback
// for the upsert, and the outbox rule.
type fakeFeedbackStore struct {
	mu      sync.Mutex
	records map[string]telemetry.JobRecord // job id -> owners
	rows    map[string]telemetry.FeedbackJobRow
	saved   []*telemetry.ToolFeedback
	outbox  []any
	lastSum int
}

func newFakeFeedbackStore() *fakeFeedbackStore {
	return &fakeFeedbackStore{records: map[string]telemetry.JobRecord{}, rows: map[string]telemetry.FeedbackJobRow{}}
}

func (f *fakeFeedbackStore) JobRecord(_ context.Context, id string) (telemetry.JobRecord, error) {
	return f.records[id], nil
}

func (f *fakeFeedbackStore) FeedbackJobRow(_ context.Context, id string) (telemetry.FeedbackJobRow, bool, error) {
	r, ok := f.rows[id]
	return r, ok, nil
}

func viewerKey(userID, session string) string {
	if userID != "" {
		return userID
	}
	return session
}

func (f *fakeFeedbackStore) find(jobID, key string) *telemetry.ToolFeedback {
	for _, r := range f.saved {
		if r.Kind == feedback.KindResult && r.JobID == jobID && viewerKey(r.UserID, r.SessionID) == key {
			return r
		}
	}
	return nil
}

func (f *fakeFeedbackStore) JobFeedbackFor(_ context.Context, jobID, userID, session string) (*telemetry.ToolFeedback, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.find(jobID, viewerKey(userID, session)); r != nil {
		cp := *r
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeFeedbackStore) UpsertJobFeedback(_ context.Context, in telemetry.JobFeedbackUpsert) (*telemetry.ToolFeedback, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prev := f.find(in.JobID, viewerKey(in.UserID, in.SessionID))
	next := telemetry.MergeJobFeedback(prev, in)
	created, prevText := prev == nil, prev != nil && prev.Body != ""
	if created {
		next.ID, next.CreatedAt = uuid.NewString(), revT0
		f.saved = append(f.saved, &next)
	} else {
		*prev = next
	}
	if feedback.ShouldNotify(created, prevText, next.Body != "", next.Verdict) {
		f.outbox = append(f.outbox, next.Verdict)
	}
	cp := next
	return &cp, created, nil
}

func (f *fakeFeedbackStore) InsertGeneralFeedback(_ context.Context, in telemetry.GeneralFeedbackInsert) (*telemetry.ToolFeedback, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := &telemetry.ToolFeedback{ID: uuid.NewString(), Kind: feedback.KindGeneral, GeneralKind: in.GeneralKind, Body: in.Body,
		ReplyEmail: in.ReplyEmail, PagePath: in.PagePath, Surface: in.Surface, UserID: in.UserID, SessionID: in.SessionID,
		Tier: in.Tier, Locale: in.Locale, Status: feedback.StatusNew, HasLink: in.HasLink, Reasons: []string{}}
	f.saved = append(f.saved, r)
	f.outbox = append(f.outbox, "general")
	return r, nil
}

func (f *fakeFeedbackStore) AdminListFeedback(_ context.Context, fl telemetry.FeedbackFilter, _ *telemetry.FeedbackCursor) ([]telemetry.AdminFeedback, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []telemetry.AdminFeedback{}
	for _, r := range f.saved {
		if fl.Kind == "" || r.Kind == fl.Kind {
			out = append(out, telemetry.AdminFeedback{ToolFeedback: *r})
		}
	}
	if len(out) > fl.Limit {
		out = out[:fl.Limit]
	}
	return out, nil
}

func (f *fakeFeedbackStore) AdminPatchFeedback(_ context.Context, id string, p telemetry.FeedbackPatch) (*telemetry.ToolFeedback, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.saved {
		if r.ID == id {
			if p.Status != nil {
				r.Status = *p.Status
			}
			if p.SetNote {
				r.AdminNote = p.AdminNote
			}
			cp := *r
			return &cp, nil
		}
	}
	return nil, telemetry.ErrFeedbackNotFound
}

func (f *fakeFeedbackStore) FeedbackSummary(_ context.Context, days int, now time.Time) (*telemetry.FeedbackSummary, error) {
	f.lastSum = days
	tools, totals := telemetry.BuildFeedbackSummary([]telemetry.FeedbackToolCounts{
		{Tool: "convert", Up: 3, Down: 1, PrevUp: 1, PrevDown: 1, ReasonCounts: map[string]int{"quality": 1}, JobsCompleted: 20},
	}, 2)
	return &telemetry.FeedbackSummary{Days: days, From: now.AddDate(0, 0, -days), To: now, Tools: tools, Totals: totals,
		NewByKind: map[string]int{"result": 1, "general": 2}}, nil
}

type feedbackEnv struct {
	t     *testing.T
	r     *gin.Engine
	store *fakeFeedbackStore
	jm    *services.JobManager
}

// newFeedbackEnv builds a router with the test principals (X-Test-User, the
// reviewUsers accounts), tier resolution, /api/feedback and the admin group.
func newFeedbackEnv(t *testing.T, enabled bool, adminEmails []string) *feedbackEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := config.Load()
	cfg.Feedback.Enabled = enabled
	cfg.OperatorEmails = []string{"pro@example.com"}
	e := &feedbackEnv{t: t, store: newFakeFeedbackStore(), jm: services.NewJobManager()}
	h := NewFeedbackHandler(cfg, e.store, e.jm, quiet)
	h.now = func() time.Time { return revT0 }
	e.r = gin.New()
	e.r.Use(func(c *gin.Context) {
		if u := reviewUsers[c.GetHeader("X-Test-User")]; u != nil {
			c.Set(middleware.CtxPrincipal, &middleware.Principal{UID: u.FirebaseUID, Email: u.Email, EmailVerified: true})
		}
		c.Next()
	})
	e.r.Use(middleware.TierContext(middleware.TierConfig{Store: reviewUserStore{}, Registry: tiers.New(cfg)}, true))
	api := e.r.Group("/api")
	RegisterFeedbackRoutes(api, h)
	admins := middleware.NewAdminEmails(adminEmails)
	if admins.Count() > 0 {
		g := api.Group("/admin")
		g.Use(middleware.RequireAdminEmail(admins))
		RegisterAdminFeedbackRoutes(g, h)
	}
	return e
}

// job registers a durable job owned by user (a reviewUsers key) or session.
func (e *feedbackEnv) job(status, user, session string) string {
	id := uuid.NewString()
	rec := telemetry.JobRecord{Found: true, Status: status, Tool: "ai_remove_background"}
	if user != "" {
		rec.UserIDs = []string{reviewUsers[user].ID}
	}
	if session != "" {
		rec.Sessions = []string{session}
	}
	e.store.records[id] = rec
	ms := 2500
	errMsg := ""
	if status == "failed" {
		errMsg = "context deadline exceeded while writing /srv/uploads/x/my_secret_file.png"
	}
	e.store.rows[id] = telemetry.FeedbackJobRow{Status: status, Tool: "ai_remove_background", Mode: "ai", MediaKind: "image",
		DurationMS: &ms, ErrorMessage: errMsg, InputBytes: 50 * 1024 * 1024}
	return id
}

func (e *feedbackEnv) do(method, path, user, session, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	if session != "" {
		req.Header.Set("X-MM-Session-ID", session)
	}
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

func (e *feedbackEnv) put(jobID, user, session, body string) *httptest.ResponseRecorder {
	return e.do("PUT", "/api/feedback/jobs/"+jobID, user, session, body)
}

// Ticket acceptance: with FEEDBACK_ENABLED unset nothing mounts, user or admin.
func TestFeedbackRoutesNotMountedWhenDisabled(t *testing.T) {
	e := newFeedbackEnv(t, false, []string{"boss@example.com"})
	for _, c := range []struct{ m, p, u string }{
		{"PUT", "/api/feedback/jobs/x", "ann"}, {"GET", "/api/feedback/jobs/x", "ann"}, {"POST", "/api/feedback/general", ""},
		{"GET", "/api/admin/feedback", "admin"}, {"GET", "/api/admin/feedback/summary", "admin"}, {"PATCH", "/api/admin/feedback/x", "admin"},
	} {
		if w := e.do(c.m, c.p, c.u, "s", "{}"); w.Code != http.StatusNotFound {
			t.Errorf("%s %s with feedback off = %d, want 404", c.m, c.p, w.Code)
		}
	}
	if config.Load().Feedback.Enabled {
		t.Error("FEEDBACK_ENABLED defaults to off")
	}
	if IsFeedbackJobPath("/api/feedback/jobs/") || IsFeedbackJobPath("/api/feedback/jobs/a/b") || !IsFeedbackJobPath("/api/feedback/jobs/abc") {
		t.Error("IsFeedbackJobPath")
	}
}

// Ownership: the user's job, the guest session's job; someone else's -> 404.
func TestFeedbackOwnership(t *testing.T) {
	e := newFeedbackEnv(t, true, nil)
	mine := e.job("completed", "ann", "")
	guest := e.job("completed", "", "sess-g")
	up := `{"verdict":"up","surface":"result","locale":"en"}`
	if w := e.put(mine, "ann", "", up); w.Code != 200 {
		t.Fatalf("own job = %d %s", w.Code, w.Body.String())
	}
	if w := e.put(guest, "", "sess-g", up); w.Code != 200 {
		t.Fatalf("guest's own job = %d %s", w.Code, w.Body.String())
	}
	for _, c := range []struct{ name, job, user, sess string }{
		{"another account", mine, "pro", ""},
		{"a guest on an account's job", mine, "", "sess-g"},
		{"another session", guest, "", "sess-other"},
		{"an account on a guest job (no session match)", guest, "ann", ""},
		{"no identity", guest, "", ""},
		{"missing job", uuid.NewString(), "ann", ""},
		{"bad id", "../etc", "ann", ""},
	} {
		if w := e.put(c.job, c.user, c.sess, up); w.Code != http.StatusNotFound {
			t.Errorf("%s: PUT = %d", c.name, w.Code)
		}
		if w := e.do("GET", "/api/feedback/jobs/"+c.job, c.user, c.sess, ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: GET = %d", c.name, w.Code)
		}
	}
	// The in-memory owner map counts too (a job that has not reached Postgres).
	mem := e.jm.CreateJob(models.OriginalFileInfo{Name: "a.png", Size: 2048}, nil)
	e.jm.RecordJobCreated(context.Background(), mem.ID, services.JobOwner{SessionID: "sess-m"}, services.JobFacts{Tool: "convert", MediaKind: "image"})
	_ = e.jm.UpdateJobStatus(mem.ID, models.StatusCompleted)
	w := e.put(mem.ID, "", "sess-m", up)
	if w.Code != 200 {
		t.Fatalf("in-memory job = %d %s", w.Code, w.Body.String())
	}
	if got := e.store.saved[len(e.store.saved)-1]; got.Tool != "convert" || got.InputSizeBucket != "<10MB" || got.JobStatus != "completed" {
		t.Errorf("in-memory facts = %+v", got)
	}
	// GET returns the saved vote; a viewer with none gets null.
	got := decode(t, e.do("GET", "/api/feedback/jobs/"+mine, "ann", "", ""))
	if fb, _ := got["feedback"].(map[string]any); fb == nil || fb["verdict"] != "up" {
		t.Errorf("GET = %v", got)
	}
	other := e.job("completed", "ann", "")
	if got := decode(t, e.do("GET", "/api/feedback/jobs/"+other, "ann", "", "")); got["feedback"] != nil {
		t.Errorf("no answer yet = %v", got)
	}
}

// verdict / job status coupling.
func TestFeedbackVerdictJobCoupling(t *testing.T) {
	e := newFeedbackEnv(t, true, nil)
	done := e.job("completed", "ann", "")
	failed := e.job("failed", "ann", "")
	running := e.job("processing", "ann", "")
	cases := []struct {
		job, verdict string
		want         int
	}{
		{done, "up", 200}, {done, "down", 200}, {done, "failed", 422},
		{failed, "failed", 200}, {failed, "up", 422}, {failed, "down", 422},
		{running, "up", 422}, {running, "failed", 422},
	}
	for _, c := range cases {
		w := e.put(c.job, "ann", "", `{"verdict":"`+c.verdict+`","surface":"result","locale":"en"}`)
		if w.Code != c.want {
			t.Errorf("%s on %s = %d %s", c.verdict, e.store.rows[c.job].Status, w.Code, w.Body.String())
		}
		if w.Code == 422 && decode(t, w)["error"] != "verdict_mismatch" {
			t.Errorf("422 is verdict_mismatch: %s", w.Body.String())
		}
	}
}

// The reason vocabulary per verdict and the other 422s.
func TestFeedbackPutValidation(t *testing.T) {
	e := newFeedbackEnv(t, true, nil)
	done := e.job("completed", "ann", "")
	failed := e.job("failed", "ann", "")
	cases := []struct {
		job, body, field string
	}{
		{done, `{"verdict":"meh","surface":"result","locale":"en"}`, "verdict"},
		{done, `{"verdict":"up","reasons":["quality"],"surface":"result","locale":"en"}`, "reasons"},
		{done, `{"verdict":"down","reasons":["failed_on_file"],"surface":"result","locale":"en"}`, "reasons"},
		{done, `{"verdict":"down","reasons":["made_up"],"surface":"result","locale":"en"}`, "reasons"},
		{failed, `{"verdict":"failed","reasons":["quality"],"surface":"failed","locale":"en"}`, "reasons"},
		{done, `{"verdict":"down","body":"` + strings.Repeat("x", 1001) + `","surface":"result","locale":"en"}`, "body"},
		{done, `{"verdict":"up","surface":"footer","locale":"en"}`, "surface"},
		{done, `{"verdict":"up","surface":"result","locale":"not a tag"}`, "locale"},
	}
	for _, c := range cases {
		w := e.put(c.job, "ann", "", c.body)
		if w.Code != 422 || decode(t, w)["field"] != c.field {
			t.Errorf("%s: %d %s", c.field, w.Code, w.Body.String())
		}
	}
	// Guest email is format-checked; a signed-in caller's is ignored.
	guest := e.job("completed", "", "sess-v")
	if w := e.put(guest, "", "sess-v", `{"verdict":"down","reply_email":"nope","surface":"result","locale":"en"}`); w.Code != 422 {
		t.Errorf("bad guest email = %d", w.Code)
	}
	w := e.put(done, "ann", "", `{"verdict":"down","reasons":["artifacts","quality"],"reply_email":"ann@example.com","surface":"result","locale":"en"}`)
	if w.Code != 200 || decode(t, w)["reply_email"] != nil {
		t.Errorf("signed-in reply email = %d %s", w.Code, w.Body.String())
	}
	if w := e.put(failed, "ann", "", `{"verdict":"failed","reasons":["failed_on_file","unhelpful_error"],"surface":"failed","locale":"en"}`); w.Code != 200 {
		t.Errorf("failed set = %d %s", w.Code, w.Body.String())
	}
	if w := e.put(done, "ann", "", `not json`); w.Code != 400 {
		t.Errorf("bad json = %d", w.Code)
	}
}

// The upsert changing a vote, and the outbox only for text or failed.
func TestFeedbackUpsertChangesVoteAndOutbox(t *testing.T) {
	e := newFeedbackEnv(t, true, nil)
	job := e.job("completed", "", "sess-u")
	if w := e.put(job, "", "sess-u", `{"verdict":"up","surface":"result","locale":"en"}`); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if len(e.store.outbox) != 0 {
		t.Fatal("a quiet up writes no outbox row")
	}
	w := e.put(job, "", "sess-u", `{"verdict":"down","reasons":["too_slow"],"surface":"result","locale":"en"}`)
	got := decode(t, w)
	if w.Code != 200 || got["verdict"] != "down" || len(e.store.saved) != 1 || len(e.store.outbox) != 0 {
		t.Fatalf("change to bare down: %d %v outbox %v", w.Code, got, e.store.outbox)
	}
	w = e.put(job, "", "sess-u", `{"verdict":"down","body":"  It took <i>ages</i>  ","reply_email":"g@example.com","surface":"result","locale":"en"}`)
	got = decode(t, w)
	if got["body"] != "It took ages" || got["reply_email"] != "g@example.com" || len(got["reasons"].([]any)) != 1 || len(e.store.outbox) != 1 {
		t.Fatalf("text added: %v outbox %v", got, e.store.outbox)
	}
	e.put(job, "", "sess-u", `{"verdict":"down","body":"It took ages, really","surface":"result","locale":"en"}`)
	if len(e.store.outbox) != 1 {
		t.Fatal("editing the text writes no second row")
	}
	failed := e.job("failed", "", "sess-u")
	e.put(failed, "", "sess-u", `{"verdict":"failed","surface":"failed","locale":"en"}`)
	if len(e.store.outbox) != 2 || e.store.outbox[1] != "failed" {
		t.Fatalf("failure report always notifies: %v", e.store.outbox)
	}
}

// Job facts are copied from the job row; client-sent facts are ignored.
func TestFeedbackServerCopiesJobFacts(t *testing.T) {
	e := newFeedbackEnv(t, true, nil)
	job := e.job("failed", "pro", "")
	w := e.put(job, "pro", "", `{"verdict":"failed","surface":"failed","locale":"de","tool":"evil","mode":"x","media_kind":"video",
		"job_status":"completed","job_error_code":"none","duration_ms":1,"input_size_bucket":">1GB","tier":"anonymous","user_id":"someone"}`)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	r := e.store.saved[0]
	if r.Tool != "ai_remove_background" || r.Mode != "ai" || r.MediaKind != "image" || r.JobStatus != "failed" ||
		r.JobErrorCode != "timeout" || r.DurationMS == nil || *r.DurationMS != 2500 || r.InputSizeBucket != "10-100MB" {
		t.Errorf("facts = %+v", r)
	}
	if r.Tier != "pro" || r.UserID != "user-pro" || r.SessionID != "" {
		t.Errorf("operator stored as pro, identity from the token: %+v", r)
	}
	if strings.Contains(w.Body.String(), "my_secret_file") || strings.Contains(r.JobErrorCode, "/") {
		t.Error("the raw error message must never be copied")
	}
	guest := e.job("completed", "", "sess-t")
	e.put(guest, "", "sess-t", `{"verdict":"up","surface":"result","locale":"en"}`)
	if r := e.store.saved[1]; r.Tier != "anonymous" || r.SessionID != "sess-t" || r.UserID != "" {
		t.Errorf("guest = %+v", r)
	}
}

// Honeypot: 200 / 201 with nothing stored.
func TestFeedbackHoneypot(t *testing.T) {
	e := newFeedbackEnv(t, true, nil)
	job := e.job("completed", "", "sess-h")
	w := e.put(job, "", "sess-h", `{"verdict":"down","body":"buy pills","surface":"result","locale":"en","website":"http://spam"}`)
	if w.Code != 200 || decode(t, w)["id"] == "" {
		t.Fatalf("honeypot PUT = %d %s", w.Code, w.Body.String())
	}
	w = e.do("POST", "/api/feedback/general", "", "sess-h", `{"general_kind":"idea","body":"buy pills now please","page_path":"/","locale":"en","website":"x"}`)
	if w.Code != 201 || decode(t, w)["id"] == nil {
		t.Fatalf("honeypot general = %d %s", w.Code, w.Body.String())
	}
	if len(e.store.saved) != 0 || len(e.store.outbox) != 0 {
		t.Fatalf("honeypot stored something: %d %d", len(e.store.saved), len(e.store.outbox))
	}
	// A honeypot on someone else's job still looks like a save (a bot learns nothing).
	if w := e.put(job, "", "sess-other", `{"verdict":"up","surface":"result","locale":"en","website":"y"}`); w.Code != 200 {
		t.Errorf("honeypot answers before ownership: %d", w.Code)
	}
}

func TestFeedbackGeneral(t *testing.T) {
	e := newFeedbackEnv(t, true, nil)
	w := e.do("POST", "/api/feedback/general", "", "sess-x", `{"general_kind":"problem","body":"The <b>footer</b> overlaps on my phone","reply_email":"g@example.com","page_path":"/tools/compress-video?ref=x","locale":"pt-BR"}`)
	if w.Code != 201 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	r := e.store.saved[0]
	if r.Body != "The footer overlaps on my phone" || r.PagePath != "/tools/compress-video" || r.Surface != "footer" ||
		r.ReplyEmail != "g@example.com" || r.SessionID != "sess-x" || r.Tier != "anonymous" || r.Locale != "pt-br" || len(e.store.outbox) != 1 {
		t.Errorf("general = %+v", r)
	}
	w = e.do("POST", "/api/feedback/general", "ann", "sess-x", `{"general_kind":"idea","body":"Batch mode for everything","reply_email":"ann@example.com","page_path":"/account","locale":"en","surface":"account"}`)
	if w.Code != 201 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if r := e.store.saved[1]; r.UserID != "user-ann" || r.ReplyEmail != "" || r.SessionID != "" || r.Tier != "free" || r.Surface != "account" {
		t.Errorf("signed-in general = %+v", r)
	}
	for field, body := range map[string]string{
		"general_kind": `{"general_kind":"bug","body":"long enough text","page_path":"/","locale":"en"}`,
		"body":         `{"general_kind":"idea","body":" <b>short</b> ","page_path":"/","locale":"en"}`,
		"reply_email":  `{"general_kind":"idea","body":"long enough text","reply_email":"x@","page_path":"/","locale":"en"}`,
		"page_path":    `{"general_kind":"idea","body":"long enough text","page_path":"https://evil.example/","locale":"en"}`,
		"locale":       `{"general_kind":"idea","body":"long enough text","page_path":"/","locale":""}`,
		"surface":      `{"general_kind":"idea","body":"long enough text","page_path":"/","locale":"en","surface":"result"}`,
	} {
		w := e.do("POST", "/api/feedback/general", "", "sess-x", body)
		if w.Code != 422 || decode(t, w)["field"] != field {
			t.Errorf("%s: %d %s", field, w.Code, w.Body.String())
		}
	}
}

// The admin gate: only a listed admin reaches the routes; everyone else 404.
func TestFeedbackAdminGate(t *testing.T) {
	e := newFeedbackEnv(t, true, []string{"boss@example.com"})
	for _, u := range []string{"", "ann", "pro"} {
		for _, c := range []struct{ m, p string }{{"GET", "/api/admin/feedback"}, {"GET", "/api/admin/feedback/summary"}, {"PATCH", "/api/admin/feedback/" + uuid.NewString()}} {
			if w := e.do(c.m, c.p, u, "", `{"status":"read"}`); w.Code != http.StatusNotFound {
				t.Errorf("%q %s %s = %d", u, c.m, c.p, w.Code)
			}
		}
	}
	if w := e.do("GET", "/api/admin/feedback", "admin", "", ""); w.Code != 200 {
		t.Fatalf("admin = %d %s", w.Code, w.Body.String())
	}
}

func TestFeedbackAdminRoutes(t *testing.T) {
	e := newFeedbackEnv(t, true, []string{"boss@example.com"})
	job := e.job("completed", "", "sess-a")
	e.put(job, "", "sess-a", `{"verdict":"down","reasons":["quality"],"body":"blurry","surface":"result","locale":"en"}`)
	e.do("POST", "/api/feedback/general", "", "sess-a", `{"general_kind":"idea","body":"long enough idea","page_path":"/","locale":"en"}`)

	got := decode(t, e.do("GET", "/api/admin/feedback?kind=result&limit=1", "admin", "", ""))
	items := got["feedback"].([]any)
	if len(items) != 1 {
		t.Fatalf("list = %v", got)
	}
	it := items[0].(map[string]any)
	for _, k := range []string{"id", "kind", "verdict", "reasons", "body", "reply_email", "job_id", "tool", "mode", "media_kind", "job_status",
		"job_error_code", "duration_ms", "input_size_bucket", "page_path", "surface", "user_id", "is_guest", "tier", "locale", "status",
		"admin_note", "has_link", "created_at", "updated_at", "author_email", "general_kind"} {
		if _, ok := it[k]; !ok {
			t.Errorf("admin record is missing %q", k)
		}
	}
	if it["is_guest"] != true || it["body"] != "blurry" {
		t.Errorf("item = %v", it)
	}
	for _, q := range []string{"kind=x", "verdict=meh", "reason=nope", "status=done", "since=yesterday", "has_text=maybe", "limit=0", "cursor=!!", "tool=Bad%20Tool"} {
		if w := e.do("GET", "/api/admin/feedback?"+q, "admin", "", ""); w.Code != 400 {
			t.Errorf("%s = %d", q, w.Code)
		}
	}
	if w := e.do("GET", "/api/admin/feedback?since=2026-11-01&has_text=true&reason=quality&status=new&verdict=down&tool=ai_remove_background", "admin", "", ""); w.Code != 200 {
		t.Errorf("valid filters = %d", w.Code)
	}

	id := it["id"].(string)
	w := e.do("PATCH", "/api/admin/feedback/"+id, "admin", "", `{"status":"actioned","admin_note":"  fixed in <b>v2</b> "}`)
	p := decode(t, w)
	if w.Code != 200 || p["status"] != "actioned" || p["admin_note"] != "fixed in v2" {
		t.Fatalf("patch = %d %v", w.Code, p)
	}
	if p := decode(t, e.do("PATCH", "/api/admin/feedback/"+id, "admin", "", `{"admin_note":null}`)); p["admin_note"] != nil {
		t.Errorf("null clears the note: %v", p)
	}
	for body, want := range map[string]int{`{"status":"done"}`: 422, `{"reply_email":"x"}`: 422, `{}`: 422, `{"admin_note":"` + strings.Repeat("n", 2001) + `"}`: 422} {
		if w := e.do("PATCH", "/api/admin/feedback/"+id, "admin", "", body); w.Code != want {
			t.Errorf("%s = %d", body[:min(len(body), 30)], w.Code)
		}
	}
	if w := e.do("PATCH", "/api/admin/feedback/"+uuid.NewString(), "admin", "", `{"status":"read"}`); w.Code != 404 {
		t.Errorf("missing = %d", w.Code)
	}

	s := decode(t, e.do("GET", "/api/admin/feedback/summary?days=30", "admin", "", ""))
	tools := s["tools"].([]any)
	row := tools[0].(map[string]any)
	if e.store.lastSum != 30 || row["tool"] != "convert" || row["down_rate"] != 0.25 || row["prev_down_rate"] != 0.5 || row["jobs_completed"] != 20.0 ||
		len(row["top_reasons"].([]any)) != 1 || s["new_by_kind"].(map[string]any)["general"] != 2.0 || s["totals"].(map[string]any)["general"] != 2.0 {
		t.Errorf("summary = %v", s)
	}
	if w := e.do("GET", "/api/admin/feedback/summary?days=14", "admin", "", ""); w.Code != 400 {
		t.Errorf("days must be 7|30|90: %d", w.Code)
	}
	if e.do("GET", "/api/admin/feedback/summary", "admin", "", ""); e.store.lastSum != 7 {
		t.Error("days defaults to 7")
	}
}

// A nil store answers 503 on a mounted route.
func TestFeedbackNilStore(t *testing.T) {
	cfg := config.Load()
	cfg.Feedback.Enabled = true
	h := NewFeedbackHandler(cfg, nil, nil, quiet)
	r := gin.New()
	RegisterFeedbackRoutes(r.Group("/api"), h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/api/feedback/general", strings.NewReader("{}")))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("nil store = %d", w.Code)
	}
}

// fakeFeedbackExport is fakeExport plus tool feedback (MM164).
type fakeFeedbackExport struct {
	*fakeExport
	rows []telemetry.ToolFeedback
}

func (f *fakeFeedbackExport) ExportToolFeedbackForUser(context.Context, string) ([]telemetry.ToolFeedback, error) {
	return f.rows, nil
}

// Export: feedback.json lists the account's records, without the inbox status
// or the admin note.
func TestExportListsToolFeedback(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ms := 1200
	f := &fakeFeedbackExport{
		fakeExport: &fakeExport{users: map[string]*models.User{"firebase-uid": {ID: "user-1", Tier: "free", CreatedAt: now}}},
		rows: []telemetry.ToolFeedback{{ID: "f1", Kind: "result", Verdict: "down", Reasons: []string{"quality"}, Body: "blurry",
			JobID: "job-1", Tool: "convert", JobStatus: "completed", DurationMS: &ms, Surface: "result", Tier: "free", Locale: "en",
			Status: "actioned", AdminNote: "internal note", CreatedAt: now, UpdatedAt: now}},
	}
	gin.SetMode(gin.TestMode)
	h := NewAccountDataHandler(f.fakeExport, nil, services.NewJobManager(), quiet)
	h.now = func() time.Time { return now }
	h.SetExport(ExportConfig{Store: f, OutputDir: t.TempDir()})
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(middleware.CtxPrincipal, &middleware.Principal{UID: "firebase-uid"})
		c.Next()
	})
	r.GET("/export", h.limitExport(), h.Export)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/export", nil))
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var raw []byte
	for _, zf := range zr.File {
		if zf.Name == "feedback.json" {
			rc, _ := zf.Open()
			raw, _ = io.ReadAll(rc)
			rc.Close()
		}
	}
	var doc struct {
		Feedback []map[string]any `json:"feedback"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Feedback) != 1 {
		t.Fatalf("feedback.json: %s (%v)", raw, err)
	}
	if d := doc.Feedback[0]; d["text"] != "blurry" || d["verdict"] != "down" || d["tool"] != "convert" || d["durationMs"] != 1200.0 {
		t.Errorf("entry = %v", d)
	}
	if strings.Contains(string(raw), "internal note") || strings.Contains(string(raw), "actioned") {
		t.Error("the inbox status and admin note are internal")
	}
}
