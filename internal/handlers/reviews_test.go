package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
	"github.com/mrrobotisreal/media_manipulator_api/internal/reviews"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

var revT0 = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// fakeReviewStore mirrors telemetry/review_store.go's semantics (the real SQL
// runs against Postgres in TestReviewStorePostgres). Outbox rows are recorded
// exactly where the store writes them: on create, never on edit.
type fakeReviewStore struct {
	mu     sync.Mutex
	live   map[string]*telemetry.Review // by user id
	all    []*telemetry.Review
	state  map[string]reviews.PromptState
	qual   map[string]reviews.Qualification
	outbox []notifyoutbox.Event
	seq    int
}

func newFakeReviewStore() *fakeReviewStore {
	return &fakeReviewStore{live: map[string]*telemetry.Review{}, state: map[string]reviews.PromptState{}, qual: map[string]reviews.Qualification{}}
}

func (f *fakeReviewStore) ReviewForUser(_ context.Context, uid string) (*telemetry.Review, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.live[uid]; r != nil {
		cp := *r
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeReviewStore) UpsertReview(_ context.Context, in telemetry.ReviewUpsert) (*telemetry.Review, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, created := f.live[in.UserID], false
	if r == nil {
		f.seq++
		created = true
		r = &telemetry.Review{ID: "00000000-0000-4000-8000-0000000000" + string(rune('a'+f.seq)) + "0", UserID: in.UserID,
			CreatedAt: revT0, TierAtSubmit: in.TierAtSubmit, Source: in.Source}
		f.live[in.UserID] = r
		f.all = append(f.all, r)
	} else {
		at := revT0.Add(time.Hour)
		r.EditedAt = &at
	}
	r.Rating, r.Body, r.Locale, r.Tool, r.JobID = in.Rating, in.Body, in.Locale, in.Tool, in.JobID
	r.DisplayMode, r.DisplayName, r.Role, r.ConsentPublic = in.DisplayMode, in.DisplayName, in.Role, in.ConsentPublic
	r.IsStaff, r.HasLink = in.IsStaff, in.HasLink
	r.Status = telemetry.ReviewStatusFor(in.ConsentPublic, in.Body)
	r.Featured, r.FeaturedRank, r.RejectReason = false, nil, ""
	r.UpdatedAt = revT0
	st := f.state[in.UserID]
	st, _ = reviews.Apply(st, reviews.ActionSubmitted, "", revT0)
	f.state[in.UserID] = st
	if created {
		f.outbox = append(f.outbox, notifyoutbox.Event{Type: notifyoutbox.TypeReviewSubmitted, Payload: notifyoutbox.ReviewSubmittedPayload{
			Rating: r.Rating, HasText: r.Body != "", ConsentPublic: r.ConsentPublic, Locale: r.Locale, Tool: r.Tool, Tier: r.TierAtSubmit}})
	}
	cp := *r
	return &cp, created, nil
}

func (f *fakeReviewStore) SoftDeleteReview(_ context.Context, uid string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.live[uid]
	if r == nil {
		return false, nil
	}
	at := revT0
	r.DeletedAt, r.Featured = &at, false
	delete(f.live, uid)
	return true, nil
}

func (f *fakeReviewStore) FeaturedReviews(_ context.Context, locale string, limit int) ([]telemetry.Review, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []telemetry.Review{}
	for _, r := range f.all {
		if r.Status == telemetry.ReviewApproved && r.Featured && !r.IsStaff && r.DeletedAt == nil {
			out = append(out, *r)
		}
	}
	total := len(out)
	sort.SliceStable(out, func(i, j int) bool { return (out[i].Locale == locale) && out[j].Locale != locale })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, total, nil
}

func (f *fakeReviewStore) ReviewQualification(_ context.Context, uid string) (reviews.Qualification, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.qual[uid], nil
}

func (f *fakeReviewStore) PromptState(_ context.Context, uid string) (reviews.PromptState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state[uid], nil
}

func (f *fakeReviewStore) ApplyPromptEvent(_ context.Context, uid, action, surface string, now time.Time) (reviews.PromptState, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	next, changed := reviews.Apply(f.state[uid], action, surface, now)
	if changed {
		f.state[uid] = next
	}
	return next, changed, nil
}

func (f *fakeReviewStore) AdminListReviews(_ context.Context, fl telemetry.ReviewFilter, _ *telemetry.ReviewCursor) ([]telemetry.AdminReview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []telemetry.AdminReview{}
	for _, r := range f.all {
		if r.DeletedAt == nil && (fl.Status == "" || r.Status == fl.Status) {
			out = append(out, telemetry.AdminReview{Review: *r, AuthorEmail: r.UserID + "@example.com", AuthorTierNow: "free", AuthorCompletedJobs: 3, AuthorSignupAt: revT0})
		}
	}
	if len(out) > fl.Limit {
		out = out[:fl.Limit]
	}
	return out, nil
}

func (f *fakeReviewStore) AdminPatchReview(_ context.Context, id string, p telemetry.ReviewPatch, moderator string) (*telemetry.Review, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.all {
		if r.ID == id && r.DeletedAt == nil {
			next, err := telemetry.ApplyReviewPatch(*r, p)
			if err != nil {
				return nil, err
			}
			at := revT0
			next.ModeratedBy, next.ModeratedAt = moderator, &at
			*r = next
			cp := *r
			return &cp, nil
		}
	}
	return nil, telemetry.ErrReviewNotFound
}

func (f *fakeReviewStore) ReviewSummary(context.Context, int) (*telemetry.ReviewSummary, error) {
	avg := 4.5
	return &telemetry.ReviewSummary{CountsByStatus: map[string]int{"pending": 1}, RatingHistogram: map[int]int{4: 1, 5: 1}, AvgRatingAll: &avg, ShownTotal: 7}, nil
}

// reviewUsers are the test accounts (X-Test-User header).
var reviewUsers = map[string]*models.User{
	"ann":    {ID: "user-ann", FirebaseUID: "uid-ann", Email: "ann@example.com", Tier: "free", DisplayName: "Ann Baker", CreatedAt: revT0.Add(-72 * time.Hour)},
	"pro":    {ID: "user-pro", FirebaseUID: "uid-pro", Email: "pro@example.com", Tier: "pro", DisplayName: "Pia Ortega", CreatedAt: revT0.Add(-72 * time.Hour)},
	"new":    {ID: "user-new", FirebaseUID: "uid-new", Email: "new@example.com", Tier: "free", DisplayName: "Ned", CreatedAt: revT0.Add(-time.Hour)},
	"admin":  {ID: "user-admin", FirebaseUID: "uid-admin", Email: "boss@example.com", Tier: "free", DisplayName: "Mitch W", CreatedAt: revT0.Add(-72 * time.Hour)},
	"unverf": {ID: "user-unverf", FirebaseUID: "uid-unverf", Email: "boss2@example.com", Tier: "free", CreatedAt: revT0.Add(-72 * time.Hour)},
}

type reviewUserStore struct{}

func (reviewUserStore) Enabled() bool { return true }
func (reviewUserStore) UserByFirebaseUID(_ context.Context, uid string) (*models.User, error) {
	for _, u := range reviewUsers {
		if u.FirebaseUID == uid {
			return u, nil
		}
	}
	return nil, nil
}
func (reviewUserStore) IncrementUsage(context.Context, models.UsageSubjectKind, string, string, time.Time) (int64, error) {
	return 1, nil
}
func (reviewUserStore) DecrementUsage(context.Context, models.UsageSubjectKind, string, string, time.Time) (int64, error) {
	return 0, nil
}

type reviewEnv struct {
	t     *testing.T
	r     *gin.Engine
	store *fakeReviewStore
	h     *ReviewHandler
}

func newReviewEnv(t *testing.T, enabled bool, adminEmails []string) *reviewEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := config.Load()
	cfg.Reviews.Enabled = enabled
	cfg.OperatorEmails = []string{"pro@example.com"}
	e := &reviewEnv{t: t, store: newFakeReviewStore()}
	admins := middleware.NewAdminEmails(adminEmails)
	e.h = NewReviewHandler(cfg, e.store, admins, quiet)
	e.h.now = func() time.Time { return revT0 }
	e.r = gin.New()
	e.r.Use(func(c *gin.Context) {
		if u := reviewUsers[c.GetHeader("X-Test-User")]; u != nil {
			c.Set(middleware.CtxPrincipal, &middleware.Principal{UID: u.FirebaseUID, Email: u.Email, EmailVerified: c.GetHeader("X-Test-User") != "unverf"})
		}
		c.Next()
	})
	e.r.Use(middleware.TierContext(middleware.TierConfig{Store: reviewUserStore{}, Registry: tiers.New(cfg)}, true))
	api := e.r.Group("/api")
	RegisterReviewRoutes(api, e.h)
	if admins.Count() > 0 {
		g := api.Group("/admin")
		g.Use(middleware.RequireAdminEmail(admins))
		RegisterAdminReviewRoutes(g, e.h)
	}
	return e
}

