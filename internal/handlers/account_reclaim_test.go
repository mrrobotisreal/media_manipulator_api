package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/retention"
	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// MM234: a job the user deleted came back in History after the next sign-in
// sync. These tests drive the real routes in order: DELETE /jobs/:id (or
// delete-all, or DELETE /account), then POST /account/sync with the same
// X-MM-Session-ID, then GET /account/history.

// --- unit: the delete hands the row to DetachJob, and the claim skips it -----

// reclaimFake is the job table as the delete and the claim see it. DetachJob and
// the claim mirror the pinned SQL (internal/telemetry deletion_detach_test.go,
// retention_store_test.go): detach clears user AND session; the claim takes
// rows WHERE session_id = $2 AND user_id IS NULL.
type reclaimFake struct {
	fakeData
	rows map[string]*reclaimRow
}

type reclaimRow struct{ user, session string }

func (f *reclaimFake) DetachJob(ctx context.Context, id string) error {
	_ = f.fakeData.DetachJob(ctx, id)
	if r, ok := f.rows[id]; ok {
		r.user, r.session = "", ""
	}
	return nil
}

func (f *reclaimFake) ClaimSessionForUser(_ context.Context, userID, session string, _ int, _ time.Time) (telemetry.ClaimResult, error) {
	var res telemetry.ClaimResult
	for _, r := range f.rows {
		if r.session != "" && r.session == session && r.user == "" {
			r.user = userID
			res.Jobs++
		}
	}
	return res, nil
}

func (f *reclaimFake) history(userID string) []string {
	var out []string
	for id, r := range f.rows {
		if r.user == userID {
			out = append(out, id)
		}
	}
	return out
}

func TestDeletedJobIsNotReclaimedBySignInSync(t *testing.T) {
	const sess = "dddddddd-0000-0000-0000-000000000001"
	other := "bbbbbbbb-0000-0000-0000-000000000002"
	f := &reclaimFake{
		fakeData: fakeData{rec: telemetry.JobRecord{Found: true, UserIDs: []string{"user-1"}, Sessions: []string{sess}}},
		rows:     map[string]*reclaimRow{dJob: {"user-1", sess}, other: {"user-1", sess}},
	}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(middleware.CtxPrincipal, &middleware.Principal{UID: "firebase-uid"})
		c.Next()
	})
	r.Use(middleware.TierContext(middleware.TierConfig{Store: &jobRecordStore{user: owner1}, Registry: tiers.New(&config.Config{})}, true))
	r.DELETE("/jobs/:jobId", NewDataHandler(f, f, services.NewJobManager(), quiet).DeleteJob)

	if w := call(r, "DELETE", "/jobs/"+dJob, "", map[string]string{"X-MM-Session-ID": sess}); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if len(f.detached) != 1 || f.detached[0] != dJob {
		t.Fatalf("the delete must detach exactly this job row: %v", f.detached)
	}
	res := claimOnSignIn(context.Background(), f, quiet, owner1, sess, time.Now())
	if res.Jobs != 0 {
		t.Fatalf("the sign-in claim took back %d deleted job(s)", res.Jobs)
	}
	if got := f.history("user-1"); len(got) != 1 || got[0] != other {
		t.Fatalf("history after delete + sync = %v, want only %s", got, other)
	}
}

// --- integration: the real routes on a throwaway Postgres --------------------

