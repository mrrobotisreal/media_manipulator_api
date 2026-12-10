-- 20261210002_add_app_waitlist.down.sql
--
-- Reverses MM180: the waitlist table and its indexes go (and with them every
-- address on the list).

BEGIN;

DROP INDEX IF EXISTS mm_app_waitlist_created_idx;
DROP INDEX IF EXISTS mm_app_waitlist_unconfirmed_idx;
DROP INDEX IF EXISTS mm_app_waitlist_unsubscribe_token_key;
DROP INDEX IF EXISTS mm_app_waitlist_confirm_token_key;
DROP INDEX IF EXISTS mm_app_waitlist_email_key;
DROP TABLE IF EXISTS mm_app_waitlist;

COMMIT;