func (e *reviewEnv) do(method, path, user, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

const goodReview = `{"rating":5,"body":"  Removed the   background in two <b>seconds</b>.  ","tool":"ai_remove_background","job_id":"job-1","display_mode":"name_initial","role":" Wedding  videographer ","consent_public":true,"locale":"pt-BR","source":"result"}`

func (e *reviewEnv) withJobs(user string, n int) {
	e.store.qual[reviewUsers[user].ID] = reviews.Qualification{CompletedJobs: n, DistinctDays: n}
}

// Ticket acceptance: with REVIEWS_ENABLED unset no review route mounts.
func TestReviewRoutesNotMountedWhenDisabled(t *testing.T) {
	e := newReviewEnv(t, false, nil)
	for _, c := range []struct{ m, p string }{{"GET", "/api/reviews/me"}, {"PUT", "/api/reviews/me"}, {"DELETE", "/api/reviews/me"},
		{"POST", "/api/reviews/prompt-events"}, {"GET", "/api/reviews/featured"}} {
		if w := e.do(c.m, c.p, "ann", "{}"); w.Code != http.StatusNotFound {
			t.Errorf("%s %s with reviews off = %d, want 404", c.m, c.p, w.Code)
		}
	}
	if config.Load().Reviews.Enabled {
		t.Error("REVIEWS_ENABLED defaults to off")
	}
}

func TestReviewsSignInAnd503(t *testing.T) {
	e := newReviewEnv(t, true, nil)
	for _, c := range []struct{ m, p string }{{"GET", "/api/reviews/me"}, {"PUT", "/api/reviews/me"}, {"DELETE", "/api/reviews/me"}, {"POST", "/api/reviews/prompt-events"}} {
		if w := e.do(c.m, c.p, "", "{}"); w.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s %s = %d", c.m, c.p, w.Code)
		}
	}
	if w := e.do("GET", "/api/reviews/featured", "", ""); w.Code != http.StatusOK {
		t.Errorf("featured is public: %d", w.Code)
	}
	cfg := config.Load()
	cfg.Reviews.Enabled = true
	h := NewReviewHandler(cfg, nil, nil, quiet)
	r := gin.New()
	RegisterReviewRoutes(r.Group("/api"), h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/reviews/featured", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("nil store = %d", w.Code)
	}
}

