# mm_tool_feedback

## Purpose
MM164 tool feedback (docs/design/TOOL_FEEDBACK.md §4, ADR-0023). Private
answers about **one result** (thumbs up / down with reasons on a down, and
failure reports) from everyone including guests, plus the general
"Send feedback" box. **Never public**: only the admin inbox
(`/api/admin/feedback`) reads it. One row per answer; for `kind='result'`
**one row per job per viewer** (a vote change is an upsert).

## Primary key
`id` (uuid, `gen_random_uuid()`).

## Key columns
- `kind` — `result` | `general`. A CHECK ties the shape: a result row has
  `job_id` and `verdict` and no `general_kind`; a general row has
  `general_kind` and no `verdict`.
- `verdict` — `up` | `down` | `failed` (NULL for general). `failed` needs a
  failed job, `up`/`down` a completed one (checked in Go).
- `general_kind` — `idea` | `problem` | `other` (general only).
- `reasons` — `text[]`, a closed vocabulary validated in Go
  (`internal/feedback`): down = `quality, not_expected, too_slow,
  wrong_settings, other, artifacts, audio_artifacts, inaccurate_text,
  export_mismatch`; failed = `failed_on_file, too_long, unhelpful_error,
  other`; up = none. Sorted, de-duplicated.
- `body` — server-normalised like reviews (trimmed, whitespace collapsed,
  HTML and control characters stripped), ≤ 1000 characters (CHECK 1200 as
  headroom); general bodies are 10-1000. `has_link` flags a URL or email.
- `reply_email` — guests only, ≤ 254, format-checked; dropped for a signed-in
  author.
- `job_id` — text, no FK (jobs are anonymised by the sweeper and may never
  reach Postgres). Must belong to the caller (`handlers/ownership.go`).
- `tool`, `mode`, `media_kind`, `job_status`, `job_error_code`,
  `duration_ms`, `input_size_bucket` — **copied by the server** from the
  in-memory job and `mm_conversion_jobs` (+ the input `mm_media_assets` row
  for the size), never from the client. `job_error_code` is the closed class
  of `analyticsemit.ErrorType` (`timeout`, `corrupt_input`, …); the raw error
  message is never copied. Size buckets `<10MB`, `10-100MB`, `100MB-1GB`,
  `>1GB` (binary units).
- `page_path` — general only, ≤ 200, query string and fragment dropped.
- `surface` — `result`, `studio_export`, `photo_export`, `vector_export`,
  `failed` (job answers); `footer`, `account` (general box).
- `user_id` — `mm_users(id) ON DELETE SET NULL`; `session_id` — the guest's
  `X-MM-Session-ID` (NULL for a signed-in author).
- `tier` — `anonymous|free|premium|pro` at the time; operator is stored as
  `pro`. `locale` — lowercase language tag.
- `status` — inbox state `new` (default) | `read` | `actioned` | `archived`;
  an update that adds text to a bare record returns it to `new`.
  `admin_note` ≤ 2000.
- `created_at`, `updated_at`.

## Indexes
- `mm_tool_feedback_one_per_viewer` UNIQUE
  `(job_id, COALESCE(user_id::text, session_id)) WHERE kind = 'result'`.
- `mm_tool_feedback_tool_idx (tool, created_at DESC)`.
- `mm_tool_feedback_status_idx (status, created_at DESC)`.
- `mm_tool_feedback_kind_idx (kind, created_at DESC)`.
- `mm_tool_feedback_user_idx (user_id) WHERE user_id IS NOT NULL` (export,
  account-delete anonymisation).

## Writers
`telemetry.Store.UpsertJobFeedback` (PUT /api/feedback/jobs/:jobId, row lock +
`ON CONFLICT DO NOTHING` retry), `InsertGeneralFeedback`
(POST /api/feedback/general), `AdminPatchFeedback`
(PATCH /api/admin/feedback/:id), account deletion
(`DeleteUserSettingsAndGrants` → `anonymiseUserFeedback`), and the cleanup
purger (rule `tool_feedback_text`). Each user write may add a
`tool_feedback_received` row to `mm_notify_outbox` in the same transaction
(under a savepoint): on insert when there is text or `verdict='failed'`, and
on the first update that adds text. A general record always has text; its
kind rides in the payload's `verdict`.

## Readers
`JobFeedbackFor` (GET /api/feedback/jobs/:jobId), `AdminListFeedback`,
`FeedbackSummary` (per tool up/down/failed, `down_rate`, previous period,
top reasons, completed jobs from `mm_conversion_jobs`), the account export
(`feedback.json`).

## Retention
Not ledgered in `mm_retained_objects`. The cleanup purger's
`tool_feedback_text` rule nulls `body`, `reply_email` and `session_id` (and
clears `has_link`) on rows older than **2 years**, 5000 per statement; the
row stays as a count. Account deletion clears `user_id`, `body`,
`reply_email` and `session_id`. Guest rows are not attributable to an account
and are not exported.

## Migration history
- `20261201001` — initial creation (MM164); widens the `mm_notify_outbox`
  type CHECK with `tool_feedback_received`.