// reclaimDB opens MM_CLAIM_TEST_DSN (a migrated _tmp/_it database) or skips.
func reclaimDB(t *testing.T) (*pgxpool.Pool, *telemetry.Store) {
	t.Helper()
	dsn := os.Getenv("MM_CLAIM_TEST_DSN")
	if dsn == "" {
		t.Skip("MM_CLAIM_TEST_DSN not set; the real SQL is not exercised")
	}
	if !strings.Contains(dsn, "_tmp") && !strings.Contains(dsn, "_it") {
		t.Fatal("refusing a DSN that is not a throwaway (_tmp / _it) database")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, telemetry.NewStore(pool, &config.Config{TelemetryWriteTimeout: 5 * time.Second}, quiet)
}

// reclaimServer mounts sync, history, delete-job, delete-all and delete-account
// on one router. X-Test-UID picks the signed-in Firebase uid.
func reclaimServer(t *testing.T, store *telemetry.Store, outDir string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{OutputDir: outDir, UploadDir: outDir}
	jm := services.NewJobManager()
	sweeper := retention.NewSweeper(store, retention.OSDisk{}, nil, nil, nil, quiet,
		retention.SweepConfig{UploadDir: outDir, OutputDir: outDir})
	acct := NewAccountHandler(store, tiers.New(cfg), cfg, quiet, nil, nil)
	data := NewDataHandler(store, sweeper, jm, quiet)
	adh := NewAccountDataHandler(store, sweeper, jm, quiet)
	adh.SetAccountDeletion(AccountDeleteConfig{Store: store, Expirer: sweeper, Firebase: noFirebase{}})

	r := gin.New()
	r.Use(func(c *gin.Context) {
		if uid := c.GetHeader("X-Test-UID"); uid != "" {
			c.Set(middleware.CtxPrincipal, &middleware.Principal{UID: uid, Email: uid + "@example.com",
				EmailVerified: true, AuthTime: time.Now().Unix()})
		}
		c.Next()
	})
	r.Use(middleware.TierContext(middleware.TierConfig{Store: store, Registry: tiers.New(cfg)}, true))
	r.POST("/account/sync", acct.Sync)
	r.GET("/account/history", acct.History)
	r.DELETE("/jobs/:jobId", data.DeleteJob)
	r.POST("/account/data/delete-all", adh.DeleteAll)
	r.DELETE("/account", adh.DeleteAccount)
	return r
}

type noFirebase struct{}

func (noFirebase) DeleteUser(context.Context, string) error { return nil }

type reclaimFixture struct {
	t       *testing.T
	pool    *pgxpool.Pool
	r       *gin.Engine
	session string
	jobs    []string
	uids    []string
}

func newReclaimFixture(t *testing.T) *reclaimFixture {
	pool, store := reclaimDB(t)
	f := &reclaimFixture{t: t, pool: pool, r: reclaimServer(t, store, t.TempDir()), session: uuid.NewString()}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM mm_retained_objects WHERE job_id = ANY($1::uuid[])`, f.jobs)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_conversion_jobs WHERE job_id = ANY($1::uuid[])`, f.jobs)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_retained_objects WHERE owner_user_id IN (SELECT id FROM mm_users WHERE firebase_uid = ANY($1))`, f.uids)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_user_settings WHERE user_id IN (SELECT id FROM mm_users WHERE firebase_uid = ANY($1))`, f.uids)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_users WHERE firebase_uid = ANY($1)`, f.uids)
		hashes := make([]string, 0, len(f.uids))
		for _, u := range f.uids {
			hashes = append(hashes, telemetry.UIDHash(u))
		}
		_, _ = pool.Exec(ctx, `DELETE FROM mm_account_deletions WHERE firebase_uid_hash = ANY($1)`, hashes)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_notify_outbox WHERE type = 'signup' AND created_at > now() - interval '1 hour'`)
	})
	return f
}

func (f *reclaimFixture) do(method, path, uid, body string) (int, string) {
	f.t.Helper()
	w := call(f.r, method, path, body, map[string]string{"X-Test-UID": uid, "X-MM-Session-ID": f.session})
	return w.Code, w.Body.String()
}

