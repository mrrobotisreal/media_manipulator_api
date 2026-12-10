package telemetry

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrrobotisreal/media_manipulator_api/internal/waitlist"
)

// MM180 app waitlist: mm_app_waitlist, one row per address, double opt-in.
// The rules (normalisation, the repeat decision, windows) live in the pure
// internal/waitlist package; this file reads and writes rows.
//
// Retention: not ledgered in mm_retained_objects. The cleanup purger deletes
// unconfirmed rows 7 days after their last confirmation email and every row 24
// months after it was created (purge_store.go rules app_waitlist_*);
// unsubscribe deletes the row (UnsubscribeWaitlist); account deletion deletes
// the row holding the account's email (deleteUserWaitlist, in
// DeleteUserSettingsAndGrants); the account export lists it when the account's
// email is verified (ExportWaitlistForUser).

// WaitlistJoin is one join request, already validated. The token hashes are
// minted by the caller; only they are stored.
type WaitlistJoin struct {
	Email          string
	Platforms      waitlist.Platforms
	Locale         string
	Source         string
	ConsentVersion string
	ConfirmHash    string
	UnsubHash      string
}

// WaitlistEntry is one row as the export and the confirm route see it.
type WaitlistEntry struct {
	Email          string
	Android        bool
	IOS            bool
	Locale         string
	Source         string
	ConsentVersion string
	CreatedAt      time.Time
	ConfirmedAt    *time.Time
}

// WaitlistSummary is the admin count (GET /api/admin/waitlist/summary).
type WaitlistSummary struct {
	Confirmed          int
	Unconfirmed        int
	AndroidConfirmed   int
	AndroidUnconfirmed int
	IOSConfirmed       int
	IOSUnconfirmed     int
	FromHome           int
	FromFooter         int
}

const (
	waitlistTableExistsSQL = `SELECT to_regclass('public.mm_app_waitlist') IS NOT NULL`

	waitlistLockSQL = `SELECT confirmed_at IS NOT NULL, confirm_sent_at, confirm_sends
FROM mm_app_waitlist WHERE email = $1 FOR UPDATE`

	// waitlistInsertSQL: a racing first request for the same address inserts
	// nothing and is treated as a repeat inside the resend window.
	waitlistInsertSQL = `INSERT INTO mm_app_waitlist
  (email, android, ios, locale, source, consent_version, created_at, confirm_sent_at, confirm_sends, confirm_token_hash, unsubscribe_token_hash)
VALUES ($1, $2, $3, $4, $5, $6, $7, $7, 1, $8, $9)
ON CONFLICT DO NOTHING`

	// waitlistResendSQL: an unconfirmed row gets the new boxes added, the newest
	// locale and consent version, and fresh tokens (the newest email's links
	// are the ones that work). The source of the first request stays.
	waitlistResendSQL = `UPDATE mm_app_waitlist
SET android = android OR $2, ios = ios OR $3, locale = $4, consent_version = $5,
    confirm_sent_at = $6, confirm_sends = confirm_sends + 1,
    confirm_token_hash = $7, unsubscribe_token_hash = $8
WHERE email = $1 AND confirmed_at IS NULL`

	// waitlistConfirmSQL: a second click keeps the first confirmation time.
	waitlistConfirmSQL = `UPDATE mm_app_waitlist
SET confirmed_at = COALESCE(confirmed_at, $2)
WHERE confirm_token_hash = $1
RETURNING locale`

	waitlistUnsubscribeSQL = `DELETE FROM mm_app_waitlist WHERE unsubscribe_token_hash = $1 RETURNING locale`

	waitlistSummarySQL = `SELECT
  count(*) FILTER (WHERE confirmed_at IS NOT NULL),
  count(*) FILTER (WHERE confirmed_at IS NULL),
  count(*) FILTER (WHERE android AND confirmed_at IS NOT NULL),
  count(*) FILTER (WHERE android AND confirmed_at IS NULL),
  count(*) FILTER (WHERE ios AND confirmed_at IS NOT NULL),
  count(*) FILTER (WHERE ios AND confirmed_at IS NULL),
  count(*) FILTER (WHERE source = 'home'),
  count(*) FILTER (WHERE source = 'footer')
FROM mm_app_waitlist`

	// waitlistUserEmailWhere matches the row holding an account's email.
	waitlistUserEmailWhere = `email = (SELECT lower(btrim(u.email)) FROM mm_users u WHERE u.id = $1::uuid)`

	// waitlistDeleteUserSQL is the account-delete hook.
	waitlistDeleteUserSQL = `DELETE FROM mm_app_waitlist WHERE ` + waitlistUserEmailWhere

	// waitlistExportSQL lists the row for a VERIFIED account email only: an
	// unverified address may belong to someone else, whose sign-up must not
	// show up in a stranger's export.
	waitlistExportSQL = `SELECT email, android, ios, locale, source, consent_version, created_at, confirmed_at
FROM mm_app_waitlist
WHERE ` + waitlistUserEmailWhere + `
  AND EXISTS (SELECT 1 FROM mm_users u WHERE u.id = $1::uuid AND u.email_verified)`
)

