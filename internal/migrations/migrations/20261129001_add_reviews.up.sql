-- 20261129001_add_reviews.up.sql
--
-- MM149 reviews (docs/design/REVIEWS.md §5, ADR-0022): one live review per
-- account, approved by hand, and the server-side prompt ladder that keeps the
-- in-app ask to at most three times per account, ever. Additive: two new
-- tables and the notify outbox type list widened.
--
--   mm_reviews              one row per review. body is server-normalised
--                           (trimmed, whitespace collapsed, HTML and control
--                           characters stripped; 20-500 characters, the 600
--                           CHECK is headroom), NULL for a star-only answer.
--                           status 'private' = no public consent or no body.
--                           featured needs status 'approved'. display_name is
--                           the snapshot rendered at submit ("Mitch W."),
--                           re-rendered on edit. is_staff rows (operator or
--                           API_ADMIN_EMAILS authors) are never served
--                           publicly. job_id has no FK: the retention sweeper
--                           anonymises jobs. deleted_at is the user's soft
--                           delete; the account delete removes the rows (and
--                           the mm_users cascade is the backstop).
--   mm_review_prompt_state  one row per account: shows (the lifetime cap
--                           counter), the last action and when the next
--                           automatic ask may happen (NULL = never again).
--
-- Reviews are user-controlled published content: they are NOT ledgered in
-- mm_retained_objects and the retention sweeper never touches them.
--
-- mm_notify_outbox gains the type 'review_submitted' (payload rating,
-- has_text, consent_public, locale, tool, tier; no text, no identity), which
-- the analytics monitor (MM150) mirrors.

BEGIN;

CREATE TABLE IF NOT EXISTS mm_reviews (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id        uuid NOT NULL REFERENCES mm_users(id) ON DELETE CASCADE,
    rating         smallint NOT NULL CHECK (rating BETWEEN 1 AND 5),
    body           text CHECK (body IS NULL OR char_length(body) <= 600),
    locale         text NOT NULL CHECK (char_length(locale) BETWEEN 2 AND 16),
    tool           text CHECK (tool IS NULL OR char_length(tool) <= 64),
    job_id         text CHECK (job_id IS NULL OR char_length(job_id) <= 64),
    display_mode   text NOT NULL CHECK (display_mode IN ('name_initial', 'first_name', 'anonymous')),
    display_name   text CHECK (display_name IS NULL OR char_length(display_name) <= 120),
    role           text CHECK (role IS NULL OR char_length(role) <= 40),
    tier_at_submit text NOT NULL CHECK (tier_at_submit IN ('free', 'premium', 'pro')),
    consent_public boolean NOT NULL,
    status         text NOT NULL CHECK (status IN ('pending', 'approved', 'rejected', 'private')),
    reject_reason  text CHECK (reject_reason IS NULL OR reject_reason IN ('spam', 'personal_info', 'off_topic', 'abusive', 'duplicate', 'other')),
    featured       boolean NOT NULL DEFAULT false,
    featured_rank  int,
    is_staff       boolean NOT NULL DEFAULT false,
    has_link       boolean NOT NULL DEFAULT false,
    source         text NOT NULL CHECK (source IN ('result', 'studio_export', 'photo_export', 'vector_export', 'account', 'link')),
    moderated_by   text,
    moderated_at   timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    edited_at      timestamptz,
    deleted_at     timestamptz,
    CONSTRAINT mm_reviews_featured_approved CHECK (NOT featured OR status = 'approved')
);

CREATE UNIQUE INDEX IF NOT EXISTS mm_reviews_one_live_per_user
    ON mm_reviews (user_id) WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS mm_reviews_queue_idx
    ON mm_reviews (status, created_at DESC);

CREATE INDEX IF NOT EXISTS mm_reviews_featured_idx
    ON mm_reviews (featured, featured_rank) WHERE featured AND deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS mm_review_prompt_state (
    user_id          uuid PRIMARY KEY REFERENCES mm_users(id) ON DELETE CASCADE,
    shows            int NOT NULL DEFAULT 0 CHECK (shows >= 0),
    last_shown_at    timestamptz,
    last_action      text CHECK (last_action IS NULL OR last_action IN ('shown', 'not_now', 'never', 'abandoned', 'submitted')),
    next_eligible_at timestamptz,
    opted_out        boolean NOT NULL DEFAULT false,
    updated_at       timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE mm_notify_outbox DROP CONSTRAINT IF EXISTS mm_notify_outbox_type_check;
ALTER TABLE mm_notify_outbox ADD CONSTRAINT mm_notify_outbox_type_check
    CHECK (type IN ('signup', 'subscription_created', 'plan_changed',
                    'subscription_cancelled', 'payment_failed', 'billing_webhook_failed', 'contact_submitted',
                    'review_submitted'));

COMMIT;
