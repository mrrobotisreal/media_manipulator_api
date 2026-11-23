package telemetry

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/notifyoutbox"
)

// savepointTx is the slice of a pgx nested transaction (a SAVEPOINT) the
// sign-up outbox write uses; a unit test fakes it.
type savepointTx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// totalUsersQuery is signup.total_users, read in the account-sync transaction
// after the new row is inserted (so it includes it).
const totalUsersQuery = `SELECT count(*) FROM mm_users`

// SignupOutboxBuilder builds the signup outbox row for a newly created
// account; totalUsers is counted in the same transaction.
type SignupOutboxBuilder func(u *models.User, totalUsers int64) notifyoutbox.Event

// UpsertUserWithOutbox is UpsertUser plus, when the call CREATED the account,
// the notify outbox `signup` row in the same transaction (AA16).
//
// Non-billing rule (API_OUTBOX_AND_METRICS.md §2): the outbox write never
// changes the caller-visible result. It runs under a SAVEPOINT (pgx's nested
// transaction); if the count or the insert fails, the transaction rolls back
// to the savepoint, the account row still commits, and the failure is logged
// (type only, no user data) and counted in
// mm_notify_outbox_write_failures_total{type="signup"}. A nil build is plain
// UpsertUser in a transaction.
func (s *Store) UpsertUserWithOutbox(ctx context.Context, in UserSyncInput, build SignupOutboxBuilder) (*models.User, bool, error) {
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

	user, created, err := scanUserWithCreated(tx.QueryRow(ctx, upsertUserQuery,
		in.FirebaseUID, in.Email, in.EmailVerified, in.DisplayName, in.SignupSource, in.Locale))
	if err != nil {
		return nil, false, err
	}
	begin := func(ctx context.Context) (savepointTx, error) { return tx.Begin(ctx) }
	s.signupOutboxAfterUpsert(ctx, created, begin, user, build)
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return user, created, nil
}

// signupOutboxAfterUpsert writes the signup row only when the upsert created
// the account; a failure is logged (no user data) and swallowed.
func (s *Store) signupOutboxAfterUpsert(ctx context.Context, created bool, begin func(context.Context) (savepointTx, error), user *models.User, build SignupOutboxBuilder) {
	if !created || build == nil {
		return
	}
	if err := insertSignupOutbox(ctx, begin, user, build); err != nil {
		s.logErr("notify outbox signup row (account kept)", err, "type", notifyoutbox.TypeSignup)
	}
}

// insertSignupOutbox counts the users and inserts the row under a savepoint
// of tx. On any failure it rolls back to the savepoint, so the outer
// transaction (the account row) stays committable, counts the failure once
// and returns it.
func insertSignupOutbox(ctx context.Context, begin func(context.Context) (savepointTx, error), user *models.User, build SignupOutboxBuilder) error {
	sp, err := begin(ctx) // SAVEPOINT
	if err != nil {
		notifyoutbox.RecordWriteFailure(notifyoutbox.TypeSignup)
		return err
	}
	var total int64
	if err := sp.QueryRow(ctx, totalUsersQuery).Scan(&total); err != nil {
		_ = sp.Rollback(ctx) // ROLLBACK TO SAVEPOINT
		notifyoutbox.RecordWriteFailure(notifyoutbox.TypeSignup)
		return err
	}
	ev := build(user, total)
	ev.Type, ev.TestMode = notifyoutbox.TypeSignup, false
	if err := notifyoutbox.Insert(ctx, sp, ev); err != nil { // Insert counts its own failure
		_ = sp.Rollback(ctx)
		return err
	}
	return sp.Commit(ctx) // RELEASE SAVEPOINT
}