// Ticket acceptance: PUT normalisation and limits.
func TestReviewPutNormalisesAndCreates(t *testing.T) {
	e := newReviewEnv(t, true, nil)
	e.withJobs("ann", 1)
	w := e.do("PUT", "/api/reviews/me", "ann", goodReview)
	if w.Code != 200 {
		t.Fatalf("put = %d %s", w.Code, w.Body.String())
	}
	got := decode(t, w)
	want := map[string]any{"rating": 5.0, "body": "Removed the background in two seconds.", "tool": "ai_remove_background", "job_id": "job-1",
		"display_mode": "name_initial", "display_name": "Ann B.", "role": "Wedding videographer", "tier_at_submit": "free",
		"consent_public": true, "status": "pending", "featured": false, "locale": "pt-br", "source": "result"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if st := e.store.state["user-ann"]; st.LastAction != reviews.ActionSubmitted {
		t.Errorf("prompt state = %+v", st)
	}
	me := decode(t, e.do("GET", "/api/reviews/me", "ann", ""))
	if me["review"] == nil || me["prompt"].(map[string]any)["reason"] != "has_review" {
		t.Errorf("me after submit = %v", me)
	}
}

func TestReviewPutLimits(t *testing.T) {
	e := newReviewEnv(t, true, nil)
	e.withJobs("ann", 1)
	base := map[string]any{"rating": 4, "display_mode": "first_name", "consent_public": true, "locale": "en", "source": "account"}
	with := func(k string, v any) string {
		m := map[string]any{}
		for a, b := range base {
			m[a] = b
		}
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		raw, _ := json.Marshal(m)
		return string(raw)
	}
	cases := []struct {
		name, body, field string
	}{
		{"rating 0", with("rating", 0), "rating"},
		{"rating 6", with("rating", 6), "rating"},
		{"body 19", with("body", strings.Repeat("a", 19)), "body"},
		{"body 501", with("body", strings.Repeat("a", 501)), "body"},
		{"body only tags is too short", with("body", "<b>hi</b> <i>there</i>"), "body"},
		{"role 41", with("role", strings.Repeat("r", 41)), "role"},
		{"bad mode", with("display_mode", "full"), "display_mode"},
		{"no consent", with("consent_public", nil), "consent_public"},
		{"bad locale", with("locale", "english!"), "locale"},
		{"bad source", with("source", "home"), "source"},
		{"bad tool", with("tool", "../etc"), "tool"},
	}
	for _, tc := range cases {
		w := e.do("PUT", "/api/reviews/me", "ann", tc.body)
		if w.Code != http.StatusUnprocessableEntity || decode(t, w)["field"] != tc.field {
			t.Errorf("%s: %d %s", tc.name, w.Code, w.Body.String())
		}
	}
	// Exactly 20 and 500 are fine; whitespace-only is star-only (private).
	for _, body := range []string{strings.Repeat("a", 20), strings.Repeat("ö", 500)} {
		if w := e.do("PUT", "/api/reviews/me", "ann", with("body", body)); w.Code != 200 {
			t.Errorf("len %d: %d %s", len(body), w.Code, w.Body.String())
		}
	}
	w := e.do("PUT", "/api/reviews/me", "ann", with("body", "   \n "))
	if got := decode(t, w); w.Code != 200 || got["body"] != nil || got["status"] != "private" || got["display_name"] != "Ann" {
		t.Errorf("star-only = %d %v", w.Code, got)
	}
	if w := e.do("PUT", "/api/reviews/me", "ann", `{"rating":5,`); w.Code != http.StatusBadRequest {
		t.Errorf("malformed = %d", w.Code)
	}
	if w := e.do("PUT", "/api/reviews/me", "ann", with("body", strings.Repeat("x", 9000))); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized = %d", w.Code)
	}
}

