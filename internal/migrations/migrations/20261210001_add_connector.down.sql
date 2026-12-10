-- 20261210001_add_connector.down.sql
--
-- Reverses MM208. Counter rows the narrower CHECK would reject are removed
-- first, then the MM104 metric list is restored exactly; then the tables go
-- (calls and tokens before the grants they point at).

BEGIN;

DELETE FROM mm_usage_counters WHERE metric = 'connector_calls';
ALTER TABLE mm_usage_counters DROP CONSTRAINT IF EXISTS mm_usage_counters_metric_check;
ALTER TABLE mm_usage_counters ADD CONSTRAINT mm_usage_counters_metric_check
    CHECK (metric IN ('ops', 'ai_ops', 'bytes_in', 'export', 'vector_export', 'assistant_turns'));

DROP INDEX IF EXISTS mm_connector_calls_created_idx;
DROP INDEX IF EXISTS mm_connector_calls_user_idx;
DROP TABLE IF EXISTS mm_connector_calls;

DROP INDEX IF EXISTS mm_connector_tokens_expires_idx;
DROP INDEX IF EXISTS mm_connector_tokens_grant_idx;
DROP TABLE IF EXISTS mm_connector_tokens;

DROP INDEX IF EXISTS mm_connector_grants_user_idx;
DROP TABLE IF EXISTS mm_connector_grants;

DROP INDEX IF EXISTS mm_connector_sessions_expires_idx;
DROP TABLE IF EXISTS mm_connector_sessions;

COMMIT;
