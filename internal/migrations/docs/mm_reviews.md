# mm_reviews

## Purpose
MM149 reviews (docs/design/REVIEWS.md §5, ADR-0022). One row per review of
Media Manipulator; **one live row per account** (partial unique index on
`user_id WHERE deleted_at IS NULL`). Every public review is approved by hand;
`featured` picks the marquee. Reviews are user-controlled published content:
**not** ledgered in `mm_retained_objects`, never touched by the retention
sweeper, kept until the user deletes the review or the account.

## Primary key
`id` (uuid, `gen_random_uuid()`).

## Key columns
- `user_id` — `mm_users(id) ON DELETE CASCADE`.
- `rating` — 1-5. `body` — server-normalised, 20-500 characters when present
  (CHECK ≤ 600 as headroom); NULL = star-only.
- `locale` — UI locale at submit (lowercase); Mitch can correct it.
- `tool`, `job_id` — what the review is about (no FK on `job_id`: jobs are
  anonymised by the sweeper). NULL tool = site-wide.
- `display_mode` (`name_initial`, `first_name`, `anonymous`), `display_name`
  (snapshot rendered at submit, re-rendered on edit), `role` (≤ 40).
- `tier_at_submit` — `free|premium|pro` at the time of the review (kept on edit).
- `consent_public`, `status` (`pending`, `approved`, `rejected`, `private`),
  `reject_reason`.
- `featured`, `featured_rank` — CHECK `NOT featured OR status = 'approved'`.
- `is_staff` (operator / API_ADMIN_EMAILS author; never public), `has_link`
  (URL or email detected; a moderation flag), `source` (surface).
- `moderated_by` (admin email), `moderated_at`; `created_at`, `updated_at`,
  `edited_at`, `deleted_at` (user soft delete).

## Indexes
- `mm_reviews_one_live_per_user` UNIQUE `(user_id) WHERE deleted_at IS NULL`.
- `mm_reviews_queue_idx (status, created_at DESC)`.
- `mm_reviews_featured_idx (featured, featured_rank) WHERE featured AND deleted_at IS NULL`.

## Writers
`telemetry.Store.UpsertReview` (PUT /api/reviews/me; also writes the
`review_submitted` outbox row on create), `SoftDeleteReview`,
`AdminPatchReview` (PATCH /api/admin/reviews/:id), and account deletion
(`DeleteUserSettingsAndGrants`).

## Companion table: mm_review_prompt_state
One row per account (`user_id` PK, CASCADE): `shows`, `last_shown_at`,
`last_action` (`shown`, `not_now`, `never`, `abandoned`, `submitted`),
`next_eligible_at`, `opted_out`, `updated_at`. Written by
`ApplyPromptEvent` (row-locked) and by a submit. Removed with the account.