func TestReviewPutStatusLinkStaffAndPrivate(t *testing.T) {
	e := newReviewEnv(t, true, []string{"boss@example.com"})
	e.withJobs("ann", 2)
	e.withJobs("pro", 2)
	e.withJobs("admin", 2)
	nocons := `{"rating":3,"body":"It is fine but slow on big files sometimes","display_mode":"anonymous","consent_public":false,"locale":"de","source":"result"}`
	got := decode(t, e.do("PUT", "/api/reviews/me", "ann", nocons))
	if got["status"] != "private" || got["display_name"] != nil {
		t.Errorf("no consent = %v", got)
	}
	link := `{"rating":5,"body":"Great, see my work at https://example.com today","display_mode":"name_initial","consent_public":true,"locale":"en","source":"result"}`
	e.do("PUT", "/api/reviews/me", "ann", link)
	if r := e.store.live["user-ann"]; !r.HasLink || r.Status != "pending" {
		t.Errorf("link review = %+v", r)
	}
	// Operator (OPERATOR_EMAILS) and API_ADMIN_EMAILS authors are staff; the
	// operator tier is never recorded as the plan.
	e.do("PUT", "/api/reviews/me", "pro", goodReview)
	if r := e.store.live["user-pro"]; !r.IsStaff || r.TierAtSubmit != "pro" {
		t.Errorf("operator review = %+v", r)
	}
	e.do("PUT", "/api/reviews/me", "admin", goodReview)
	if r := e.store.live["user-admin"]; !r.IsStaff {
		t.Errorf("admin review = %+v", r)
	}
	if r := e.store.live["user-ann"]; r.IsStaff {
		t.Error("a customer is not staff")
	}
}

