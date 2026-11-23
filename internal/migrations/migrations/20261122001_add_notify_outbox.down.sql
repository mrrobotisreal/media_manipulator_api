-- 20261122001_add_notify_outbox.down.sql
BEGIN;

DROP INDEX IF EXISTS mm_notify_outbox_due_idx;
DROP TABLE IF EXISTS mm_notify_outbox;

COMMIT;
