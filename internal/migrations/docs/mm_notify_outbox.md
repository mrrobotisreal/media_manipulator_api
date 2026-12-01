# mm_notify_outbox

## Purpose
The durable notify outbox (AA16, ADR AA-0008). One row per business fact the
admin monitor turns into a notification: `signup`, `subscription_created`,
`plan_changed`, `subscription_cancelled`, `payment_failed`,
`billing_webhook_failed`, `contact_submitted`, `review_submitted` (MM149,
written on review create only, in the review transaction under a savepoint),
`tool_feedback_received` (MM164, written with a tool feedback record that has
text or is a failure report, in its transaction under a savepoint).
Billing rows are written in the
billing transaction; sign-up rows in the account-sync transaction under a
savepoint; contact rows after the email is sent. The dispatcher
(`internal/notifyoutbox`) delivers them at-least-once to the analytics monitor
(`POST /v1/monitor/events`), which dedupes on `id`.

## Primary key
`id` (uuid, `uuid.New()` in Go) — also the idempotency key at the receiver.

## Key columns
- `type` — CHECK-constrained to the nine types above (`review_submitted`
  added by `20261129001_add_reviews`, `tool_feedback_received` by
  `20261201001_add_tool_feedback`).
- `occurred_at` — when the fact happened (API clock).
- `test_mode` — `true` for a Stripe test-mode event (`!livemode`); false otherwise.
- `payload` — jsonb; per-type fields in RUNBOOK §4.22. **No email, name, user
  id, Stripe id, message body or payment detail** (ADR AA-0013).
- `attempts`, `next_attempt_at`, `last_error` — dispatcher state. `last_error`
  is a class only (`http_<status>`, `timeout`, `network`, `no_key`), never text.
- `delivered_at` — set on a 2xx from the monitor. NULL = pending.

## Indexes
- PK on `id`.
- `mm_notify_outbox_due_idx (next_attempt_at) WHERE delivered_at IS NULL`.

## Writers
- `internal/billing` processor (in its transaction), `telemetry.Store.UpsertUserWithOutbox`
  (account sync), `handlers.ContactHandler` (after send), the dispatcher (state columns).

## Readers
- The dispatcher (`FOR UPDATE SKIP LOCKED`), the AA09 metrics collector
  (`mm_notify_outbox_pending`, `mm_notify_outbox_oldest_seconds`).

## Retention
Undelivered rows are never dropped. Delivered rows older than 30 days are
deleted by the cleanup purger (rule `notify_outbox`).

## Migration history
- `20261122001` — initial creation (AA16).
- `20261129001` — type `review_submitted` (MM149).
- `20261201001` — type `tool_feedback_received` (MM164).
