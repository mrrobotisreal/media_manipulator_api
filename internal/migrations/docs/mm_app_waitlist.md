# mm_app_waitlist

## Purpose
MM180 app waitlist. A visitor leaves an email address on the home page or in
the footer and gets **one** email when the Media Manipulator app is available
for the platform they ticked (Android, iPhone). Not a newsletter. Double
opt-in. One row per address. **Never public**: only the admin summary
(`/api/admin/waitlist/summary`, counts only) reads it.

## Primary key
`id` (uuid, `gen_random_uuid()`).

## Key columns
- `email` — lower-cased and trimmed (CHECK `email = lower(email)`), ≤ 254,
  unique. Never logged, never sent to analytics.
- `android`, `ios` — the boxes ticked; at least one (CHECK). A repeat for an
  unconfirmed row adds boxes, never removes one.
- `locale` — the site locale the form was sent in (`en-us`, `de-de`, …); the
  language of every email to the row.
- `source` — `home` | `footer` (where the form was sent from; the first
  request's value stays).
- `consent_version` — `waitlist.ConsentTextVersion` when the visitor sent the
  form (the version of the consent sentence under it).
- `created_at`; `confirmed_at` — NULL until the confirm link is opened.
- `confirm_sent_at`, `confirm_sends` — the last confirmation email and how
  many went out (a repeat resends at most every 10 minutes, 3 in all).
- `confirm_token_hash`, `unsubscribe_token_hash` — SHA-256 hex of the 256-bit
  tokens in the newest confirmation email. The tokens themselves are never
  stored; a resend replaces both.

## Indexes
- `mm_app_waitlist_email_key` UNIQUE `(email)`.
- `mm_app_waitlist_confirm_token_key` UNIQUE `(confirm_token_hash)`.
- `mm_app_waitlist_unsubscribe_token_key` UNIQUE `(unsubscribe_token_hash)`.
- `mm_app_waitlist_unconfirmed_idx (confirm_sent_at) WHERE confirmed_at IS NULL`
  (purge rule `app_waitlist_unconfirmed`).
- `mm_app_waitlist_created_idx (created_at)` (purge rule `app_waitlist_expired`).

## Writers
`telemetry.Store.JoinWaitlist` (POST /api/waitlist: row lock, insert with
`ON CONFLICT DO NOTHING`, or the resend update per `waitlist.DecideRepeat`),
`UndoWaitlistSend` (the confirmation email was refused), `ConfirmWaitlist`,
`UnsubscribeWaitlist` (DELETE), account deletion
(`DeleteUserSettingsAndGrants` → `deleteUserWaitlist`: the row holding the
account's email), and the cleanup purger.

## Readers
`WaitlistSummary` (admin), `ExportWaitlistForUser` (the account export's
`waitlist.json`, only for a verified account email).

## Retention
Not ledgered in `mm_retained_objects`. Purge rule `app_waitlist_unconfirmed`
deletes a row nobody confirmed 7 days after its last confirmation email;
`app_waitlist_expired` deletes every row 24 months after `created_at`.
Unsubscribe and account deletion delete at once. The launch email (a later
ticket) deletes each row it is sent to.

## Migration
`20261210002_add_app_waitlist`.
