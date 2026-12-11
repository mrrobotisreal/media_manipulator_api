package telemetry

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MM234: a deleted job came back in History. DetachJob cleared user_id but kept
// session_id, and the next POST /api/account/sync ran claimJobsQuery, which takes
// every NULL-user row of the session. A detached row now loses its session link
// too, so the claim (session_id::text = $2) can never match it again.

func TestDetachStatementsClearUserAndSession(t *testing.T) {
	for name, q := range map[string]string{"DetachJob": detachJobQuery, "DetachUserJobs": detachUserJobsQuery} {
		for _, want := range []string{"UPDATE mm_conversion_jobs", "user_id = NULL", "session_id = NULL"} {
			if !strings.Contains(q, want) {
				t.Errorf("%s must contain %q: %s", name, want, q)
			}
		}
	}
	if !strings.Contains(detachJobQuery, "WHERE job_id = $1::uuid") {
		t.Errorf("DetachJob must touch exactly one job: %s", detachJobQuery)
	}
	if !strings.Contains(detachUserJobsQuery, "WHERE user_id = $1::uuid") {
		t.Errorf("DetachUserJobs must touch exactly the user's jobs: %s", detachUserJobsQuery)
	}
	// The anonymize half of an account delete stays (MM24).
	for _, want := range []string{"result_s3_key = NULL", "result_file_name = NULL", "options = options - $2::text[]"} {
		if !strings.Contains(detachUserJobsQuery, want) {
			t.Errorf("DetachUserJobs lost %q", want)
		}
	}
	// The claim can only ever match a row that still has a session.
	if !strings.Contains(claimJobsQuery, "session_id::text = $2") {
		t.Errorf("job claim is no longer keyed on the session: %s", claimJobsQuery)
	}
}

// TestDetachedRowsAreNeverReclaimedPostgres runs the real SQL on a throwaway
// database (MM_CLAIM_TEST_DSN, name containing _tmp or _it, migrated with
// `go run ./internal/migrations up`). Skipped otherwise.
func TestDetachedRowsAreNeverReclaimedPostgres(t *testing.T) {
	dsn := os.Getenv("MM_CLAIM_TEST_DSN")
	if dsn == "" {
		t.Skip("MM_CLAIM_TEST_DSN not set; the real SQL is not exercised")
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
	now := time.Now().UTC()

	var users, jobs, projects []string
	session := uuid.NewString()
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM mm_retained_objects WHERE owner_session_id = $1 OR owner_user_id = ANY($2::uuid[])`, session, users)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_conversion_jobs WHERE job_id = ANY($1::uuid[])`, jobs)
		_, _ = pool.Exec(ctx, `DELETE FROM studio_projects WHERE id = ANY($1::uuid[]) OR session_id = $2`, projects, session)
		_, _ = pool.Exec(ctx, `DELETE FROM mm_users WHERE id = ANY($1::uuid[])`, users)
	}()
	newUser := func() string {
		id := uuid.NewString()
		users = append(users, id)
		if _, err := pool.Exec(ctx, `INSERT INTO mm_users (id, firebase_uid, email) VALUES ($1::uuid, $2, $3)`, id, "fb-"+id, id+"@example.com"); err != nil {
			t.Fatal(err)
		}
		return id
	}
	newJob := func(user string) string {
		id := uuid.NewString()
		jobs = append(jobs, id)
		if _, err := pool.Exec(ctx, `INSERT INTO mm_conversion_jobs (job_id, session_id, user_id, status, tool, mode, result_file_name)
			VALUES ($1::uuid, $2::uuid, nullif($3, '')::uuid, 'completed', 'mm234', 'm', 'holiday.png')`, id, session, user); err != nil {
			t.Fatal(err)
		}
		return id
	}
	history := func(user string) []string {
		t.Helper()
		rows, _, err := s.ConversionHistoryForUser(ctx, user, 50, 0)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, r := range rows {
			ids = append(ids, r.JobID)
		}
		return ids
	}
	claim := func(user string) ClaimResult {
		t.Helper()
		res, err := s.ClaimSessionForUser(ctx, user, session, 4320, now)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// 1. Delete one job (DELETE /api/jobs/:id → DetachJob), then sync: it stays gone.
	alice := newUser()
	deleted := newJob(alice)
	kept := newJob(alice)
	if err := s.DetachJob(ctx, deleted); err != nil {
		t.Fatal(err)
	}
	var sess *string
	if err := pool.QueryRow(ctx, `SELECT session_id::text FROM mm_conversion_jobs WHERE job_id = $1::uuid`, deleted).Scan(&sess); err != nil || sess != nil {
		t.Fatalf("detached row keeps a session link: %v %v", sess, err)
	}
	if res := claim(alice); res.Jobs != 0 {
		t.Fatalf("sync reclaimed %d deleted job(s)", res.Jobs)
	}
	if got := history(alice); len(got) != 1 || got[0] != kept {
		t.Fatalf("history after delete + sync = %v, want only %s", got, kept)
	}

	// A guest job of the same session (never deleted) is still claimed.
	guest := newJob("")
	if res := claim(alice); res.Jobs != 1 {
		t.Fatalf("an undeleted guest job must still be claimed: %+v", res)
	}

	// 2. Account deletion (DetachUserJobs), then a NEW account signs in on the
	// same session: none of the old account's rows reach it.
	if n, err := s.DetachUserJobs(ctx, alice); err != nil || n != 2 {
		t.Fatalf("detach user jobs = %d, %v", n, err)
	}
	bob := newUser()
	if res := claim(bob); res.Jobs != 0 {
		t.Fatalf("a new account claimed %d of a deleted account's jobs", res.Jobs)
	}
	if got := history(bob); len(got) != 0 {
		t.Fatalf("new account's history = %v, want empty", got)
	}
	_ = guest

	// 3. Decision 3: a deleted Darkroom project is gone as a row, and a deleted
	// ledger object (deleted_at set) is never claimed.
	var proj string
	if err := pool.QueryRow(ctx, `INSERT INTO studio_projects (session_id, name) VALUES ($1, 'p') RETURNING id::text`, session).Scan(&proj); err != nil {
		t.Fatal(err)
	}
	projects = append(projects, proj)
	if _, err := s.DeleteStudioProjectRows(ctx, proj); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO mm_retained_objects (owner_session_id, kind, locator, created_at, expires_at, deleted_at)
		VALUES ($1, 'output_dir', $2, now(), now() + interval '1 day', now())`, session, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	carol := newUser()
	if res := claim(carol); res.Projects != 0 || res.Objects != 0 || res.Jobs != 0 {
		t.Fatalf("deleted rows were claimed: %+v", res)
	}
}