// signIn is POST /account/sync (creates the account on first call, then claims).
func (f *reclaimFixture) signIn(uid string) string {
	f.t.Helper()
	f.uids = append(f.uids, uid)
	code, body := f.do("POST", "/account/sync", uid, `{}`)
	if code != http.StatusOK {
		f.t.Fatalf("sync %s: %d %s", uid, code, body)
	}
	var out struct {
		User *models.User `json:"user"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.User == nil {
		f.t.Fatalf("sync body: %s", body)
	}
	return out.User.ID
}

// job inserts a completed job of the session (owned by userID, or a guest job)
// with a live output_dir ledger row, as a finished job has.
func (f *reclaimFixture) job(userID string) string {
	f.t.Helper()
	id := uuid.NewString()
	f.jobs = append(f.jobs, id)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `INSERT INTO mm_conversion_jobs (job_id, session_id, user_id, status, tool, mode, result_file_name, owner_tier)
		VALUES ($1::uuid, $2::uuid, nullif($3, '')::uuid, 'completed', 'mm234', 'm', 'holiday.png', 'pro')`, id, f.session, userID); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO mm_retained_objects (owner_user_id, owner_session_id, kind, locator, job_id, created_at, expires_at)
		VALUES (nullif($1, '')::uuid, $2, 'output_dir', $3, $4::uuid, now(), now() + interval '30 days')`, userID, f.session, id, id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *reclaimFixture) history(uid string) []string {
	f.t.Helper()
	code, body := f.do("GET", "/account/history", uid, "")
	if code != http.StatusOK {
		f.t.Fatalf("history: %d %s", code, body)
	}
	var out historyResponse
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		f.t.Fatal(err)
	}
	ids := make([]string, 0, len(out.Entries))
	for _, e := range out.Entries {
		ids = append(ids, e.JobID)
	}
	return ids
}

// Acceptance 2 + 3: delete one job, sync again with the same session, and
// History no longer lists it (a guest job of that session is still claimed).
func TestDeleteThenSyncKeepsJobOutOfHistoryPostgres(t *testing.T) {
	f := newReclaimFixture(t)
	uid := "fb-" + uuid.NewString()
	user := f.signIn(uid)
	deleted, kept := f.job(user), f.job(user)
	if got := f.history(uid); len(got) != 2 {
		t.Fatalf("history before delete = %v", got)
	}
	if code, body := f.do("DELETE", "/jobs/"+deleted, uid, ""); code != http.StatusOK || !strings.Contains(body, `"pending":0`) {
		t.Fatalf("delete: %d %s", code, body)
	}
	guest := f.job("")
	f.signIn(uid) // the phone's next launch / the web's next session restore
	got := f.history(uid)
	if len(got) != 2 || !containsAll(got, kept, guest) || containsAll(got, deleted) {
		t.Fatalf("history after delete + sync = %v, want %s and the claimed guest job %s, never %s", got, kept, guest, deleted)
	}
	f.signIn(uid)
	if got := f.history(uid); len(got) != 2 || containsAll(got, deleted) {
		t.Fatalf("a second sync brought the deleted job back: %v", got)
	}
}

// "Delete all my files" detaches every job row; a sync afterwards claims none.
func TestDeleteAllThenSyncLeavesHistoryEmptyPostgres(t *testing.T) {
	f := newReclaimFixture(t)
	uid := "fb-" + uuid.NewString()
	user := f.signIn(uid)
	f.job(user)
	f.job(user)
	if code, body := f.do("POST", "/account/data/delete-all", uid, `{"confirm":"DELETE"}`); code != http.StatusOK || !strings.Contains(body, `"jobs":2`) {
		t.Fatalf("delete-all: %d %s", code, body)
	}
	f.signIn(uid)
	if got := f.history(uid); len(got) != 0 {
		t.Fatalf("history after delete-all + sync = %v, want empty", got)
	}
}

// Account deletion, then a DIFFERENT account signs in on the same session: none
// of the deleted account's job rows reach the new account's History.
func TestAccountDeletionThenNewAccountOnSameSessionPostgres(t *testing.T) {
	f := newReclaimFixture(t)
	oldUID := "fb-" + uuid.NewString()
	old := f.signIn(oldUID)
	f.job(old)
	f.job(old)
	if code, body := f.do("DELETE", "/account", oldUID, `{"confirm":"DELETE MY ACCOUNT"}`); code != http.StatusOK || !strings.Contains(body, `"status":"completed"`) {
		t.Fatalf("delete account: %d %s", code, body)
	}
	newUID := "fb-" + uuid.NewString()
	f.signIn(newUID)
	if got := f.history(newUID); len(got) != 0 {
		t.Fatalf("a new account on the same session sees %v of a deleted account's jobs", got)
	}
}

func containsAll(have []string, want ...string) bool {
	set := map[string]bool{}
	for _, h := range have {
		set[h] = true
	}
	for _, w := range want {
		if !set[w] {
			return false
		}
	}
	return true
}
