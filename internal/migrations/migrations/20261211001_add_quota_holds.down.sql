-- 20261211001_add_quota_holds.down.sql
--
-- Reverses MM237: the holds table goes. Units held by running jobs at that
-- moment stay counted (the pre-MM237 behaviour for a restart).

BEGIN;

DROP INDEX IF EXISTS mm_quota_holds_created_idx;
DROP TABLE IF EXISTS mm_quota_holds;

COMMIT;