func TestReviewPutRequiresVerifiedEmailAndUsage(t *testing.T) {
	e := newReviewEnv(t, true, nil)
	if w := e.do("PUT", "/api/reviews/me", "ann", goodReview); w.Code != http.StatusForbidden || decode(t, w)["error"] != "review_requires_usage" {
		t.Errorf("0 jobs = %d %s", w.Code, w.Body.String())
	}
	e.withJobs("unverf", 5)
	if w := e.do("PUT", "/api/reviews/me", "unverf", goodReview); w.Code != http.StatusForbidden || decode(t, w)["error"] != "review_requires_verified_email" {
		t.Errorf("unverified = %d %s", w.Code, w.Body.String())
	}
	// The deep link bypasses the thresholds: one job and a 1-hour-old account is enough.
	e.withJobs("new", 1)
	if w := e.do("PUT", "/api/reviews/me", "new", goodReview); w.Code != 200 {
		t.Errorf("one job = %d", w.Code)
	}
}

// Ticket acceptance: the outbox row is written on create, not on edit; an edit
// resets status and featured.
func TestReviewOutboxOnCreateNotEdit(t *testing.T) {
	e := newReviewEnv(t, true, []string{"boss@example.com"})
	e.withJobs("ann", 1)
	e.do("PUT", "/api/reviews/me", "ann", goodReview)
	if len(e.store.outbox) != 1 {
		t.Fatalf("create wrote %d outbox rows", len(e.store.outbox))
	}
	want := notifyoutbox.ReviewSubmittedPayload{Rating: 5, HasText: true, ConsentPublic: true, Locale: "pt-br", Tool: "ai_remove_background", Tier: "free"}
	if got := e.store.outbox[0].Payload.(notifyoutbox.ReviewSubmittedPayload); got != want || e.store.outbox[0].Type != "review_submitted" {
		t.Errorf("payload = %+v", got)
	}
	id := e.store.live["user-ann"].ID
	if w := e.do("PATCH", "/api/admin/reviews/"+id, "admin", `{"status":"approved","featured":true,"featured_rank":1}`); w.Code != 200 {
		t.Fatalf("approve = %d %s", w.Code, w.Body.String())
	}
	got := decode(t, e.do("PUT", "/api/reviews/me", "ann", strings.Replace(goodReview, `"rating":5`, `"rating":4`, 1)))
	if len(e.store.outbox) != 1 {
		t.Errorf("edit wrote an outbox row (%d total)", len(e.store.outbox))
	}
	if got["status"] != "pending" || got["featured"] != false || got["edited_at"] == nil || got["id"] != id {
		t.Errorf("edit = %v", got)
	}
	if w := e.do("DELETE", "/api/reviews/me", "ann", ""); w.Code != http.StatusNoContent {
		t.Errorf("delete = %d", w.Code)
	}
	if me := decode(t, e.do("GET", "/api/reviews/me", "ann", "")); me["review"] != nil {
		t.Errorf("deleted review still returned: %v", me)
	}
	if w := e.do("DELETE", "/api/reviews/me", "ann", ""); w.Code != http.StatusNoContent {
		t.Errorf("delete is idempotent: %d", w.Code)
	}
}

