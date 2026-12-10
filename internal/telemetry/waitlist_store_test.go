package telemetry

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrrobotisreal/media_manipulator_api/internal/waitlist"
)

// MM180: SQL pins of the waitlist store, plus a real round trip when
// MM_WAITLIST_TEST_DSN points at a throwaway, migrated database (its name must
// contain _tmp or _it: the test inserts and deletes rows).

func TestWaitlistSQLPins(t *testing.T) {
	if !strings.Contains(waitlistLockSQL, "FOR UPDATE") || !strings.Contains(waitlistLockSQL, "WHERE email = $1") {
		t.Error("a join locks the address's row")
	}
	if !strings.Contains(waitlistInsertSQL, "ON CONFLICT DO NOTHING") {
		t.Error("a racing first join must not fail the request")
	}
	if !strings.Contains(waitlistResendSQL, "android = android OR $2") || !strings.Contains(waitlistResendSQL, "ios = ios OR $3") ||
		!strings.Contains(waitlistResendSQL, "confirmed_at IS NULL") || !strings.Contains(waitlistResendSQL, "confirm_sends = confirm_sends + 1") {
		t.Errorf("a resend only adds boxes, only to an unconfirmed row, and counts: %s", waitlistResendSQL)
	}
	if !strings.Contains(waitlistConfirmSQL, "COALESCE(confirmed_at, $2)") || !strings.Contains(waitlistConfirmSQL, "WHERE confirm_token_hash = $1") {
		t.Error("confirm keeps the first time and matches the token hash")
	}
	if !strings.HasPrefix(waitlistUnsubscribeSQL, "DELETE FROM mm_app_waitlist WHERE unsubscribe_token_hash = $1") {
		t.Errorf("unsubscribe deletes the row: %s", waitlistUnsubscribeSQL)
	}
	if !strings.HasPrefix(waitlistDeleteUserSQL, "DELETE FROM mm_app_waitlist WHERE email = (SELECT lower(btrim(u.email)) FROM mm_users u WHERE u.id = $1::uuid)") {
		t.Errorf("account delete removes the row holding the account's email: %s", waitlistDeleteUserSQL)
	}
	if !strings.Contains(waitlistExportSQL, "u.email_verified") {
		t.Error("the export lists the row for a verified email only")
	}
	if strings.Contains(waitlistSummarySQL, "email,") || strings.Contains(waitlistSummarySQL, "SELECT email") {
		t.Error("the summary never selects an address")
	}
	if !strings.Contains(waitlistUndoInsertSQL, "confirmed_at IS NULL") || !strings.Contains(waitlistUndoResendSQL, "confirmed_at IS NULL") {
		t.Error("a rollback never touches a confirmed row")
	}
	s := &Store{}
	if _, err := s.JoinWaitlist(context.Background(), WaitlistJoin{}, time.Now()); err != ErrNoStore {
		t.Errorf("join without a pool: %v", err)
	}
	if _, err := s.WaitlistSummary(context.Background()); err != ErrNoStore {
		t.Errorf("summary without a pool: %v", err)
	}
	if _, err := s.ExportWaitlistForUser(context.Background(), "u"); err != ErrNoStore {
		t.Errorf("export without a pool: %v", err)
	}
}

// MM180: the two purge rules delete (never update) rows, batch-limited.
func TestPurgeAppWaitlistRules(t *testing.T) {
	r, ok := purgeRules[PurgeAppWaitlistUnconfirmed]
	if !ok || r.table != "mm_app_waitlist" || r.set != "" || r.where != "confirmed_at IS NULL AND confirm_sent_at < $1" {
		t.Errorf("app_waitlist_unconfirmed = %+v", r)
	}
	e, ok := purgeRules[PurgeAppWaitlistExpired]
	if !ok || e.table != "mm_app_waitlist" || e.set != "" || e.where != "created_at < $1" {
		t.Errorf("app_waitlist_expired = %+v", e)
	}
	for _, rule := range []purgeRule{r, e} {
		if sql := purgeSQL(rule); !strings.HasPrefix(sql, "DELETE FROM mm_app_waitlist") || !strings.Contains(sql, "LIMIT $2") {
			t.Errorf("must be a bounded DELETE: %s", sql)
		}
	}
	names := strings.Join(PurgeRuleNames(), ",")
	if !strings.Contains(names, PurgeAppWaitlistUnconfirmed) || !strings.Contains(names, PurgeAppWaitlistExpired) {
		t.Errorf("the purger must run both waitlist rules: %s", names)
	}
}

