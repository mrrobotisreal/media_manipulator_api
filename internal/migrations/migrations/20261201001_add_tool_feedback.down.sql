-- 20261201001_add_tool_feedback.down.sql
--
-- Reverses MM164. Outbox rows the narrower CHECK would reject are removed
-- first, then the MM149 type list is restored exactly; then the table goes.

BEGIN;

DELETE FROM mm_notify_outbox WHERE type = 'tool_feedback_received';
ALTER TABLE mm_notify_outbox DROP CONSTRAINT IF EXISTS mm_notify_outbox_type_check;
ALTER TABLE mm_notify_outbox ADD CONSTRAINT mm_notify_outbox_type_check
    CHECK (type IN ('signup', 'subscription_created', 'plan_changed',
                    'subscription_cancelled', 'payment_failed', 'billing_webhook_failed', 'contact_submitted',
                    'review_submitted'));

DROP INDEX IF EXISTS mm_tool_feedback_user_idx;
DROP INDEX IF EXISTS mm_tool_feedback_kind_idx;
DROP INDEX IF EXISTS mm_tool_feedback_status_idx;
DROP INDEX IF EXISTS mm_tool_feedback_tool_idx;
DROP INDEX IF EXISTS mm_tool_feedback_one_per_viewer;
DROP TABLE IF EXISTS mm_tool_feedback;

COMMIT;