func TestReviewsMePromptAndQualification(t *testing.T) {
	e := newReviewEnv(t, true, nil)
	e.store.qual["user-ann"] = reviews.Qualification{CompletedJobs: 3, DistinctDays: 2}
	me := decode(t, e.do("GET", "/api/reviews/me", "ann", ""))
	p := me["prompt"].(map[string]any)
	q := me["qualification"].(map[string]any)
	if p["eligible"] != true || p["reason"] != "ok" || p["next_eligible_at"] != nil || me["review"] != nil {
		t.Fatalf("me = %v", me)
	}
	if q["completed_jobs"] != 3.0 || q["distinct_days"] != 2.0 || q["account_age_hours"] != 72.0 {
		t.Errorf("qualification = %v", q)
	}
	// shown (twice within 12 h = one show), then not now: cooldown.
	for i := 0; i < 2; i++ {
		if w := e.do("POST", "/api/reviews/prompt-events", "ann", `{"action":"shown","surface":"result","job_id":"j1"}`); w.Code != http.StatusNoContent {
			t.Fatalf("shown = %d %s", w.Code, w.Body.String())
		}
	}
	if st := e.store.state["user-ann"]; st.Shows != 1 {
		t.Errorf("12 h idempotent shown: shows = %d", st.Shows)
	}
	e.do("POST", "/api/reviews/prompt-events", "ann", `{"action":"not_now","surface":"result"}`)
	p = decode(t, e.do("GET", "/api/reviews/me", "ann", ""))["prompt"].(map[string]any)
	if p["eligible"] != false || p["reason"] != "cooldown" || p["next_eligible_at"] != "2026-12-29T12:00:00Z" {
		t.Errorf("after not now = %v", p)
	}
	for _, body := range []string{`{"action":"submitted","surface":"result"}`, `{"action":"shown","surface":"home"}`, `{}`} {
		if w := e.do("POST", "/api/reviews/prompt-events", "ann", body); w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s = %d", body, w.Code)
		}
	}
	// A young, one-day free account is not qualified; paid waives the days rule.
	e.store.qual["user-new"] = reviews.Qualification{CompletedJobs: 5, DistinctDays: 5}
	if p := decode(t, e.do("GET", "/api/reviews/me", "new", ""))["prompt"].(map[string]any); p["reason"] != "not_qualified" {
		t.Errorf("young account = %v", p)
	}
}

// Ticket acceptance: the PublicReview JSON keys are exactly the allowed set.
func TestPublicReviewKeySet(t *testing.T) {
	r := telemetry.Review{ID: "id", UserID: "user-secret", Rating: 5, Body: "b", Locale: "en", Tool: "t", JobID: "job-secret",
		DisplayName: "Ann B.", Role: "r", TierAtSubmit: "pro", ConsentPublic: true, Status: "approved", Featured: true,
		IsStaff: false, HasLink: true, ModeratedBy: "boss@example.com", CreatedAt: revT0}
	raw, _ := json.Marshal(toPublicReview(r))
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := "body,created_at,display_name,id,locale,rating,role,tier,tool"
	if strings.Join(keys, ",") != want {
		t.Fatalf("PublicReview keys = %v, want %s", keys, want)
	}
	for _, secret := range []string{"user-secret", "job-secret", "boss@example.com"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("PublicReview leaks %q", secret)
		}
	}
}

func TestFeaturedPublicFilterAndCache(t *testing.T) {
	e := newReviewEnv(t, true, []string{"boss@example.com"})
	for _, u := range []string{"ann", "pro", "admin"} {
		e.withJobs(u, 1)
		e.do("PUT", "/api/reviews/me", u, goodReview)
		id := e.store.live[reviewUsers[u].ID].ID
		if w := e.do("PATCH", "/api/admin/reviews/"+id, "admin", `{"status":"approved","featured":true}`); w.Code != 200 {
			t.Fatalf("approve %s = %d %s", u, w.Code, w.Body.String())
		}
	}
	w := e.do("GET", "/api/reviews/featured?locale=pt-BR&limit=500", "", "")
	if w.Header().Get("Cache-Control") != "public, s-maxage=300" {
		t.Errorf("cache = %q", w.Header().Get("Cache-Control"))
	}
	got := decode(t, w)
	list := got["reviews"].([]any)
	if len(list) != 1 || got["total_featured"] != 1.0 {
		t.Fatalf("staff (operator + admin) reviews must never be public: %v", got)
	}
	if list[0].(map[string]any)["display_name"] != "Ann B." {
		t.Errorf("card = %v", list[0])
	}
}

