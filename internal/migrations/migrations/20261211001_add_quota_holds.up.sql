-- 20261211001_add_quota_holds.up.sql
--
-- MM237: a job cut off by an API restart gives its allowance back, exactly once.
-- Additive: one new table, nothing else changes.
--
--   mm_quota_holds  the allowance units a running job's request spent, written
--                   when the job takes its charge (JobManager.SetJobQuotaCharge)
--                   and removed exactly once:
--                     - job completed: deleted, nothing given back;
--                     - job failed (or its request refused): deleted and the
--                       units subtracted from mm_usage_counters in the same
--                       statement (DELETE ... RETURNING feeds the UPDATE), so a
--                       second attempt finds no row and gives nothing back;
--                     - API restarted while the job ran: the boot sweep (and the
--                       SIGTERM drain) refund the hold the same way and mark the
--                       mm_conversion_jobs row failed (interrupted_by_restart).
--                   One row per (job, subject, metric, UTC day): an MM236 long
--                   restoration charged 4 AI jobs is one row with units = 4.
--                   job_id is text (every job id is a uuid today; text keeps a
--                   hold valid if one ever is not). No foreign key: the job row
--                   is written by the same request but must never block a hold.

BEGIN;

CREATE TABLE IF NOT EXISTS mm_quota_holds (
    job_id       text NOT NULL,
    subject_kind text NOT NULL CHECK (subject_kind IN ('user', 'session', 'ip')),
    subject_key  text NOT NULL,
    metric       text NOT NULL,
    day          date NOT NULL,
    units        integer NOT NULL CHECK (units > 0),
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (job_id, subject_kind, subject_key, metric, day)
);

CREATE INDEX IF NOT EXISTS mm_quota_holds_created_idx ON mm_quota_holds (created_at);

COMMIT;