// JoinWaitlist applies one join request and reports what it did. A new
// address is inserted (ActionInserted); an address already on the list follows
// waitlist.DecideRepeat. The caller answers 202 whatever the action, and sends
// the confirmation email only when the action says so.
func (s *Store) JoinWaitlist(ctx context.Context, in WaitlistJoin, now time.Time) (waitlist.Action, error) {
	if !s.Enabled() {
		return waitlist.ActionNone, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return waitlist.ActionNone, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var e waitlist.Existing
	err = tx.QueryRow(ctx, waitlistLockSQL, in.Email).Scan(&e.Confirmed, &e.ConfirmSentAt, &e.ConfirmSends)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		tag, err := tx.Exec(ctx, waitlistInsertSQL, in.Email, in.Platforms.Android, in.Platforms.IOS, in.Locale, in.Source,
			in.ConsentVersion, now, in.ConfirmHash, in.UnsubHash)
		if err != nil {
			return waitlist.ActionNone, err
		}
		if tag.RowsAffected() == 0 {
			return waitlist.ActionNone, tx.Commit(ctx)
		}
		return waitlist.ActionInserted, tx.Commit(ctx)
	case err != nil:
		return waitlist.ActionNone, err
	}
	action := waitlist.DecideRepeat(e, now)
	if action != waitlist.ActionResent {
		return waitlist.ActionNone, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, waitlistResendSQL, in.Email, in.Platforms.Android, in.Platforms.IOS, in.Locale,
		in.ConsentVersion, now, in.ConfirmHash, in.UnsubHash); err != nil {
		return waitlist.ActionNone, err
	}
	return action, tx.Commit(ctx)
}

// ConfirmWaitlist marks the row holding the confirm token as confirmed. found
// is false for an unknown (or swept) token; locale is the row's.
func (s *Store) ConfirmWaitlist(ctx context.Context, confirmHash string, now time.Time) (locale string, found bool, err error) {
	if !s.Enabled() {
		return "", false, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	err = s.Pool.QueryRow(ctx, waitlistConfirmSQL, confirmHash, now).Scan(&locale)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return locale, err == nil, err
}

// UnsubscribeWaitlist deletes the row holding the unsubscribe token. found is
// false when no row holds it (already gone, or a link an earlier email
// carried).
func (s *Store) UnsubscribeWaitlist(ctx context.Context, unsubHash string) (locale string, found bool, err error) {
	if !s.Enabled() {
		return "", false, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	err = s.Pool.QueryRow(ctx, waitlistUnsubscribeSQL, unsubHash).Scan(&locale)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return locale, err == nil, err
}

// WaitlistSummary counts the list for the admin route.
func (s *Store) WaitlistSummary(ctx context.Context) (WaitlistSummary, error) {
	var out WaitlistSummary
	if !s.Enabled() {
		return out, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	err := s.Pool.QueryRow(ctx, waitlistSummarySQL).Scan(&out.Confirmed, &out.Unconfirmed,
		&out.AndroidConfirmed, &out.AndroidUnconfirmed, &out.IOSConfirmed, &out.IOSUnconfirmed,
		&out.FromHome, &out.FromFooter)
	return out, err
}

// ExportWaitlistForUser returns the waitlist row for the account's verified
// email, or nil. A binary deployed before the add_app_waitlist migration
// exports nothing rather than failing the export.
func (s *Store) ExportWaitlistForUser(ctx context.Context, userID string) (*WaitlistEntry, error) {
	if !s.Enabled() {
		return nil, ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	var exists bool
	if err := s.Pool.QueryRow(ctx, waitlistTableExistsSQL).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	var e WaitlistEntry
	err := s.Pool.QueryRow(ctx, waitlistExportSQL, userID).Scan(&e.Email, &e.Android, &e.IOS, &e.Locale, &e.Source,
		&e.ConsentVersion, &e.CreatedAt, &e.ConfirmedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// deleteUserWaitlist deletes the waitlist row holding the account's email
// inside the account-delete transaction (DeleteUserSettingsAndGrants), while
// the mm_users row still exists. The table is probed first so a pre-migration
// binary keeps deleting accounts.
func deleteUserWaitlist(ctx context.Context, tx reviewDeleteTx, userID string) (int64, error) {
	var exists bool
	if err := tx.QueryRow(ctx, waitlistTableExistsSQL).Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, waitlistDeleteUserSQL, userID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// waitlistUndoSQL rolls back a join whose confirmation email the provider
// refused: a new row goes (it was never confirmable), a resent row gets its
// send window back so the visitor's retry sends at once. Matched on the
// token hash the failed email carried, so a newer request is never undone.
const (
	waitlistUndoInsertSQL = `DELETE FROM mm_app_waitlist WHERE confirm_token_hash = $1 AND confirmed_at IS NULL`
	waitlistUndoResendSQL = `UPDATE mm_app_waitlist
SET confirm_sent_at = confirm_sent_at - interval '1 hour', confirm_sends = greatest(confirm_sends - 1, 0)
WHERE confirm_token_hash = $1 AND confirmed_at IS NULL`
)

// UndoWaitlistSend is called after the confirmation email could not be sent.
func (s *Store) UndoWaitlistSend(ctx context.Context, confirmHash string, inserted bool) error {
	if !s.Enabled() {
		return ErrNoStore
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	q := waitlistUndoResendSQL
	if inserted {
		q = waitlistUndoInsertSQL
	}
	_, err := s.Pool.Exec(ctx, q, confirmHash)
	return err
}