// Ticket acceptance: the admin gate answers 404 to a non-listed email, an
// unverified email and anyone when the list is empty.
func TestAdminGate404(t *testing.T) {
	e := newReviewEnv(t, true, []string{"boss@example.com", "boss2@example.com"})
	paths := []struct{ m, p, body string }{{"GET", "/api/admin/reviews", ""}, {"GET", "/api/admin/reviews/summary", ""},
		{"PATCH", "/api/admin/reviews/00000000-0000-4000-8000-000000000001", `{"status":"approved"}`}}
	for _, who := range []string{"", "ann", "unverf"} {
		for _, p := range paths {
			w := e.do(p.m, p.p, who, p.body)
			if w.Code != http.StatusNotFound || w.Body.String() != "404 page not found" {
				t.Errorf("%q %s %s = %d %q", who, p.m, p.p, w.Code, w.Body.String())
			}
		}
	}
	if w := e.do("GET", "/api/admin/reviews", "admin", ""); w.Code != 200 {
		t.Errorf("listed admin = %d", w.Code)
	}
	empty := newReviewEnv(t, true, nil)
	if w := empty.do("GET", "/api/admin/reviews", "admin", ""); w.Code != http.StatusNotFound {
		t.Errorf("empty list = %d", w.Code)
	}
	if middleware.NewAdminEmails([]string{" ", ""}).Count() != 0 {
		t.Error("blank entries are dropped")
	}
	if !middleware.NewAdminEmails([]string{"Boss@Example.com "}).Contains("boss@example.COM") {
		t.Error("case-insensitive")
	}
}

// Ticket acceptance: featured requires approved; rejection requires a reason;
// PATCH stamps moderated_by/at.
func TestAdminPatchRules(t *testing.T) {
	e := newReviewEnv(t, true, []string{"boss@example.com"})
	e.withJobs("ann", 1)
	e.do("PUT", "/api/reviews/me", "ann", goodReview)
	id := e.store.live["user-ann"].ID
	cases := []struct {
		body, code, errStr string
	}{
		{`{"featured":true}`, "422", "featured_requires_approved"},
		{`{"status":"rejected"}`, "422", "reject_reason_required"},
		{`{"status":"rejected","reject_reason":"mean"}`, "422", "reject_reason_required"},
		{`{"status":"private"}`, "422", "invalid_status"},
		{`{"bogus":1}`, "422", "invalid_patch"},
		{`{}`, "422", "invalid_patch"},
		{`{"locale":"!!"}`, "422", "invalid_patch"},
		{`{"featured_rank":-1}`, "422", "invalid_patch"},
	}
	for _, tc := range cases {
		w := e.do("PATCH", "/api/admin/reviews/"+id, "admin", tc.body)
		if w.Code != http.StatusUnprocessableEntity || decode(t, w)["error"] != tc.errStr {
			t.Errorf("%s = %d %s", tc.body, w.Code, w.Body.String())
		}
	}
	w := e.do("PATCH", "/api/admin/reviews/"+id, "admin", `{"status":"rejected","reject_reason":"spam"}`)
	got := decode(t, w)
	if w.Code != 200 || got["status"] != "rejected" || got["reject_reason"] != "spam" || got["moderated_by"] != "boss@example.com" || got["moderated_at"] == nil {
		t.Fatalf("reject = %d %v", w.Code, got)
	}
	w = e.do("PATCH", "/api/admin/reviews/"+id, "admin", `{"status":"approved","featured":true,"featured_rank":3,"locale":"pt-PT"}`)
	got = decode(t, w)
	if w.Code != 200 || got["featured"] != true || got["featured_rank"] != 3.0 || got["reject_reason"] != nil || got["locale"] != "pt-pt" {
		t.Fatalf("approve+feature = %d %v", w.Code, got)
	}
	if w := e.do("PATCH", "/api/admin/reviews/00000000-0000-4000-8000-000000000999", "admin", `{"status":"approved"}`); w.Code != http.StatusNotFound {
		t.Errorf("missing = %d", w.Code)
	}
	if w := e.do("PATCH", "/api/admin/reviews/not-a-uuid", "admin", `{"status":"approved"}`); w.Code != http.StatusNotFound {
		t.Errorf("bad id = %d", w.Code)
	}
}

