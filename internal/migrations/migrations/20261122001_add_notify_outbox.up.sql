-- 20261122001_add_notify_outbox.up.sql
--
-- AA16 (docs/admin-app/design/API_OUTBOX_AND_METRICS.md §2, ADR AA-0008): the
-- durable notify outbox. One row per business fact the admin monitor turns into
-- a notification (sign-up, subscription created / plan changed / cancelled,
-- payment failed, billing webhook failure, contact form). A row is written in
-- the same transaction as the change it describes (billing) or right after it
-- (sign-up under a savepoint, contact after the email is sent), and the
-- dispatcher delivers it at-least-once to the analytics monitor
-- (POST /v1/monitor/events), which dedupes on id. Rows are never dropped;
-- delivered rows older than 30 days are purged by the cleanup purger.
--
-- payload holds no email, name, user id, Stripe id, message body or payment
-- detail (ADR AA-0013). Additive; nothing else touched. Run on the server only.

BEGIN;

CREATE TABLE IF NOT EXISTS mm_notify_outbox (
    id              uuid PRIMARY KEY,
    type            text NOT NULL CHECK (type IN ('signup', 'subscription_created', 'plan_changed',
                        'subscription_cancelled', 'payment_failed', 'billing_webhook_failed', 'contact_submitted')),
    occurred_at     timestamptz NOT NULL,
    test_mode       boolean NOT NULL DEFAULT false,
    payload         jsonb NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    attempts        integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    delivered_at    timestamptz,
    last_error      text
);

CREATE INDEX IF NOT EXISTS mm_notify_outbox_due_idx
    ON mm_notify_outbox (next_attempt_at) WHERE delivered_at IS NULL;

COMMIT;
