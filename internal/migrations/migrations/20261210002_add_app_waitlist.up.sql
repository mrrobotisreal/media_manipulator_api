-- 20261210002_add_app_waitlist.up.sql
--
-- MM180 app waitlist: a visitor leaves an email address on the home page or in
-- the footer and gets ONE email when the Media Manipulator app is available for
-- the platform they ticked (Android, iPhone). Not a newsletter. Additive: one
-- new table, nothing else changes.
--
--   mm_app_waitlist  one row per address (lower-cased, unique).
--                    android / ios: the platforms ticked (at least one).
--                    locale: the site locale the form was sent in (en-us,
--                    de-de, ...), the language of every email to the row.
--                    source: home | footer (where the form was sent from).
--                    consent_version: the version of the consent sentence the
--                    visitor saw (waitlist.ConsentTextVersion in Go).
--                    Double opt-in: confirmed_at is NULL until the visitor
--                    opens the link in the confirmation email.
--                    confirm_token_hash / unsubscribe_token_hash: SHA-256 hex
--                    of the tokens in the last confirmation email; the tokens
--                    themselves are never stored. A resend replaces both (the
--                    newest email's links are the ones that work); a second
--                    click on the confirm link is a no-op.
--                    confirm_sent_at / confirm_sends: when the last
--                    confirmation email went out and how many went out. A
--                    repeat request for an unconfirmed address resends at most
--                    every 10 minutes and at most 3 times in all, so nobody
--                    can use the form to flood someone else's inbox.
--
-- Retention (not ledgered in mm_retained_objects; the cleanup purger's rules
-- in internal/telemetry/purge_store.go): an unconfirmed row is deleted 7 days
-- after its last confirmation email (rule app_waitlist_unconfirmed); every row
-- is deleted 24 months after it was created (rule app_waitlist_expired); the
-- unsubscribe link deletes the row at once; account deletion deletes the row
-- holding the account's verified email; the launch email (a later ticket)
-- deletes each row it was sent to.

BEGIN;

CREATE TABLE IF NOT EXISTS mm_app_waitlist (
    id                     uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email                  text NOT NULL CHECK (char_length(email) BETWEEN 3 AND 254 AND email = lower(email)),
    android                boolean NOT NULL DEFAULT false,
    ios                    boolean NOT NULL DEFAULT false,
    locale                 text NOT NULL CHECK (char_length(locale) BETWEEN 2 AND 16),
    source                 text NOT NULL CHECK (source IN ('home', 'footer')),
    consent_version        text NOT NULL CHECK (char_length(consent_version) BETWEEN 1 AND 32),
    created_at             timestamptz NOT NULL DEFAULT now(),
    confirmed_at           timestamptz,
    confirm_sent_at        timestamptz NOT NULL DEFAULT now(),
    confirm_sends          smallint NOT NULL DEFAULT 1 CHECK (confirm_sends BETWEEN 0 AND 10),
    confirm_token_hash     text NOT NULL CHECK (char_length(confirm_token_hash) = 64),
    unsubscribe_token_hash text NOT NULL CHECK (char_length(unsubscribe_token_hash) = 64),
    -- At least one platform.
    CONSTRAINT mm_app_waitlist_platform CHECK (android OR ios)
);

CREATE UNIQUE INDEX IF NOT EXISTS mm_app_waitlist_email_key
    ON mm_app_waitlist (email);

CREATE UNIQUE INDEX IF NOT EXISTS mm_app_waitlist_confirm_token_key
    ON mm_app_waitlist (confirm_token_hash);

CREATE UNIQUE INDEX IF NOT EXISTS mm_app_waitlist_unsubscribe_token_key
    ON mm_app_waitlist (unsubscribe_token_hash);

-- The purger's unconfirmed sweep.
CREATE INDEX IF NOT EXISTS mm_app_waitlist_unconfirmed_idx
    ON mm_app_waitlist (confirm_sent_at) WHERE confirmed_at IS NULL;

-- The purger's 24-month sweep.
CREATE INDEX IF NOT EXISTS mm_app_waitlist_created_idx
    ON mm_app_waitlist (created_at);

COMMIT;