func TestAdminListAndSummaryShape(t *testing.T) {
	e := newReviewEnv(t, true, []string{"boss@example.com"})
	e.withJobs("ann", 1)
	e.do("PUT", "/api/reviews/me", "ann", goodReview)
	got := decode(t, e.do("GET", "/api/admin/reviews?status=pending&limit=10", "admin", ""))
	items := got["reviews"].([]any)
	if len(items) != 1 || got["next_cursor"] != nil {
		t.Fatalf("list = %v", got)
	}
	it := items[0].(map[string]any)
	author := it["author"].(map[string]any)
	for _, k := range []string{"id", "user_id", "rating", "body", "status", "is_staff", "has_link", "featured_rank", "moderated_by", "moderated_at", "tier_at_submit"} {
		if _, ok := it[k]; !ok {
			t.Errorf("admin item lacks %q", k)
		}
	}
	if author["email"] != "user-ann@example.com" || author["completed_jobs"] != 3.0 || author["tier_now"] != "free" || author["signup_at"] == nil {
		t.Errorf("author = %v", author)
	}
	for _, q := range []string{"?status=nope", "?rating=9", "?featured=maybe", "?cursor=@@", "?limit=0"} {
		if w := e.do("GET", "/api/admin/reviews"+q, "admin", ""); w.Code != http.StatusBadRequest {
			t.Errorf("%s = %d", q, w.Code)
		}
	}
	cur := encodeReviewCursor(telemetry.Review{ID: "00000000-0000-4000-8000-000000000001", CreatedAt: revT0})
	if c, ok := decodeReviewCursor(cur); !ok || !c.CreatedAt.Equal(revT0) {
		t.Errorf("cursor round trip: %v %v", c, ok)
	}
	sum := decode(t, e.do("GET", "/api/admin/reviews/summary", "admin", ""))
	for _, k := range []string{"counts_by_status", "featured", "marquee_min", "rating_histogram", "avg_rating_all", "prompt_state"} {
		if _, ok := sum[k]; !ok {
			t.Errorf("summary lacks %q", k)
		}
	}
	if sum["marquee_min"] != 8.0 || sum["prompt_state"].(map[string]any)["shown_total"] != 7.0 {
		t.Errorf("summary = %v", sum)
	}
}

type fakeReviewExport struct {
	*fakeExport
}

func (f *fakeReviewExport) ExportReviewsForUser(context.Context, string) (*telemetry.ReviewExport, error) {
	del := revT0
	shown := revT0
	return &telemetry.ReviewExport{
		Reviews: []telemetry.Review{
			{ID: "r-2", Rating: 5, Body: "Second words of mine", Locale: "en", DisplayMode: "name_initial", DisplayName: "Ann B.", TierAtSubmit: "free", Status: "pending", Source: "result", CreatedAt: revT0, UpdatedAt: revT0},
			{ID: "r-1", Rating: 2, Locale: "en", DisplayMode: "anonymous", TierAtSubmit: "free", Status: "private", Source: "account", CreatedAt: revT0, UpdatedAt: revT0, DeletedAt: &del},
		},
		Prompt: reviews.PromptState{Shows: 2, LastShownAt: &shown, LastAction: "submitted"},
	}, nil
}

// Ticket acceptance: the account export includes reviews.
func TestExportIncludesReviewsJSON(t *testing.T) {
	f := &fakeReviewExport{&fakeExport{users: map[string]*models.User{"firebase-uid": {ID: "user-1", Tier: "free", CreatedAt: revT0}}}}
	gin.SetMode(gin.TestMode)
	h := NewAccountDataHandler(f.fakeExport, nil, services.NewJobManager(), quiet)
	h.now = func() time.Time { return revT0 }
	h.SetExport(ExportConfig{Store: f, OutputDir: t.TempDir()})
	gr := gin.New()
	gr.Use(func(c *gin.Context) {
		c.Set(middleware.CtxPrincipal, &middleware.Principal{UID: "firebase-uid"})
		c.Next()
	})
	gr.GET("/account/data/export", h.limitExport(), h.Export)
	w := call(gr, "GET", "/account/data/export", "", map[string]string{"X-Test-Signed": "1"})
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	for _, zf := range zr.File {
		if zf.Name != "reviews.json" {
			continue
		}
		rc, _ := zf.Open()
		raw, _ := io.ReadAll(rc)
		rc.Close()
		s := string(raw)
		for _, want := range []string{`"body": "Second words of mine"`, `"displayName": "Ann B."`, `"planAtReview": "free"`, `"deletedAt": "2026-11-29T12:00:00Z"`, `"timesAsked": 2`, `"lastAnswer": "submitted"`} {
			if !strings.Contains(s, want) {
				t.Errorf("reviews.json lacks %s: %s", want, s)
			}
		}
		return
	}
	t.Fatal("reviews.json missing from the export")
}