func TestWaitlistStoreRoundTrip(t *testing.T) {
	dsn := os.Getenv("MM_WAITLIST_TEST_DSN")
	if dsn == "" {
		t.Skip("MM_WAITLIST_TEST_DSN not set; the real SQL is not exercised")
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
	addr := strings.ToLower(uuid.NewString()) + "@example.com"
	user := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO mm_users (id, firebase_uid, email, email_verified, created_at) VALUES ($1::uuid, $2, $3, true, now())`,
		user, "fb-"+user, strings.ToUpper(addr)); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM mm_users WHERE id = $1::uuid`, user) }()
	now := time.Now().UTC().Truncate(time.Second)
	c1, h1, _ := waitlist.NewToken()
	_, u1, _ := waitlist.NewToken()
	act, err := s.JoinWaitlist(ctx, WaitlistJoin{Email: addr, Platforms: waitlist.Platforms{Android: true}, Locale: "en-us",
		Source: "home", ConsentVersion: waitlist.ConsentTextVersion, ConfirmHash: h1, UnsubHash: u1}, now)
	if err != nil || act != waitlist.ActionInserted {
		t.Fatalf("join: %v %v", act, err)
	}
	if _, found, err := s.ConfirmWaitlist(ctx, waitlist.HashToken(c1), now); err != nil || !found {
		t.Fatalf("confirm: %v %v", found, err)
	}
	if e, err := s.ExportWaitlistForUser(ctx, user); err != nil || e == nil || e.Email != addr || e.ConfirmedAt == nil {
		t.Fatalf("export: %+v %v", e, err)
	}
	if _, _, err := s.DeleteUserSettingsAndGrants(ctx, user); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM mm_app_waitlist WHERE email = $1`, addr).Scan(&n)
	if n != 0 {
		t.Error("account deletion must delete the row holding the account's email")
	}
	// Unconfirmed rows go after 7 days.
	_, h2, _ := waitlist.NewToken()
	_, u2, _ := waitlist.NewToken()
	old := now.Add(-8 * 24 * time.Hour)
	if _, err := s.JoinWaitlist(ctx, WaitlistJoin{Email: "x" + addr, Platforms: waitlist.Platforms{IOS: true}, Locale: "en-us",
		Source: "footer", ConsentVersion: waitlist.ConsentTextVersion, ConfirmHash: h2, UnsubHash: u2}, old); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PurgeBatch(ctx, PurgeAppWaitlistUnconfirmed, now.Add(-waitlist.UnconfirmedRetention), 1000, false); err != nil || n < 1 {
		t.Errorf("purge unconfirmed: %d %v", n, err)
	}
}

// waitlistTx is a reviewDeleteTx that answers the table probe and records the
// delete.
type waitlistTx struct {
	exists bool
	execs  []string
	args   [][]any
}

type boolRow struct{ v bool }

func (r boolRow) Scan(dest ...any) error { *(dest[0].(*bool)) = r.v; return nil }

func (f *waitlistTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.execs, f.args = append(f.execs, sql), append(f.args, args)
	return pgconn.NewCommandTag("DELETE 1"), nil
}
func (f *waitlistTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if sql != waitlistTableExistsSQL {
		return boolRow{}
	}
	return boolRow{v: f.exists}
}

// MM180 acceptance 2: account deletion removes the waitlist row holding the
// account's email (inside the settings step's transaction), and a binary
// deployed before the migration still deletes accounts.
func TestDeleteUserWaitlist(t *testing.T) {
	tx := &waitlistTx{exists: true}
	n, err := deleteUserWaitlist(context.Background(), tx, "11111111-1111-4111-8111-111111111111")
	if err != nil || n != 1 || len(tx.execs) != 1 || tx.execs[0] != waitlistDeleteUserSQL || tx.args[0][0] != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("delete: %d %v %v", n, err, tx.execs)
	}
	pre := &waitlistTx{exists: false}
	if n, err := deleteUserWaitlist(context.Background(), pre, "u"); err != nil || n != 0 || len(pre.execs) != 0 {
		t.Errorf("pre-migration: %d %v %v", n, err, pre.execs)
	}
}
