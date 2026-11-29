-- 20261129001_add_reviews.down.sql
--
-- Reverses MM149. Outbox rows the narrower CHECK would reject are removed
-- first, then the AA16 type list is restored exactly; then both review tables
-- go.

BEGIN;

DELETE FROM mm_notify_outbox WHERE type = 'review_submitted';
ALTER TABLE mm_notify_outbox DROP CONSTRAINT IF EXISTS mm_notify_outbox_type_check;
ALTER TABLE mm_notify_outbox ADD CONSTRAINT mm_notify_outbox_type_check
    CHECK (type IN ('signup', 'subscription_created', 'plan_changed',
                    'subscription_cancelled', 'payment_failed', 'billing_webhook_failed', 'contact_submitted'));

DROP TABLE IF EXISTS mm_review_prompt_state;
DROP INDEX IF EXISTS mm_reviews_featured_idx;
DROP INDEX IF EXISTS mm_reviews_queue_idx;
DROP INDEX IF EXISTS mm_reviews_one_live_per_user;
DROP TABLE IF EXISTS mm_reviews;

COMMIT;
