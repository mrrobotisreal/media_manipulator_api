-- 20261201001_add_tool_feedback.up.sql
--
-- MM164 tool feedback (docs/design/TOOL_FEEDBACK.md §4, ADR-0023): a private
-- thumbs up / thumbs down on one result (reasons on a down, failures
-- included), open to guests, plus a general "Send feedback" box, read only in
-- admin. Additive: one new table and the notify outbox type list widened.
--
--   mm_tool_feedback  one row per answer.
--                     kind 'result': one row per job per viewer (the
--                     partial unique index on job_id + the viewer key
--                     COALESCE(user_id::text, session_id)); a vote change is
--                     an upsert. verdict up|down|failed. job_id is required and
--                     belongs to the caller (checked in Go with the downloads'
--                     ownership rule); tool, mode, media_kind, job_status,
--                     job_error_code (a closed class, never the raw error),
--                     duration_ms and input_size_bucket are copied from the
--                     job by the server, never sent by the client.
--                     kind 'general': the footer / account box; general_kind
--                     idea|problem|other, page_path (query string dropped).
--                     reasons are a closed vocabulary validated in Go (a CHECK
--                     on array elements is brittle). body is server-normalised
--                     (trimmed, whitespace collapsed, HTML and control
--                     characters stripped; at most 1000 characters, the 1200
--                     CHECK is headroom). reply_email is for guests only.
--                     session_id is the guest's X-MM-Session-ID (NULL for a
--                     signed-in author). tier is the plan at the time
--                     (operator is stored as pro). status is the admin inbox
--                     state. job_id has no FK: the retention sweeper
--                     anonymises jobs and the job row may never have reached
--                     Postgres.
--
-- Retention (not ledgered in mm_retained_objects): body, reply_email and
-- session_id are nulled after 2 years by the cleanup purger (rule
-- tool_feedback_text); on account deletion user_id, body and reply_email are
-- cleared so the counts survive anonymised; the account export lists the rows.
--
-- mm_notify_outbox gains the type 'tool_feedback_received' (payload kind,
-- verdict, tool, reasons_count, has_text, tier; no text, no identity), which
-- the analytics monitor (MM165) mirrors.

BEGIN;

CREATE TABLE IF NOT EXISTS mm_tool_feedback (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind              text NOT NULL CHECK (kind IN ('result', 'general')),
    verdict           text CHECK (verdict IS NULL OR verdict IN ('up', 'down', 'failed')),
    general_kind      text CHECK (general_kind IS NULL OR general_kind IN ('idea', 'problem', 'other')),
    reasons           text[] NOT NULL DEFAULT '{}',
    body              text CHECK (body IS NULL OR char_length(body) <= 1200),
    reply_email       text CHECK (reply_email IS NULL OR char_length(reply_email) <= 254),
    job_id            text CHECK (job_id IS NULL OR char_length(job_id) <= 64),
    tool              text CHECK (tool IS NULL OR char_length(tool) <= 64),
    mode              text CHECK (mode IS NULL OR char_length(mode) <= 64),
    media_kind        text CHECK (media_kind IS NULL OR char_length(media_kind) <= 16),
    job_status        text CHECK (job_status IS NULL OR char_length(job_status) <= 16),
    job_error_code    text CHECK (job_error_code IS NULL OR char_length(job_error_code) <= 32),
    duration_ms       integer CHECK (duration_ms IS NULL OR duration_ms >= 0),
    input_size_bucket text CHECK (input_size_bucket IS NULL OR input_size_bucket IN ('<10MB', '10-100MB', '100MB-1GB', '>1GB')),
    page_path         text CHECK (page_path IS NULL OR char_length(page_path) <= 200),
    surface           text NOT NULL CHECK (surface IN ('result', 'studio_export', 'photo_export', 'vector_export', 'failed', 'footer', 'account')),
    user_id           uuid REFERENCES mm_users(id) ON DELETE SET NULL,
    session_id        text CHECK (session_id IS NULL OR char_length(session_id) <= 128),
    tier              text NOT NULL CHECK (tier IN ('anonymous', 'free', 'premium', 'pro')),
    locale            text NOT NULL CHECK (char_length(locale) BETWEEN 2 AND 16),
    status            text NOT NULL DEFAULT 'new' CHECK (status IN ('new', 'read', 'actioned', 'archived')),
    admin_note        text CHECK (admin_note IS NULL OR char_length(admin_note) <= 2000),
    has_link          boolean NOT NULL DEFAULT false,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    -- A result answer names its job and a verdict; a general one a kind.
    CONSTRAINT mm_tool_feedback_kind_shape CHECK (
        (kind = 'result' AND job_id IS NOT NULL AND verdict IS NOT NULL AND general_kind IS NULL)
        OR (kind = 'general' AND verdict IS NULL AND general_kind IS NOT NULL)
    )
);

-- One record per result per viewer; votes are upserted.
CREATE UNIQUE INDEX IF NOT EXISTS mm_tool_feedback_one_per_viewer
    ON mm_tool_feedback (job_id, (COALESCE(user_id::text, session_id))) WHERE kind = 'result';

CREATE INDEX IF NOT EXISTS mm_tool_feedback_tool_idx
    ON mm_tool_feedback (tool, created_at DESC);

CREATE INDEX IF NOT EXISTS mm_tool_feedback_status_idx
    ON mm_tool_feedback (status, created_at DESC);

CREATE INDEX IF NOT EXISTS mm_tool_feedback_kind_idx
    ON mm_tool_feedback (kind, created_at DESC);

-- The account export and the account-delete anonymisation read by author.
CREATE INDEX IF NOT EXISTS mm_tool_feedback_user_idx
    ON mm_tool_feedback (user_id) WHERE user_id IS NOT NULL;

ALTER TABLE mm_notify_outbox DROP CONSTRAINT IF EXISTS mm_notify_outbox_type_check;
ALTER TABLE mm_notify_outbox ADD CONSTRAINT mm_notify_outbox_type_check
    CHECK (type IN ('signup', 'subscription_created', 'plan_changed',
                    'subscription_cancelled', 'payment_failed', 'billing_webhook_failed', 'contact_submitted',
                    'review_submitted', 'tool_feedback_received'));

COMMIT;
