# Media Manipulator API — Runbook

Operator and on-call reference for the `media_manipulator_api` Go service.
Optimized for "something broke, what do I check?" — happy paths are described
briefly so you can compare against them, but the meat is failure modes and
debug commands.

> **Owner:** CreaTV Ltd. — single-host deployment on a Linux server with two
> NVIDIA GPUs (two RTX 5080 16 GB, index 0 and 1; `nvidia-smi -L` on 2026-11-04) and a local
> Ollama install. Repo:
> `Website/Frontend/media_manipulator/media_manipulator_api/`.

---

## Table of contents

1. [Service overview](#1-service-overview)
2. [Architecture diagram](#2-architecture-diagram)
3. [Quick smoke tests](#3-quick-smoke-tests)
4. [Environment variables](#4-environment-variables)
5. [HTTP API surface](#5-http-api-surface)
6. [Job lifecycle](#6-job-lifecycle)
7. [Feature playbooks](#7-feature-playbooks)
   - [7.1 Metadata inspect](#71-metadata-inspect)
   - [7.2 Image conversion (+ AI ops)](#72-image-conversion--ai-ops)
   - [7.3 Face detection preview](#73-face-detection-preview)
   - [7.4 Audio conversion (+ AI ops)](#74-audio-conversion--ai-ops)
   - [7.5 Video conversion](#75-video-conversion)
   - [7.6 Direct-to-S3 video upload](#76-direct-to-s3-video-upload)
   - [7.7 Transcription](#77-transcription)
   - [7.8 Transcode to HLS](#78-transcode-to-hls)
   - [7.9 Transcode to DASH](#79-transcode-to-dash)
   - [7.10 Job status + SSE event stream](#710-job-status--sse-event-stream)
   - [7.11 Result download](#711-result-download)
   - [7.12 Motion / vector (MM43)](#712-motion--vector-mm43)
   - [7.14 Video summary (MM74)](#714-video-summary-mm74)
   - [7.15 Aperture projects (MM95)](#715-aperture-projects-mm95)
   - [7.16 Medi assistant (MM104)](#716-medi-assistant-mm104)
8. [GPU scheduling](#8-gpu-scheduling)
9. [External dependencies](#9-external-dependencies)
10. [Common incidents and recovery](#10-common-incidents-and-recovery)
11. [Logging conventions](#11-logging-conventions)
12. [Command appendix](#12-command-appendix)
13. [DR Tasks (kanban) rollout](#13-dr-tasks-kanban-rollout)

---

## 1. Service overview

`media_manipulator_api` is a stateless-ish Go + Gin HTTP API that fronts a
set of local media-processing pipelines:

- **Conversion** (image / video / audio) via FFmpeg, ImageMagick, gifsicle.
- **AI image ops** — face privacy, background removal, super-resolution,
  text-PII redaction, object removal — via local Python venvs/scripts on a
  GPU.
- **AI audio ops** — vocal isolation/removal, noise cleanup — via Demucs and
  DeepFilter.
- **Metadata inspection** via ExifTool and FFprobe (`/api/metadata/inspect`).
- **Transcription** via `whisper-ctranslate2` (faster-whisper) on CUDA.
- **Adaptive streaming transcode** — HLS (H.264/AAC) and DASH (AV1 or VP9)
  packages with optional multilingual captions, sprite-sheet storyboards,
  and an I-frame playlist for scrubbing.
- **Caption translation** via a local Ollama model
  (`mm-captions-translategemma-12b`).

Job state is **in-memory only** (the `JobManager` map). Restarting the
process loses all in-flight jobs. Source uploads land on S3; transcode
results are uploaded back to S3 under a separate `results/` prefix and
returned to the client as presigned GET URLs.

The API speaks JSON over HTTPS, with one SSE endpoint at
`GET /api/job/:jobId/events` for live progress.

It also writes to **two separate observability stores, which must not be
confused**. `mm_*` in the `media_manipulator` database (`internal/telemetry`) is
operational truth: abuse investigation, audit, billing-grade. Separately,
`internal/analyticsemit` sends a handful of **server-truth product-analytics**
events to `media_manipulator_analytics` on port 59998 — non-authoritative, lossy by
design, and off unless `ANALYTICS_SERVER_KEY` is set. See §4.11.

---

## 2. Architecture diagram

```mermaid
flowchart LR
    UI["UI (media-manipulator-ui)"] -->|"HTTPS<br/>JSON / multipart"| API["media_manipulator_api<br/>(Gin)"]
    UI -.->|"presigned PUT"| S3[("S3<br/>media-manipulator")]
    UI -.->|"presigned GET<br/>(result tarball)"| S3
    API -->|"GetObject /<br/>PutObject /<br/>PresignURL"| S3

    API --> JM["JobManager<br/>(in-memory)"]
    API --> Conv["Converter"]
    API --> Trans["TranscriptionService"]
    API --> XCode["TranscodeService"]
    API --> AnaQ["AnalysisQueue"]
    API --> FaceStore["FaceDetectionStore<br/>(in-memory TTL)"]
    API --> AI["AIService"]
    API --> GPU["GPUScheduler<br/>(nvidia-smi)"]

    Conv -->|"exec"| FF["ffmpeg / ffprobe"]
    Conv -->|"exec"| IM["magick / identify"]
    Conv -->|"exec"| ET["exiftool"]
    Conv -->|"exec"| GIF["gifsicle"]

    Trans -->|"exec (via GPU scheduler)"| W["whisper-ctranslate2<br/>(faster-whisper)"]
    W -->|"reads"| HFC[("HF cache<br/>$HF_HOME/hub")]

    XCode -->|"exec"| FF
    XCode -->|"calls"| Trans
    XCode -->|"HTTP"| OL["Ollama<br/>:11434"]
    OL -->|"loads"| Gemma["mm-captions-translategemma-12b<br/>(12B params)"]

    AnaQ -->|"HTTP"| OL
    AnaQ -->|"exec (via GPU scheduler)"| W

    AI -->|"exec"| PYV["python venvs<br/>(vision-privacy,<br/>bg-remove,<br/>realesrgan-ncnn-vulkan,<br/>inpaint,<br/>audio-clean,<br/>audio-separate)"]
```

**Process model:** single Go binary, single Gin server, multiple goroutines.
Long-running jobs run in their own goroutines fired off from the relevant
handler.

**State boundaries:**
- *In-memory*: `JobManager`, `FaceDetectionStore`, the `GPUScheduler`'s
  reservation map, the SSE subscribers map.
- *Filesystem*: `UPLOAD_DIR`, `OUTPUT_DIR`, `TEMP_DIR` (per-job
  subdirectories under each).
- *S3*: source uploads under `videos/YYYYMMDD/<sessionID>/<uuid>.<ext>`;
  transcode results under `results/YYYYMMDD/<sessionID>/<jobID>/<pkg>.tar.gz`
  (or `.zip`).
- *External services*: Ollama on localhost, S3 in us-west-2.

---

## 3. Quick smoke tests

After a deploy / restart, run these in order. They each take ~1 s.

```bash
# Process is up
curl -sS http://localhost:59997/healthz | jq .
# expect: {"status":"healthy","service":"media_manipulator_api"}

# API namespace health
curl -sS http://localhost:59997/api/health | jq .

# Transcode capabilities (confirms ffmpeg/ffprobe/encoders/Ollama reachability)
curl -sS http://localhost:59997/api/video-transcode/capabilities | jq .
```

Then watch the API log for any of these one-time-at-startup lines (search by
prefix):

| Prefix | What it tells you |
| --- | --- |
| `media-manipulator-api listening on :…` | server bound to its port |
| `gpu-scheduler: enabled with N GPUs [...]` | nvidia-smi reachable, GPU inventory |
| `gpu-scheduler: disabled — nvidia-smi unavailable …` | CPU-only mode, GPU pre-flight is a no-op |
| `whisper-ct2: model cache HF_HOME="…"` | first time whisper is invoked; cache wired |
| `whisper-ct2: WARNING — neither HF_HOME nor …` | cache wiring is broken, whisper will fail |
| `whisper-ct2: GPU auto-selected …` *(legacy — should no longer appear in current build)* | obsolete; if you see it your binary is stale |

---

## 4. Environment variables

All vars below are read at process start (via `internal/config/config.go`)
or lazily on first use (the AI/whisper/Ollama paths). Restart the process
after changing them.

### 4.1 Server / runtime

| Var | Default | Effect | Read by |
| --- | --- | --- | --- |
| `UPLOAD_DIR` | `uploads` | Where multipart uploads land before processing. | `config.go` |
| `OUTPUT_DIR` | `outputs` | Where per-job output artifacts live. | `config.go` |
| `TEMP_DIR` | `temp` | Scratch directory for short-lived files (probes, etc). | `config.go` |
| `MAX_FILE_SIZE_BYTES` | `1073741824` (1 GiB) | Hard cap on multipart uploads to `/api/upload`. | `config.go` |
| `MAX_VIDEO_UPLOAD_SIZE_BYTES` | matches `MAX_FILE_SIZE_BYTES` | Hard cap on direct-to-S3 video uploads. Independent so you can let videos be bigger. | `config.go` |
| `COMMAND_TIMEOUT_SECONDS` | `21600` (6 h) | Per-command timeout passed to FFmpeg/ImageMagick/etc. via `context.WithTimeout`. | `config.go` |
| `ANALYSIS_WORKERS` | `1` | Concurrent goroutines draining the analysis (Ollama) queue. | `config.go` |
| `ANALYSIS_GPU_MAX_WAIT_SECONDS` | `120` | MM94. How long one GPU step of the background analysis (its Whisper or Ollama call) waits for a GPU slot at background priority before the analysis is dropped (logged `gpu-scheduler: ... dropped after waiting ... (max wait)`; no retry). | `config.go`, `analysis_queue.go` |
| `AI_ENABLED` | `true` | Master switch — when `false`, the `AIService` is not built and AI ops fail with "AI service is not enabled". | `config.go` |
| `PROD` | `false` | Legacy flag that used to pin whisper to GPU 0. Now mostly inert; the GPU scheduler is the source of truth. | `transcribe.go` |
| `DOWNLOAD_LINK_SECRET` | _(empty)_ | **Secret** (MM80). Keys the AES-GCM sealed tokens of `POST /api/download/:jobId/link`. Empty = a random per-process key: links minted before a restart stop working (they live for minutes; the UI mints one per click), so it is optional. Set any long random string (`openssl rand -hex 32`) to survive restarts. Never log it. | `config.go`, `internal/dllink` |
| `DOWNLOAD_LINK_TTL_SECONDS` | `300` | Lifetime of a signed download link (MM80), clamped to 30..3600. Only the START of a download must happen inside it; a running download and its Range resumes keep the token they began with, so keep it short. | `config.go` |
| `JOB_STATUS_OWNERSHIP_ENFORCE` | `false` | MA08 rollout switch. `true` makes `GET /api/job/:id` and `/events` 404 (byte-identical to a missing job) for callers who do not own the job; `false` logs `job status ownership: would deny job <id>` once per job, counts `mm_job_status_ownership_would_deny_total`, and allows. Turn on only after the web UI deploy (it sends identity on every poll and `?sid=` on every EventSource). | `config.go`, `handlers/job_access.go` |
| `RATE_LIMIT_PER_IP_BURST_AUTHED` | `60` | MA08. Per-IP per-second burst for requests carrying a verified Firebase principal (anonymous keeps `RATE_LIMIT_PER_IP_BURST`, 20). The key is still the IP; invalid tokens count as anonymous. | `config.go`, `limits.GlobalIPRPS` |
| `PUBLIC_API_BASE_URL` | `https://api.media-manipulator.com` | MA08. Origin prefixed to `/api/...` paths to build `absoluteUrl` / `downloadAbsoluteUrl` for native clients. Trailing `/` trimmed; a trailing `/api` is stripped once with a WARN (paths already start with `/api/`). | `config.go` |
| `RATE_LIMIT_RESULT_MP3_PER_SESSION_PER_HOUR` / `_PER_IP_PER_HOUR` | `20` / `40` | MM81. Route bucket `result_mp3` (tool `result_mp3`) on `POST /api/download/:jobId/mp3` ("Download as MP3" of a WAV result: one ffmpeg encode, no GPU, no quota). Every POST counts, including repeat clicks answered from the cache. Operators exempt. | `config.go`, `cmd/api/main.go` |

### 4.2 S3

| Var | Default | Effect |
| --- | --- | --- |
| `AWS_REGION` | `us-west-2` | Region for the S3 client. |
| `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` / `AWS_SESSION_TOKEN` | (env-only) | Standard AWS SDK credential chain. Prefer IAM role on EC2; env vars only for local dev. |
| `AWS_S3_ENDPOINT` | `""` | If set, overrides the S3 endpoint URL (used for tests/MinIO). |
| `S3_BUCKET` | `media-manipulator` | Bucket for both uploads and results. |
| `S3_PRESIGN_TTL_SECONDS` | `900` (15 min) | Lifetime of the presigned PUT URL handed back from `/video-upload/presign`. |
| `S3_RESULT_PRESIGN_TTL_SECONDS` | `1800` (30 min) | Lifetime of the presigned GET URL handed back when a transcode finishes. |
| `S3_RESULT_PREFIX` | `results` | Key prefix for transcode result tarballs. |

#### 4.2.1 Retention sweeper and the S3 lifecycle backstop (MM23)

**What deletes what.** Since MM23 the cleanup worker (same ticker, `CLEANUP_ENABLED`, `CLEANUP_INTERVAL_SECONDS`, default 15 min) does four things per tick, in this order:

1. **Ledger sweeper** (primary). Deletes whatever `mm_retained_objects` says has expired (`expires_at < now() AND deleted_at IS NULL`, oldest first, `FOR UPDATE SKIP LOCKED`): job `uploads/<id>` and `outputs/<id>` directories, S3 objects plus their proxy / sprite / peaks derivatives (`DeleteObjects`, at most 1,000 keys per call), Darkroom assets and projects (database rows first, S3 keys after), `job_row` anonymization (keeps counts and timings, nulls the result key / file name / file-name-like options and the media-asset hashes) and `metadata_report` rows. It never acts without a ledger row and refuses any disk locator that is not a single path segment under `UPLOAD_DIR` / `OUTPUT_DIR`, and any S3 key outside the `videos/`, `S3_RESULT_PREFIX` (`results/`) and `CONTENT_STUDIO_S3_PREFIX` (`studio/`) prefixes.
2. **Orphan walker** (safety net). The old mtime walker, now only for top-level entries with **no live ledger row**, at the global `UPLOAD_RETENTION_SECONDS` / `OUTPUT_RETENTION_SECONDS` (24 h) and `TEMP_RETENTION_SECONDS` (1 h). Entries the ledger tracks are never touched by it, whatever their age. If the ledger lookup fails the root is skipped for that tick. The `.mm-retention` marker is **no longer read**; a directory that still carries one is left alone for 30 days (the longest window old builds wrote), then treated as an ordinary orphan. Remove that guard (`legacyMarkerFile` in `internal/cleanup/worker.go`) once 31 days have passed.
3. **`JobManager.CleanupOldJobs`** (`RETENTION_JOB_MAP_MAX_AGE_HOURS`, default 24) trims finished jobs from the in-memory map. Account history no longer depends on that map: it reads `mm_conversion_jobs` plus the ledger, so it survives restarts.
4. **Postgres purges**, at most once an hour, 5,000 rows per statement: `mm_usage_counters` older than 400 days; `mm_safety_incidents` with `retention_until < now()` and `legal_hold = false`; raw IPs (`ip`, `cf_connecting_ip`, `x_forwarded_for`) set to NULL on `mm_api_requests` and `ip` on `mm_rate_limit_events` older than 90 days; `mm_cleanup_runs` older than 180 days (their path rows cascade); ledger rows that were stamped `deleted_at` more than 30 days ago. Since MM164 also rule `tool_feedback_text`: `mm_tool_feedback` rows older than 2 years lose `body`, `reply_email` and `session_id` (an UPDATE; the counts stay). Since MM208 also the connector rules: `connector_calls` (`mm_connector_calls` older than 30 days), `connector_tokens` and `connector_sessions` (expired more than a day ago), and `connector_grants` (revoked, refresh expired, or never finished, more than 30 days ago). Since MM180 also rules `app_waitlist_unconfirmed` (unconfirmed `mm_app_waitlist` rows 7 days after their last confirmation email) and `app_waitlist_expired` (every row after 24 months), both DELETEs. Since MM227 also the Darkroom **derive-orphan rule** (`purge.derive_orphans`): an AI derive (Clean voice, Isolate vocals, Isolate music) creates its audio asset before the job runs, and before MM227 a failed job left that row for ever ("Building preview…" after a reload). The API now deletes it when the job fails; this hourly pass clears the rows left from before, and any whose removal at failure time did not finish. It selects `studio_assets` rows with `media_kind = 'audio'`, `s3_key_proxy IS NULL`, `probe_json = '{}'`, a name ending in ` — cleaned`, ` — vocals`, ` — music` or ` — derived`, created more than 24 h ago (or `COMMAND_TIMEOUT_SECONDS` + 1 h if that is longer), oldest first, at most 100 per pass, and deletes each one exactly as the bin's Delete does (its ledger row through the inline sweep: the row, its S3 keys and their proxy/peaks; a row with no ledger row: its keys, then the row). Uploads never match (they store ffprobe's report), nor do voiceovers (created with their proxy). Dry run (`RETENTION_SWEEP_DRY_RUN` or `CLEANUP_DRY_RUN`) only counts; the count is in the `retention purges complete` log line and `mm_cleanup_runs.properties->'purge'->'derive_orphans'`. To see what it would take:

```sql
SELECT id, project_id, original_file_name, created_at FROM studio_assets
WHERE media_kind = 'audio' AND s3_key_proxy IS NULL AND probe_json = '{}'::jsonb
  AND created_at < now() - interval '24 hours'
  AND original_file_name LIKE ANY (ARRAY['% — cleaned', '% — derived', '% — music', '% — vocals'])
ORDER BY created_at;
```

**Metadata reports (ADR-0010; default changed 2026-10-24: delete with the file).** The default is now to delete a job's `metadata.json` / `metadata.result.json` together with its files: `mm_user_settings.delete_metadata_reports` defaults to `true` (migration `20261024003_default_delete_metadata_reports`) and a signed-in user with no settings row is treated the same. Only an owner who explicitly set `delete_metadata_reports` to `false` ("keep") keeps reports: sweeping their `output_dir` removes everything **except** the metadata documents, after first writing a parked `metadata_report` ledger row (`keep_with_account = true`, `expires_at = 9999-12-31`), and the account history "Metadata" button keeps working after the media is gone. The migration also switches existing rows that were never edited (`updated_at = created_at`, i.e. their `false` was the old automatic default, not a choice); rows a user edited keep their value, so an explicit "keep" is never overridden. The hourly purge pass un-parks parked rows of owners with `delete_metadata_reports = true` **or no settings row**; the next sweep deletes the documents. Guests keep nothing.

**Knobs** (all in `internal/config/config.go`):

| Var | Default | Effect |
| --- | --- | --- |
| `RETENTION_SWEEP_DRY_RUN` | `true` | **Safety switch.** While true the sweeper, the orphan walker and the purges only count and log what they *would* delete (`mm_retention_would_delete_total{kind}`, `mm_cleanup_runs.properties`), and nothing is deleted or changed. Set `false` to enforce. `CLEANUP_DRY_RUN=true` (older flag) also forces dry run. |
| `RETENTION_SWEEP_BATCH` | `200` | Ledger rows claimed per batch. |
| `RETENTION_SWEEP_BUDGET_SECONDS` | `300` | Per-tick time budget; a bigger backlog continues next tick (`properties.truncated`). |
| `RETENTION_MAX_ATTEMPTS` | `10` | After this many failed deletes a row is kept, never retried, logged at error and counted in `mm_retention_gave_up_total{kind}`. Backoff is 5 min x 2^attempts, capped at 6 h. A missing file / `NoSuchKey` counts as success. |
| `RETENTION_JOB_MAP_MAX_AGE_HOURS` | `24` | In-memory job map trim age. |

**Reading the audit.** One `mm_cleanup_runs` row per tick. `properties` is JSON: `dryRun`, `kinds.<kind>.{deleted,wouldDelete,errors,deferred,gaveUp,bytes}`, `backlogDue`, `gaveUp`, `truncated`, `purge.<rule>`, `orphanDirs`, `orphanFiles`. `mm_cleanup_deleted_paths` lists up to `CLEANUP_AUDIT_MAX_PATHS_PER_RUN` entries (`kind/locator`; dry-run rows carry `error_message = 'dry_run'`).

```sql
-- last 10 ticks, newest first
SELECT started_at, status, deleted_dirs, deleted_files, deleted_bytes, error_message,
       properties->>'dryRun' AS dry, properties->'kinds' AS kinds, properties->'purge' AS purge
FROM mm_cleanup_runs ORDER BY started_at DESC LIMIT 10;

-- rows the sweeper gave up on (need a human)
SELECT id, kind, locator, attempts, delete_error, expires_at FROM mm_retained_objects
WHERE deleted_at IS NULL AND expires_at < now() AND attempts >= 10;
```

Metrics: `mm_retention_swept_total{kind}`, `mm_retention_would_delete_total{kind}`, `mm_retention_sweep_errors_total{kind}`, `mm_retention_gave_up_total{kind}`, `mm_retention_backlog{state="due"|"gave_up"}`. The server analytics event `server_retention_swept {kind, countBucket}` is emitted once per kind per tick that deleted something (never in dry run); it is dropped today for lack of a visitor id, like the billing events.

**Forcing a sweep.** There is no endpoint for the ticker (MM24's user-delete routes run an inline sweep of just the caller's rows, 4.2.2). To run one now: `sudo systemctl restart media-manipulator-api` (the worker runs a tick immediately at boot), or lower `CLEANUP_INTERVAL_SECONDS`. To make one row due: `UPDATE mm_retained_objects SET expires_at = now() - interval '1 minute', next_attempt_at = NULL WHERE id = '...';` then wait for a tick. To retry a given-up row: `UPDATE mm_retained_objects SET attempts = 0, next_attempt_at = NULL WHERE id = '...';`.

**First deploy / rollout (read this before enabling).**

1. Run migration `20261023005_add_retention_sweeper` (adds `next_attempt_at`, `keep_with_account` and indexes; deletes nothing). The `mm_api_requests` index builds under a write lock: pick a quiet minute, or pre-create it with `CREATE INDEX CONCURRENTLY IF NOT EXISTS mm_api_requests_ip_scrub_idx ON mm_api_requests(created_at) WHERE ip IS NOT NULL OR cf_connecting_ip IS NOT NULL OR x_forwarded_for IS NOT NULL;`.
2. Deploy with the default `RETENTION_SWEEP_DRY_RUN=true`. Pre-MM22 data has no ledger rows, so the ledger sweeper has little to do at first; the orphan walker's dry-run output shows exactly which pre-existing directories it would remove at 24 h.
3. After about a day, read `mm_cleanup_runs` (query above). Check `kinds`, `orphanDirs` and the `mm_cleanup_deleted_paths` sample against what you expect. If anything looks wrong, stop here.
4. Enforce: set `RETENTION_SWEEP_DRY_RUN=false` **and** `CLEANUP_DRY_RUN=false`, restart. Watch `mm_retention_sweep_errors_total` and `mm_retention_gave_up_total` for the first hour.
5. Rollback is flipping `RETENTION_SWEEP_DRY_RUN=true` and restarting. Deleted data is not recoverable (there are no backups of media).

**S3 lifecycle backstop (a human step, not done by code).** The sweeper only deletes objects that have a ledger row. Anything uploaded before MM22, and anything whose registration failed (`mm_retention_register_failed_total`), has none, so S3 itself must expire it. Rule: prefixes `videos/`, `results/`, `studio/` (the prefix values of `S3_RESULT_PREFIX` and `CONTENT_STUDIO_S3_PREFIX`; adjust if you changed them) expire current versions 2 years + 7 days = **737 days** after creation, which is longer than the maximum 2-year user window plus a week of slack, so it never beats the sweeper for a ledgered object. Also abort incomplete multipart uploads after 7 days. Do not apply it to the whole bucket: `double-raven/`, `documents/`, `feedback/` and `chatlab/` belong to the Double Raven portal.

Console steps (S3 console, us-west-2):

1. S3 > Buckets > `media-manipulator` (your `S3_BUCKET`) > **Management** > **Lifecycle rules** > **Create lifecycle rule**.
2. Rule name `mm-retention-backstop-videos`. Scope: **Limit the scope of this rule using one or more filters**, prefix `videos/`. Tick the acknowledgement.
3. Lifecycle rule actions: tick **Expire current versions of objects** and **Delete incomplete multipart uploads**. (If the bucket is versioned also tick **Permanently delete noncurrent versions of objects** with 7 days.)
4. Expire current versions: **737** days after object creation. Incomplete multipart uploads: **7** days.
5. **Create rule**. Repeat for `results/` (`mm-retention-backstop-results`) and `studio/` (`mm-retention-backstop-studio`). If a rule already exists for a prefix, edit it instead.

Equivalent JSON (`aws s3api put-bucket-lifecycle-configuration --bucket "$S3_BUCKET" --lifecycle-configuration file://lifecycle.json`; this REPLACES the bucket's whole lifecycle configuration, so merge with any existing rules first: `aws s3api get-bucket-lifecycle-configuration --bucket "$S3_BUCKET"`):

```json
{
  "Rules": [
    {
      "ID": "mm-retention-backstop-videos",
      "Status": "Enabled",
      "Filter": { "Prefix": "videos/" },
      "Expiration": { "Days": 737 },
      "AbortIncompleteMultipartUpload": { "DaysAfterInitiation": 7 }
    },
    {
      "ID": "mm-retention-backstop-results",
      "Status": "Enabled",
      "Filter": { "Prefix": "results/" },
      "Expiration": { "Days": 737 },
      "AbortIncompleteMultipartUpload": { "DaysAfterInitiation": 7 }
    },
    {
      "ID": "mm-retention-backstop-studio",
      "Status": "Enabled",
      "Filter": { "Prefix": "studio/" },
      "Expiration": { "Days": 737 },
      "AbortIncompleteMultipartUpload": { "DaysAfterInitiation": 7 }
    }
  ]
}
```

Note: the earliest this rule deletes anything is 737 days after the oldest object, so it cannot hurt a recent upload; and because a user's maximum window is 2 years, it can only ever remove objects the ledger has already forgotten.

#### 4.2.2 User deletion, account deletion and export (MM24)

**Deploy first:** run migration `20261023006_add_deletion_and_export` (adds `mm_retained_objects.kept_longer` and the `mm_account_deletions` table; deletes nothing). Until it runs, "keep longer", account deletion's tombstone and the sign-in tombstone check fail (the sign-in check fails closed: no session claim, logged as `tombstone lookup failed`).

**Inline sweep.** `DELETE /api/jobs/:jobId`, `DELETE /api/studio/projects/:id`, `POST /api/account/data/delete-all` and `DELETE /api/account` mark the matching ledger rows due and run the same per-kind deleters the ticker uses, synchronously for at most 30 s (`pending: N` in the response is what is left; the ticker finishes it). User deletes ignore `RETENTION_SWEEP_DRY_RUN` and `CLEANUP_ENABLED`: they act only on rows the caller just asked to delete. They also delete parked metadata reports and the whole output directory (no "keep metadata" exception). Stuck row: same SQL as 4.2.1.

**Detached job rows (MM234).** A deleted job (`DELETE /api/jobs/:jobId`, delete-all, account deletion) keeps its `mm_conversion_jobs` row for counts and timings, but with `user_id` **and** `session_id` NULL, so no later `/account/sync` on the same session (same or another account) can claim it back into History. Rows reclaimed before this fix stay as "Expired" in History until the user deletes them again (no backfill). Real-SQL test: `MM_CLAIM_TEST_DSN=<migrated _tmp db> go test ./internal/telemetry ./internal/handlers -run 'Detach|Postgres$'`.

**Account deletion** (`DELETE /api/account`, body `{"confirm":"DELETE MY ACCOUNT"}`, Firebase `auth_time` < 5 min else `401 reauth_required`). Order: Stripe cancel, sweep (halts with files pending: it never orphans files), projects, settings + grants, job anonymize, analytics DSR, tombstone, `mm_users` row, Firebase user. A halted run returns 502 with `retryable: true` and per-step status; the same signed-in user calls again and it resumes (an already-removed `mm_users` row skips the data steps). Metric: `mm_account_deleted_total{result="completed|incomplete|files_pending"}`; `mm_data_deleted_total{scope="item|project|all"}`.

**Analytics DSR dependency.** Step "analytics" does `POST $ANALYTICS_INGEST_URL/v1/dsr/delete` with the caller's own Firebase ID token (person scope; the analytics service verifies it against the same Firebase project; 5 req/min/IP there). A failure is reported as `analytics: "failed"` in the response and does NOT block deletion; finish it by hand with the analytics admin DSR tool. `ANALYTICS_INGEST_URL` empty reports `not_configured`. Stripe: with billing not configured the step reports `skipped`.

**Tombstone.** `mm_account_deletions(firebase_uid_hash, deleted_at)` holds sha256(salt:uid) for 30 days (purge rule `account_deletions`, hourly with the other purges). A sign-in with that uid inside 30 days still gets its account, but `/account/sync` claims no prior session rows.

**Export** (`GET /api/account/data/export`): streamed zip (history, projects, files, account, metadata reports, README), 3 per hour per user (Redis when `RATE_LIMIT_ENABLED`, plus an in-process floor).

**Download after restart.** `GET /api/download/:jobId` and `/api/result/:jobId` fall back to Postgres + the ledger when the in-memory job is gone, with the MM05 ownership rules; a job with no live ledger row is 404 even if a file lingers.

### 4.3 Whisper / transcription

| Var | Default | Effect |
| --- | --- | --- |
| `WHISPER_CT2_BIN` | `/opt/creatv/whisper-ct2/bin/whisper-ctranslate2` | Path to the binary. If the path doesn't exist, the resolver falls back to the default constant, then `$PATH`. |
| `WHISPER_CT2_MODEL` | `medium` (transcribe.go) / `large-v3` (analysis_queue.go) | Whisper model name to load. |
| `WHISPER_CT2_DEVICE` | `cuda` | `cuda` or `cpu`. |
| `WHISPER_CT2_DEVICE_INDEX` | unset | **Preference list** (comma-separated allowed, e.g. `"0"` or `"0,1"`). Scheduler falls through on capacity. |
| `WHISPER_CT2_FORCE_DEVICE_INDEX` | unset | Hard pin — waits for the specific GPU even if it's full, never falls back. |
| `WHISPER_DISABLE_GPU_AUTOSELECT` | `false` | Skips nvidia-smi probing for device choice (legacy escape). |
| `WHISPER_CT2_COMPUTE_TYPE` | `float16` | `float16`, `float32`, `int8`, `int8_float16`. Drives VRAM estimate too. |
| `WHISPER_CT2_VAD_FILTER` | `true` | Enable voice-activity-detection trimming. |
| `WHISPER_CT2_BATCHED` | `false` (transcribe.go) / `true` (analysis_queue.go) | Enable batched inference. |
| `WHISPER_CT2_BATCH_SIZE` | `8` | Batch size when batched mode is on. |
| `WHISPER_CT2_LANGUAGE` | unset (auto-detect) | BCP-47 language hint. |
| `WHISPER_CT2_OUTPUT_DIR` | `/tmp/ct2_out` | Scratch dir for whisper's JSON output. |
| `WHISPER_GPU_CONCURRENCY` | `1` | Process-wide semaphore on concurrent whisper invocations. Bump to your GPU count for true multi-GPU parallel. |
| `WHISPER_HF_CACHE_DIR` | unset → falls back to `HF_HOME` | Explicit `HF_HOME` override applied to the subprocess. Use this when systemd doesn't carry your shell's `HF_HOME`. |
| `HF_HOME` | unset | HuggingFace cache root. Models live under `$HF_HOME/hub/`. |
| `WHISPER_ALLOW_HF_NETWORK` | `false` | Default is offline (`HF_HUB_OFFLINE=1`, `TRANSFORMERS_OFFLINE=1`). Set to `true` only when downloading a new model. |
| `GPU_SCHED_MAX_JOBS_PER_GPU` | `1` | Per-GPU concurrent job cap. |
| `GPU_SCHED_SAFETY_MARGIN_MIB` | `512` | Required-free padding on top of the VRAM estimate. |
| `GPU_SCHED_AGING_MINUTES` | `10` | A standard waiter older than this is served ahead of Premium (0 disables). Background waiters never age. |
| `TRANSCRIBE_SPEAKERS_ENABLED` | `false` | MM200 "Label speakers" on the two transcription tools. Off: the option is hidden (`GET /api/features` `speakers:false`) and `/upload` / `/video-upload/complete` refuse `speakers:true` with a 400 before any allowance is spent. Turn on only after the speakers venv and model below are installed **and** the Privacy Policy sentence about voice signatures is live. |
| `TRANSCRIBE_SPEAKERS_BIN` | `/opt/creatv/whisper-ct2-speakers/bin/whisper-ctranslate2` | The speakers venv (§7.7.1). A speakers job uses this program and never falls back to `WHISPER_CT2_BIN` (that venv has no pyannote.audio). |
| `TRANSCRIBE_SPEAKERS_HF_TOKEN` | unset | Optional read-only Hugging Face token. Passed to the speakers process as `HF_TOKEN` (environment only, never the command line). Used only when `WHISPER_ALLOW_HF_NETWORK=1` lets the program fetch a missing model; with the model in the cache, offline runs need no token. |

### 4.4 Ollama (analysis + caption translation)

| Var | Default | Effect |
| --- | --- | --- |
| `OLLAMA_URL` | `http://localhost:11434` | Base URL of the Ollama HTTP API. |
| `OLLAMA_GPU_INDEX_BY_URL` | empty | **MM94, set this on the server.** Which card each Ollama daemon is pinned to, so the API's GPU slot for an Ollama call waits for that card: comma-separated `<daemon>=<nvidia-smi index>`, `<daemon>` a URL or `host:port` (`localhost` = `127.0.0.1`), `none` for an unpinned daemon. Server value: `127.0.0.1:11434=1,127.0.0.1:11435=1,127.0.0.1:11436=none`. A daemon not listed gets unpinned slots (logged once). Startup logs `gpu-scheduler: ollama daemon <host:port> → GPU <n>` for each configured daemon; check it against the systemd units. |
| `OLLAMA_VRAM_MIB` | `10000` | MM94. VRAM an Ollama slot asks for when the model has no entry below (document scan's long-standing figure). |
| `OLLAMA_VRAM_MIB_BY_MODEL` | empty | MM94. Per-model slot VRAM, `model=MiB,...` (exact model names). Fill from the section 7.2 VRAM table, e.g. `qwen3-vl:8b-instruct-q8_0=14700`. |
| `OLLAMA_TIMEOUT_SECONDS` | `300` | Per-request timeout for chat completions. |
| `OLLAMA_VLM_MODEL` | `qwen3-vl:8b-instruct-q8_0` | Vision-language model used by the transcript analyzer (`analysis_queue.go`). |
| `OLLAMA_TEXT_MODEL` | falls back to `OLLAMA_VLM_MODEL` | Text-only model for transcript summary/safety review. |
| `OLLAMA_CAPTIONS_MODEL` | `mm-captions-translategemma-12b` | Translation model invoked for additional caption tracks. |
| `OLLAMA_VLM_FRAME_INTERVAL_SECONDS` | `10` | When analyzing silent video, sample one frame every N seconds. |
| `OLLAMA_VLM_MAX_WIDTH` | `768` | Max width of frames sent to the VLM. |
| `OLLAMA_VLM_MAX_FRAMES` | `24` | Max frames per analysis batch. |
| `OLLAMA_VLM_BATCH_SIZE` | `4` | Inner batch size when calling the VLM. |
| `SUMMARY_ENABLED` | `false` | MM74 video summary master switch. Off: `/api/summarize/capabilities` says `enabled:false` and `POST /api/summarize/start` answers 503 `summary_unavailable` (refunded). Section 7.14. |
| `OLLAMA_SUMMARY_MODEL` | `qwen3.5:9b-q8_0` | MM74 synthesis model (the text model already on the `OLLAMA_URL` daemon). The frame pass always uses `OLLAMA_VLM_MODEL`. |
| `OLLAMA_SUMMARY_DEEP_MODEL` | empty (deep off) | MM74 `deep` synthesis model for Pro, e.g. `qwen3.8:27b`. Needs `OLLAMA_SUMMARY_DEEP_URL` too. **Leave unset until Mitch's benchmark passes** (section 7.14). |
| `OLLAMA_SUMMARY_DEEP_URL` | empty (deep off) | MM74 daemon serving the deep model: the third, unpinned daemon `http://127.0.0.1:11436` (`ollama-mm-summary.service`). |
| `OLLAMA_SUMMARY_MAX_INPUT_TOKENS` | `12000` | MM74 synthesis input budget (estimated). Over it, the least informative frame notes are dropped first, then the transcript is condensed; each adds a caveat to the summary. `num_ctx` is this + 4096. |
| `SUMMARY_WORKERS` | `1` | MM74 summary queue workers (serial, like `ANALYSIS_WORKERS`): two summaries never load models at once. Keep 1 on the two-card box. |
| `SUMMARY_STAGE_TIMEOUT_SECONDS` | `1800` | MM74 bound on each heavy stage (audio, frames, vision, synthesis); a timeout fails the job and refunds its `ai_ops`. The whole job is bounded by `COMMAND_TIMEOUT_SECONDS`. |

### 4.5 AI image / audio toolchain

| Var | Default | Effect |
| --- | --- | --- |
| `AI_ROOT_DIR` | `/opt/media-manipulator-ai` | Root of every Python venv / script / model directory below. |
| `AI_CUDA_GPU` | `1` | nvidia-smi index of the card the CUDA AI tools run on (rembg, face privacy, redaction, LaMa, DeepFilterNet, Demucs). MM94: it is BOTH the GPU slot's `ForceIndex` and the subprocess's `CUDA_VISIBLE_DEVICES` (with `CUDA_DEVICE_ORDER=PCI_BUS_ID`); rembg exports it after sourcing `AI_REMBG_ENV_SCRIPT`, so the script's own default no longer decides the card. |
| `AI_VULKAN_GPU` | `1` | Card for Real-ESRGAN ncnn (`-g`), and that op's slot `ForceIndex`. Assumes the Vulkan device index equals the nvidia-smi index (true on the two-5080 host); if they ever differ, the slot guards the wrong card. |
| `AI_RIFE_GPU` | `1` | Card for RIFE frame interpolation (`--gpu`), and that op's slot `ForceIndex`. Same Vulkan-index note. |
| `AI_VRAM_MIB_<TOOL>` | `4096` each | MM94. VRAM the tool's GPU slot asks for (plus `GPU_SCHED_SAFETY_MARGIN_MIB`). `<TOOL>`: `REMOVE_BACKGROUND`, `AI_UPSCALE`, `FACE_PRIVACY`, `REDACT_TEXT`, `REMOVE_OBJECT`, `DEEPFILTER`, `DEMUCS`, `FRAME_INTERPOLATION`. 4096 is an unmeasured placeholder; set each from the section 7.2 VRAM table. |
| `AI_DEEPFILTER_BIN` | `${AI_ROOT_DIR}/venvs/audio-clean/bin/deepFilter` | DeepFilterNet (audio denoise). |
| `AI_DEMUCS_BIN` | `${AI_ROOT_DIR}/venvs/audio-separate/bin/demucs` | Demucs (vocals isolate/remove, and the MM201 stem split). |
| `AI_DEMUCS_MODEL` | `htdemucs` | MM201. Demucs model for the vocal jobs and the 2- and 4-stem split (`-n`). Configuration, so a newer model can become the default without a code change. |
| `AI_DEMUCS_6S_MODEL` | `htdemucs_6s` | MM201. Six-source model for a 6-stem split (vocals, drums, bass, guitar, piano, other). Its weights (`5c90dfd2-34c22ccb.th`) download into the torch hub cache of the API's user on its first run; run it once by hand first (see below). |
| `AI_DEMUCS_6S_ENABLED` | `false` | MM201. While false, `/upload` refuses `ai.stems: 6` with a 400 before any allowance is spent and `GET /api/features` reports `stems6: false`, so the vocal remover offers only 2 and 4. Turn on only after listening to a six-stem run on the server: the model's makers call piano its weakest source. A six-stem split never goes to a rented GPU (`demucs[6s]` is a Never row) until the audio burst image's path list copies the six-source weights. |
| `AI_VISION_PYTHON` | `${AI_ROOT_DIR}/venvs/vision-privacy/bin/python` | Python that runs face_privacy and text-PII scripts. |
| `AI_FACE_PRIVACY_SCRIPT` | `${AI_ROOT_DIR}/scripts/face_privacy.py` | Path to the runtime script (a reference copy lives at `scripts/server/face_privacy.py` in the repo). |
| `AI_TEXT_REDACT_SCRIPT` | `${AI_ROOT_DIR}/scripts/redact_text_pii.py` | OCR-based text redaction script. |
| `AI_REMBG_BIN` | `${AI_ROOT_DIR}/venvs/bg-remove/bin/rembg` | rembg CLI for background removal. |
| `AI_REMBG_ENV_SCRIPT` | `${AI_ROOT_DIR}/env/onnxruntime-cuda-bg-remove.sh` | Shell script that exports CUDA paths for rembg. |
| `AI_REMBG_MODEL_DIR` | `${AI_ROOT_DIR}/models/rembg` | rembg model cache. |
| `AI_REALESRGAN_BIN` | `${AI_ROOT_DIR}/bin/realesrgan-ncnn-vulkan/realesrgan-ncnn-vulkan` | RealESRGAN Vulkan binary. |
| `AI_UPSCALE_MAX_OUTPUT_PIXELS` | `67108864` | MM195. The largest AI upscale result, in pixels, for every size (2x, 4x, 8x); the same default as `IMAGE_RESTORE_MAX_OUTPUT_PIXELS` (about 67 megapixels). `/upload` reads the image's size from its header and refuses a larger result with 422 `upscale_too_large` `{width, height, scale, maxPixels, largestScale}` before a job exists, so nothing is spent; `UpscaleImage` checks again before it asks for a GPU slot. Before MM195 there was no limit (a 12-megapixel photo at 4x became a 192-megapixel PNG); raise the number to allow bigger results. |
| `AI_UPSCALE_8X_ENABLED` | `false` | MM195. While false, `/upload` refuses `ai.upscaleScale: 8` with a 400 (`reason: upscale_scale`) before any allowance is spent, and `GET /api/features` reports `upscale8x: false`, so the AI upscaler offers only 2x and 4x. Turn on after the live check below. 8x is one AI job, two GPU passes under one `ai_upscale` slot, and still capped by `AI_UPSCALE_MAX_OUTPUT_PIXELS` (with the default, a source of about one megapixel). |
| `AI_UPSCALE_8X_METHOD` | `x4x2` | MM195. How 8x is made: `x4x2` = 4x, then the model's own 2x pass; `x4x4half` = 4x, 4x again, then halved with a Lanczos-3 filter in Go (premultiplied alpha, one at a time, about 4 bytes a pixel of the 16x image in RAM, so up to about 1 GB at the default limit; outside the GPU slot). Only `realesr-animevideov3` has real 2x weights (`realesr-animevideov3-x2.param/.bin`); `realesrgan-x4plus` and `realesrgan-x4plus-anime` have only 4x weights and the binary ignores `-s` for them (its "2x" is the 4x network cut down, the known crop/zoom), so under `x4x2` those two run `x4x4half`. `GET /api/features` reports each model's effective method in `upscale8xMethod` while 8x is on. Anything else is `x4x2` with a startup WARN. **2x (MM235, no variable):** the same reason, so 2x on those two models is one 4x pass in the `ai_upscale` slot, then the same Lanczos-3 halving outside the slot (exactly 2x the source, the source's framing); `realesr-animevideov3` keeps its own `-s 2`. `upscale2xMethod` in `GET /api/features` says `native` or `x4half` per model, always. The 4x intermediate has four times the result's pixels, so `AI_UPSCALE_MAX_OUTPUT_PIXELS` bounds it (about 1.3 GB RAM peak and a temp PNG under 1 GB at the default, one halving at a time, shared with 8x); lower that limit if the server is short of RAM. |
| `AI_VULKAN_ENV_SCRIPT` | `${AI_ROOT_DIR}/env/vulkan-nvidia.sh` | Shell script that exports Vulkan paths. |
| `AI_LAMA_PYTHON` | `${AI_ROOT_DIR}/venvs/inpaint/bin/python` | Python for simple_lama_inpainting (object removal). |
| `AI_REMOVE_OBJECT_SCRIPT` | `${AI_ROOT_DIR}/scripts/remove_object_lama.py` | The runtime path for the object-removal script. |

> **Note on the AI scripts:** the reference copies in
> `scripts/server/*.py` are checked into the repo so updates are reviewable.
> The runtime path on the server is set by the env vars above and is
> conventionally `/opt/media-manipulator-ai/scripts/*.py`. Deploy with
> `sudo cp scripts/server/<script>.py /opt/media-manipulator-ai/scripts/`.

> **AI Video Restoration install:** the six-model restoration pipeline
> (Real-ESRGAN, SwinIR, HAT, BasicVSR++, RVRT, VRT) needs two extra venvs
> (`restore-sr`, `restore-vsr-mm`), five repo clones, model weights, and the
> `restore_frames.py` / `restore_video.py` scripts deployed. The full
> operator procedure — including the Blackwell (sm_120) torch cu128 and
> mmcv-from-source requirements — lives in
> [`docs/INSTALL_VIDEO_RESTORATION.md`](docs/INSTALL_VIDEO_RESTORATION.md).

### 4.6 AI Video Restoration

| Var | Default | Effect |
| --- | --- | --- |
| `RESTORE_ENABLED` | `true` | Master switch for `/api/video-restore/*` (off → 503 on start, `enabled:false` in capabilities). |
| `RESTORE_BASICVSRPP_ENABLED` | `true` | Independent flag for BasicVSR++ (its mmcv/mmagic venv is the most fragile install). |
| `RESTORE_MAX_CLIP_SECONDS` | `15` | Hard cap on the selected snippet window. |
| `RESTORE_RECOMMENDED_CLIP_SECONDS` | `10` | Soft cap surfaced in capabilities; the UI warns above it. |
| `RESTORE_MAX_FRAMES` | `450` | Frame cap — enforced fps-aware at probe time and re-checked after extraction. |
| `RESTORE_MAX_SOURCE_WIDTH` / `_HEIGHT` | `1920` / `1080` | Source resolution caps (restoration targets low-res footage). |
| `RESTORE_MAX_CONCURRENT_JOBS` | `1` | Process-wide restore job semaphore; queued jobs stay `pending` with stage `queued`. |
| `RESTORE_MODEL_TIMEOUT_SECONDS` | `4500` | Per-model subprocess timeout. |
| `RESTORE_RESULT_PRESIGN_TTL_SECONDS` | `21600` | Result tarball download-link TTL (6h — the archives are huge). |
| `RESTORE_RATE_LIMIT_PER_SESSION_PER_HOUR` / `_PER_IP_PER_HOUR` | `2` / `4` | Dedicated rate bucket for `/api/video-restore/start`. |
| `AI_RESTORE_CUDA_GPU` | `0` | CUDA index of the 16GB RTX 5080 (PyTorch models pin to it). |
| `AI_RESTORE_VULKAN_GPU` | `1` | Vulkan index for realesrgan-ncnn. |
| `AI_RESTORE_PYTHON` | `${AI_ROOT_DIR}/venvs/restore-sr/bin/python` | venv python for SwinIR/HAT/RVRT/VRT. |
| `AI_RESTORE_MM_PYTHON` | `${AI_ROOT_DIR}/venvs/restore-vsr-mm/bin/python` | venv python for BasicVSR++ (mmcv/mmagic). |
| `AI_RESTORE_FRAMES_SCRIPT` | `${AI_ROOT_DIR}/scripts/restore_frames.py` | Per-frame SR wrapper (repo source: `scripts/server/restore_frames.py`). |
| `AI_RESTORE_VIDEO_SCRIPT` | `${AI_ROOT_DIR}/scripts/restore_video.py` | Video-restoration wrapper (repo source: `scripts/server/restore_video.py`). |
| `AI_RESTORE_MODELS_DIR` | `${AI_ROOT_DIR}/models/restore` | Weight files, one subdir per model. |
| `AI_RESTORE_REPOS_DIR` | `${AI_ROOT_DIR}/repos` | SwinIR/HAT/RVRT/VRT/mmagic clones. |
| `RESTORE_EST_SPF_<MODEL>` | `0.8/3.5/5.0/1.0/3.0/7.0` | Estimated seconds-per-frame (REALESRGAN/SWINIR/HAT/BASICVSRPP/RVRT/VRT) — feeds UI estimates; tune after real runs. |
| `RESTORE_VRAM_MIB_<MODEL>` | `3000/9000/10000/11000/12000/14000` | Per-model VRAM budgets for the GPU scheduler. |
| `RESTORE_REQUIRE_FIREBASE_AUTH` | `false` | Future seam: when on, `/api/video-restore/*` requires a Firebase ID token (`Authorization: Bearer`). |
| `FIREBASE_PROJECT_ID` | _(empty)_ | Firebase project for token verification (with `GOOGLE_APPLICATION_CREDENTIALS`). |
| `TIER_ANON_RESTORE_CLIP_SECONDS` / `TIER_FREE_…` / `TIER_PREMIUM_…` / `TIER_PRO_…` | anonymous `RESTORE_MAX_CLIP_SECONDS` (15); free, Premium, Pro `30` (never below the anonymous value) | MM236. The comparison clip limit per plan, served as `restoreClipSeconds` on `/api/tiers` and as `maxClipSeconds` on the caller's capabilities. The frame cap follows at `RESTORE_MAX_FRAMES / RESTORE_MAX_CLIP_SECONDS` frames a second (30), so a 60 fps source gets half the seconds. Confirmed by Mitch 2026-12-11. |
| `TIER_FREE_RESTORE_LONG_SECONDS` / `TIER_PREMIUM_…` / `TIER_PRO_…` | `0` / `300` / `600` | MM236. The long-video mode's limit per plan (0 = the plan has no long mode; signed-out callers never have it). Served as `restoreLongSeconds`. A long run is one model from `RESTORE_LONG_MODELS`, no frame PNGs, refused 403 `restore_long_not_in_plan` `{upgradePath}` on a plan without it. Confirmed by Mitch 2026-12-11; set Premium and Pro to `0` to hide the mode everywhere. |
| `RESTORE_OPERATOR_LONG_SECONDS` | `0` | MM236. The operator's long-mode limit when it should exceed every public plan's (the operator otherwise gets the largest public limit). |
| `RESTORE_AI_JOB_SECONDS` | `RESTORE_MAX_CLIP_SECONDS` (15) | MM236. A run costs one AI job (`ai_ops`) per started stretch of this many seconds, all or nothing: a start the day's allowance cannot cover is refused 429 `quota_exceeded` with `needed`, and nothing is counted. A failed job gives every unit back. At 15, every clip allowed before MM236 still costs one. |
| `RESTORE_CHUNK_FRAMES` | `RESTORE_MAX_FRAMES` (450) | MM236. Part size. A clip of at most this many frames runs exactly as before; a longer one is cut with a key frame every this many frames, split losslessly into parts, and each model runs part by part (its own GPU slot and `RESTORE_MODEL_TIMEOUT_SECONDS` per part, frames deleted after each part). The parts are joined and the clip's audio added. Frame PNGs are only included for one-part runs. |
| `RESTORE_LONG_MAX_CONCURRENT_JOBS` | `1` | MM236. The long-video lane: long runs take their own permit, never a comparison's, so a long run never stops a comparison from starting. GPU work is shared through the scheduler, at standard priority for long runs whatever the plan. |
| `RESTORE_LONG_MODELS` | `realesrgan,basicvsrpp` | MM236. The models a long run may use (the two fastest per frame). |
| `RESTORE_LONG_MAX_SOURCE_WIDTH` / `_HEIGHT` | `1280` / `720` | MM236. Source resolution cap for long runs (comparisons keep `RESTORE_MAX_SOURCE_*`). |
| `RESTORE_MIN_FREE_DISK_GB` | `40` | MM236. A job that leaves the queue with less free space than this under `OUTPUT_DIR` fails with "The server is short of space right now" and gives its units back. `0` turns the guard off. Confirmed by Mitch 2026-12-11. |

The whole job's deadline is `COMMAND_TIMEOUT` for a one-part run, as before; a longer run adds twice its estimated GPU time (frames × the summed `RESTORE_EST_SPF_*` of its models), so a ten-minute run is not cut off by a deadline sized for fifteen seconds.

> **AI Image Restoration install:** the still-image sibling of video
> restoration. General models (Real-ESRGAN/SwinIR/HAT) reuse the existing
> `AI_RESTORE_*` paths/venvs/scripts — **zero new installs**. Two new venvs are
> only needed for the optional stages: `face-restore` (GFPGAN/CodeFormer) and
> `preclean` (FBCNN/SCUNet/NAFNet), plus their repo clones, weights, and the
> `restore_image_faces.py` / `preclean_image.py` scripts. Operator procedures:
> [`docs/INSTALL_FACE_RESTORATION.md`](docs/INSTALL_FACE_RESTORATION.md) and
> [`docs/INSTALL_PRECLEAN_MODELS.md`](docs/INSTALL_PRECLEAN_MODELS.md). API
> contract: [`docs/IMAGE_RESTORATION.md`](docs/IMAGE_RESTORATION.md).

### 4.7 AI Image Restoration & Upscaling

Shares the Firebase-gated `restoreGroup` (so `RESTORE_REQUIRE_FIREBASE_AUTH`
gates it identically) and reuses `AI_RESTORE_*` (general-model paths, models
dir, repos dir, GPU indices). General models run via the existing
`restore_frames.py` against a one-image frames dir; pre-clean/face scripts run
in their own venvs and address the physical card via `--gpu <AI_CUDA_GPU>`.

| Var | Default | Effect |
| --- | --- | --- |
| `IMAGE_RESTORE_ENABLED` | `true` | Master switch for `/api/image-restore/*` (off → 503 on start, `enabled:false` in capabilities). |
| `IMAGE_RESTORE_CODEFORMER_ENABLED` | `false` | License gate (CodeFormer is S-Lab non-commercial). Off → capabilities reports codeformer `available:false`, reason "currently disabled". |
| `IMAGE_RESTORE_MAX_SOURCE_WIDTH` / `_HEIGHT` | `12000` / `12000` | Source resolution caps. |
| `IMAGE_RESTORE_MAX_OUTPUT_PIXELS` | `67108864` | Output pixel budget (~64MP, past 8K). Re-checked at prepare against the actual crop×scale. |
| `IMAGE_RESTORE_MAX_OUTPUTS` | `12` | Cap on total output units `p + g + f + chain·f·g`. |
| `IMAGE_RESTORE_MAX_CONCURRENT_JOBS` | `1` | Process-wide job semaphore; queued jobs stay `pending` with stage `queued`. |
| `IMAGE_RESTORE_MODEL_TIMEOUT_SECONDS` | `1800` | Per-unit subprocess timeout. |
| `IMAGE_RESTORE_RATE_LIMIT_PER_SESSION_PER_HOUR` / `_PER_IP_PER_HOUR` | `6` / `12` | Dedicated rate bucket for `/api/image-restore/start` (image jobs are far cheaper than video). |
| `AI_FACE_RESTORE_PYTHON` | `${AI_ROOT_DIR}/venvs/face-restore/bin/python` | venv python for GFPGAN/CodeFormer. |
| `AI_FACE_RESTORE_SCRIPT` | `${AI_ROOT_DIR}/scripts/restore_image_faces.py` | Face wrapper (repo source: `scripts/server/restore_image_faces.py`). |
| `AI_PRECLEAN_PYTHON` | `${AI_ROOT_DIR}/venvs/preclean/bin/python` | venv python for FBCNN/SCUNet/NAFNet. |
| `AI_PRECLEAN_SCRIPT` | `${AI_ROOT_DIR}/scripts/preclean_image.py` | Pre-clean wrapper (repo source: `scripts/server/preclean_image.py`). |
| `IMAGE_RESTORE_EST_SPM_<MODEL>` | `3/8/6/2/12/18/6/8` | Estimated seconds-per-megapixel (FBCNN/SCUNET/NAFNET/REALESRGAN/SWINIR/HAT/GFPGAN/CODEFORMER) — feeds UI estimates + stage weights. |
| `IMAGE_RESTORE_VRAM_MIB_<MODEL>` | `3000/4000/4000/—/—/—/5000/6000` | Per-model VRAM budgets for the GPU scheduler (general models reuse `RESTORE_VRAM_MIB_*`). |

Results are **not** uploaded to S3 (the archives are tens–hundreds of MB, not
multi-GB): the tarball stays in the job output dir and is served by the shared
`/api/download/:jobId`; result PNGs stay alongside it for the results/preview
endpoints until the 24h cleanup sweep. See `docs/IMAGE_RESTORATION.md`.

### 4.8 Double Raven partner portal

Private, always-Firebase-gated document API (`GET /api/dr/docs`,
`GET /api/dr/docs/:slug`) serving the `/dr` portal in `media-manipulator-ui`.
Unlike the restore seam, `/api/dr/*` has **no** pass-through mode: it fails
**closed** — nil verifier → `503`, missing/invalid token → `401`, authenticated
but not on the allowlist → `403`. The claims verifier is initialized
unconditionally at startup from `FIREBASE_PROJECT_ID` (independent of
`RESTORE_REQUIRE_FIREBASE_AUTH`) and reuses `GOOGLE_APPLICATION_CREDENTIALS`. The
document store (`dr_documents` + `dr_document_revisions`, seeded by
`init_double_raven_docs`) requires the pgx pool — no `DATABASE_URL` → `503`.

| Var | Default | Effect |
| --- | --- | --- |
| `DR_ALLOWED_EMAILS` | _(empty)_ | Comma-separated, case-insensitive allowlist of the Firebase accounts permitted into `/api/dr/*`. Empty → any verified project user passes (accounts are console-only) **and the server logs a startup warning** — set it. Your authz backstop. |
| `FIREBASE_PROJECT_ID` | _(empty)_ | Also used to init the DR claims verifier; if unset the DR group fails closed with `503`. |
| `GOOGLE_APPLICATION_CREDENTIALS` | _(empty)_ | Firebase Admin service-account JSON path (shared with the restore seam). The one true secret — never commit. |

### 4.9 DR AI Chat Test Lab (OpenRouter)

The `/dr/demos/chat-lab` chat is backed by OpenRouter, called from THIS API
(never from the Next.js layer) so the key stays on the home server. All routes
live under `/api/dr/chatlab/*` behind the same always-on DR auth as §4.8.
Runtime verification: `docs/dr-chatlab-verification.md`.

| Var | Default | Effect |
| --- | --- | --- |
| `OPENROUTER_API_KEY` | _(empty)_ | OpenRouter Bearer key. **Empty → chat-lab send/models endpoints return 503 `{"error": "AI chat is not configured"}`** (fail closed). The other true secret — never commit or log. |
| `OPENROUTER_BASE_URL` | `https://openrouter.ai/api/v1` | API root override, for testing only. |
| `DR_CHATLAB_MODEL_RULES` | `anthropic/,openai/,z-ai/glm-5.2,moonshotai/kimi-k2.6,google/gemini-3.1-pro-preview,google/gemini-3-pro-preview,google/gemini-3.1-flash-lite,google/gemini-3.5-flash,qwen/qwen3.7-plus,google/gemini-3-flash-preview,google/gemini-2.5-flash,google/gemini-2.0-flash-001,qwen/qwen3.6-plus,qwen/qwen3.6-flash,qwen/qwen3.7-max,qwen/qwen3-vl-235b-a22b-instruct` | CSV of allow rules against the live model catalog. A rule ending in `/` is a provider prefix match; anything else is an exact model-id match (Gemini/Qwen are deliberately exact ids — those providers publish dozens of unrelated models). Prefix rules exclude `:free`/`:extended`-style variants; an exact rule naming a variant admits it. Case-insensitive. Gemini `-preview` slugs drift — `docs/dr-chatlab-stats-feedback-verification.md` §2 has the check. |
| `DR_CHATLAB_TITLE_MODEL` | _(empty)_ | Optional cheap model id for auto-titling new chats (e.g. `openai/gpt-5.2-mini`). Empty disables LLM titling — titles fall back to a truncation of the first message. |
| `DR_CHATLAB_MAX_OUTPUT_TOKENS` | `8192` | `max_tokens` sent upstream per completion. |
| `DR_CHATLAB_ATTRIBUTION_URL` | `https://media-manipulator.com` | Sent as OpenRouter's `HTTP-Referer` app-attribution header. |
| `DR_CHATLAB_MEMORY_MODEL` | _(empty)_ | Cheap model id that regenerates each project's living memory (e.g. `openai/gpt-5.2-mini`). **Empty = memory disabled** — projects still work, the Memory card shows `disabled`. Runtime verification: `docs/dr-chatlab-projects-verification.md`. |
| `DR_CHATLAB_MEMORY_MAX_CHARS` | `4096` | Hard cap on the generated project memory (chars). |
| `DR_CHATLAB_TOOL_MAX_ROUNDS` | `5` | Max upstream rounds per send in the `read_asset` tool loop (exceeding → the turn ends with `Tool call limit reached`). |
| `DR_CHATLAB_ASSET_READ_CAP_BYTES` | `49152` | Per-read cap on text/code asset content returned to the model (truncated with a note beyond it). |

Usage & spend analytics (`/api/dr/chatlab/stats/*`, `/api/dr/chatlab/credits`)
and response feedback (`/api/dr/chatlab/messages/:id/feedback`) need no new
env vars — every OpenRouter call (chat/title/memory) is recorded as an
immutable `dr_chat_usage_events` row (NO FKs: the financial record survives
session/project hard-deletes), and the credit balance is a manual ledger
(`dr_chat_credit_ledger`) reconciled against the OpenRouter dashboard with
adjustment entries. Runtime verification:
`docs/dr-chatlab-stats-feedback-verification.md`.

### 4.10 DR Portal desktop app downloads

`GET /api/dr/desktop/download-url?platform=mac-arm64|mac-intel|windows` (same
always-on DR auth as §4.8) returns a **5-minute** presigned GET for the private
desktop installer in the shared bucket, with an `attachment` Content-Disposition
so the browser downloads it under the artifact's own filename. The keys default
to the `0.1.0` electron-builder artifacts and contain **literal spaces** (the SDK
presigner handles encoding) — a version bump is an env change + an S3 upload, no
deploy. Runtime verification: `docs/dr-desktop-downloads-verification.md`.

| Var | Default | Effect |
| --- | --- | --- |
| `DR_DESKTOP_MAC_ARM64_KEY` | `double-raven/desktop/mac/apple/Double Raven Portal-0.1.0-arm64.dmg` | S3 key of the Mac (Apple Silicon) `.dmg`. |
| `DR_DESKTOP_MAC_INTEL_KEY` | `double-raven/desktop/mac/intel/Double Raven Portal-0.1.0.dmg` | S3 key of the Mac (Intel) `.dmg`. |
| `DR_DESKTOP_WINDOWS_KEY` | `double-raven/desktop/windows/Double Raven Portal Setup 0.1.0.exe` | S3 key of the Windows installer `.exe`. |

### 4.11 Tiers, quotas and the operator allowlist

Every number the product promises resolves through `internal/tiers` (fed by
`TIER_*` env vars; `/pricing` renders `GET /api/tiers`). `TIER_QUOTA_ENABLED`
(default `true`) is the single kill switch for the whole tier system.

**Only delivered work counts (2026-10-28).** `RequireQuota` spends a unit
*before* the handler runs (the only place a concurrent over-spend can be
stopped) and leaves a `middleware.QuotaCharge` on the request. The unit is
given back (`Store.DecrementUsage`, floored at zero, same UTC day) in two cases:
the handler answered 4xx/5xx (oversized or over-limit source, unsupported type,
a save failure), which the middleware refunds itself after `c.Next()`; or the
job the request started later fails, which `JobManager` refunds through the
charge `recordJobCreated` attached to the job (`SetJobQuotaCharge`). A refund is
idempotent and the over-limit 429 is never refunded. The `X-MM-Quota-*` headers
on a refused response were written before the refund and overstate usage by
one; the UI discards them on non-2xx and re-reads `/api/account/usage`.

**Restart refunds (MM237).** A job running when the API stops (deploy, `systemctl restart`, crash) gets its units back exactly once: they are held in `mm_quota_holds` (migration `20261211001`) from the moment the job takes its charge, the SIGTERM drain fails each running job with `errorCode: interrupted_by_restart` and refunds it, and the next start's sweep (log line `quota holds: restart sweep jobs_failed=… units_refunded=…`) refunds whatever the drain could not reach and marks those `mm_conversion_jobs` rows failed. A refund deletes the hold in the same statement, so nothing is refunded twice; a completed job's hold is released. `GET /api/job/:id` and its SSE stream answer such a job from Postgres (owner only) with that code instead of 404. Without the migration: boot warning `mm_quota_holds is missing`, old behaviour. Check: `SELECT count(*) FROM mm_quota_holds;` is about the number of jobs running now.

#### Everyday and AI allowances (MM90)

Two **separate** daily counters, both rolling over at UTC midnight. A request
spends exactly one of them: an AI job spends one `ai_ops` and never touches
`ops`; an everyday job spends one `ops` and never touches `ai_ops`. They add
up: Premium's 300 everyday + 100 AI jobs are 400 jobs a day, and using all
100 AI jobs still leaves all 300 everyday jobs (`TestMM90PremiumGets400JobsADay`).

| Var | Default | Effect |
| --- | --- | --- |
| `TIER_ANON_OPS_PER_DAY` | `5` | Everyday jobs per UTC day, signed out. |
| `TIER_FREE_OPS_PER_DAY` | `30` | Same, free accounts. |
| `TIER_PREMIUM_OPS_PER_DAY` | `300` | Same, Premium. |
| `TIER_ANON_AI_OPS_PER_DAY` | `3` (was 1 before MM90) | AI jobs per UTC day, signed out. |
| `TIER_FREE_AI_OPS_PER_DAY` | `10` (was 5) | Same, free accounts. |
| `TIER_PREMIUM_AI_OPS_PER_DAY` | `100` (was 60) | Same, Premium. |
| Pro | see the Pro table below | `TIER_PRO_OPS_PER_DAY` 700, `TIER_PRO_AI_OPS_PER_DAY` 200 (was 120). |

**A set `TIER_*_AI_OPS_PER_DAY` overrides these defaults.** After deploying
MM90, remove any such line from the server env (or set it to 3 / 10 / 100 /
200) before restarting, or the old numbers stay in force.

What spends `ai_ops` (everything that runs a model, `cmd/api/main.go`
`quotaRoutes`): AI image/video restoration, document scan, video/audio
summaries, voices (create, design, speak, preset speak, convert), Darkroom
captions/derive/voiceover, caption translation (`/api/tools/caption-translator`)
and, through `POST /api/upload` and `POST /api/video-upload/complete`, the jobs
whose options ask for AI upscale, face blur (`face_privacy`), text redaction,
object removal, isolate vocals, remove vocals, AI frame interpolation, or a
transcription (`mode:"transcribe"`, Whisper). Everything else spends `ops`,
including, on purpose, AI background removal, Clean Voice and background-noise
removal (`handlers.QuotaMetricForJob`).

The two upload routes are **job-decided**: the multipart upload puts the file
before `options`, so the middleware cannot see the job without reading the
whole upload. `middleware.DeferQuota` installs a spender instead, and the
handler calls `middleware.SpendDeferredQuota(c, handlers.QuotaMetricForJob(options))`
once, right after parsing the options and the output-height check and before
saving anything. Same 429 body (`metric` names the counter that ran out), same
headers plus `X-MM-Quota-Metric` (which counter the `X-MM-Quota-*` headers
describe; exposed via CORS), same 4xx/5xx refund and job-failure refund
(MM73) for both metrics.

The **operator** tier is the site's own people. It is not a plan: it does not
appear in `/api/tiers`, cannot be stored on `mm_users` (the CHECK forbids it),
and `cmd/grant-tier` cannot grant it. It is re-derived on **every request** from
the Firebase ID token the Admin SDK verified, and only when that token carries
`email_verified=true` for an address on the list — so no header, query string,
client flag or database row can produce it, and a stranger who registers one
of the listed addresses with a password (unverified) gets the free tier.

An operator gets Pro's capabilities (the top public rung, MM39; Pro equals
Premium on every cap except the daily allowances) with every allowance removed: `ops`,
`ai_ops` and `export` are uncounted (nothing is written to `mm_usage_counters`),
the saved-project cap is unlimited, the per-route hourly abuse buckets
(`RATE_LIMIT_*_PER_HOUR`, `*_RATE_LIMIT_PER_*_PER_HOUR`) are skipped, and the
upload-size / source-duration caps are the deployment ceilings
(`MAX_FILE_SIZE_BYTES`, `MAX_VIDEO_DURATION_SECONDS`). The **global per-IP RPS
guard still applies** — it is DoS protection, not an allowance.

| Var | Default | Effect |
| --- | --- | --- |
| `OPERATOR_EMAILS` | _(empty)_ | Comma-separated, case-insensitive allowlist of Firebase accounts that resolve to the `operator` tier. Empty → the tier does not exist. The server logs `operator tier enabled` with the count (never the addresses) at startup. |

Sign-in note: Google sign-in always yields a verified email. An email/password
account must complete Firebase email verification before the allowlist honours
it — until then it is an ordinary free account. **This is the usual reason "I
set the variable and nothing changed"**: the account page shows an "Operator
access is waiting on email verification" notice with a *Send verification
email* button when the signed-in address is listed but unverified; after
clicking the link, *I've verified* (or a sign-out/in) picks up the new claim.

`/api/account/me` and `/usage` return `emailVerified` (the token's own claim)
and `operatorEligibility` (`none` | `unverified` | `granted`) so the state is
visible from a browser's network tab too.

To check every listed address server-side without touching the UI:

```bash
go run ./cmd/operator-check            # reads OPERATOR_EMAILS from .env
go run ./cmd/operator-check -emails a@b.c,d@e.f
```

It prints, per address, whether a Firebase account exists, which providers it
uses and whether it is verified. It needs a service account with the
**Firebase Authentication Admin** role (`GOOGLE_APPLICATION_CREDENTIALS`); a
key scoped only to token verification answers `INSUFFICIENT_PERMISSION`.

Migration `20261023001_add_operator_owner_tier` widens the
`mm_conversion_jobs.owner_tier` CHECK so an operator's jobs are recorded like
anyone else's (history + retention); apply it with the usual
`go run ./internal/migrations up` before setting the variable.

#### Pro tier (MM39)

`pro` is the fourth public tier (`anonymous < free < premium < pro`, ADR-0011),
listed by `GET /api/tiers` and storable on `mm_users` once migration
`20261025001_add_pro_tier` is applied. It raises the daily allowances; every other
cap defaults to the **resolved Premium value**, so retuning only `TIER_PREMIUM_*`
can never make Pro smaller than Premium (`TestLimitsAreMonotonic` walks all four
tiers). Priority GPU and no ads, like Premium. The operator row is derived from Pro.

| Var | Default | Effect |
| --- | --- | --- |
| `TIER_PRO_OPS_PER_DAY` | `700` | Operations per UTC day. |
| `TIER_PRO_AI_OPS_PER_DAY` | `200` (was 120 before MM90) | AI jobs per UTC day, a separate counter from `TIER_PRO_OPS_PER_DAY`. |
| `TIER_PRO_EXPORTS_PER_DAY` | `TIER_PRO_OPS_PER_DAY` (700) | Studio exports per UTC day. |
| `TIER_PRO_MAX_FILE_BYTES` | Premium's (5 GiB) | Per-upload cap. |
| `TIER_PRO_MAX_VIDEO_SECONDS` | Premium's (7200) | Source duration cap. |
| `TIER_PRO_MAX_OUTPUT_HEIGHT` | Premium's (2160) | Rendered height cap. |
| `TIER_PRO_MAX_LADDER_HEIGHT` | Premium's (2160) | Tallest transcode rung. |
| `TIER_PRO_STUDIO_PROJECTS` | Premium's (-1 = unlimited) | Saved Studio projects. |
| `TIER_PRO_RETENTION_HOURS` | Premium's (720) | Result retention ceiling. |
| `TIER_PRO_STUDIO_VERSION_AUTO_KEEP` | Premium's (20) | Auto version checkpoints kept. |

Grant it by hand with `go run ./cmd/grant-tier -uid <firebase-uid> -tier pro`
(`free | premium | pro`; `operator` is still refused). Since MA01, an account that has never signed
in (e.g. a test user added in the Firebase console) is created first from its Firebase record
(same upsert as `/api/account/sync`, no welcome email; needs the API's Firebase Admin env);
`-no-create` restores the old "must already exist" behaviour. The `mm_tier_grants` row
names the tier.

**Migration (server only, before deploying MM39):** `20261025001_add_pro_tier`
widens `mm_users_tier_check` to `('free','premium','pro')` and
`mm_conversion_jobs_owner_tier_check` to include `'pro'` in one transaction
(without the second, `UpsertJob` would silently drop every Pro user's job from
history). Down maps `pro` rows to `premium` first. Apply with
`go run ./internal/migrations up` **before** the new binary starts; it is
additive and safe on the running old binary.

#### Tier promises enforced (MM18)

What `/pricing` sells is what the server delivers:

- **Export has its own daily allowance.** `export` (a Content Studio render) is a
  **separate counter** from `ops`; an export does not consume ops and ops do not
  consume exports. Each tier's allowance is tunable and defaults to that tier's
  `*_OPS_PER_DAY`, so default behaviour is unchanged. `GET /api/tiers` exposes it
  as `exportsPerDay`. Operator stays uncounted.

| Var | Default | Effect |
| --- | --- | --- |
| `TIER_ANON_EXPORTS_PER_DAY` | `TIER_ANON_OPS_PER_DAY` (5) | Studio exports per UTC day, anonymous. |
| `TIER_FREE_EXPORTS_PER_DAY` | `TIER_FREE_OPS_PER_DAY` (30) | Same, free accounts. |
| `TIER_PREMIUM_EXPORTS_PER_DAY` | `TIER_PREMIUM_OPS_PER_DAY` (300) | Same, Premium. |
| `TIER_PRO_EXPORTS_PER_DAY` | `TIER_PRO_OPS_PER_DAY` (700) | Same, Pro (MM39). |
| `GPU_SCHED_AGING_MINUTES` | `10` | A GPU-queue waiter older than this is promoted ahead of every un-aged waiter, so Premium cannot starve free jobs. `0` disables aging (strict precedence). |

- **Output height.** A request whose rendered height exceeds the tier's
  `MaxOutputHeight` (`TIER_ANON_MAX_OUTPUT_HEIGHT` 1080 / `TIER_FREE_MAX_OUTPUT_HEIGHT` 1440 / `TIER_PREMIUM_MAX_OUTPUT_HEIGHT` 2160; operator uncapped
  to the 4320 deployment ceiling) is refused with HTTP 403:
  `{"error":"output_height_limited","message":...,"limit":<px>,"requested":<px>,"upgradePath":"signup"|"premium"}`
  (`upgradePath` is omitted for Premium and Pro: Pro does not raise the height,
  so there is nothing higher to buy).
  Enforced on Studio export (read from the **persisted** project height, checked
  before the export allowance is spent, so a refused export costs nothing) and on
  conversion requests that carry an explicit `height` (`POST /api/upload`,
  `POST /api/video-upload/complete`). Project create/save still clamp to 4320 and
  never refuse: a free user may author a 4K project and is told at export.
- **Batch is removed.** There is no batch feature; `batchEnabled` is gone from
  `/api/tiers`.
- **GPU aging.** Premium still goes first, but a waiter that has waited
  `GPU_SCHED_AGING_MINUTES` is promoted above Premium (oldest aged waiter first).
  Aging is per waiter and logged once (`gpu-scheduler: waiter ... aged`).

#### Motion export allowance and caps (MM43)

Motion (code name `vector`) exports are counted against their **own** daily
allowance, metric `vector_export` in `mm_usage_counters` (never `ops`, never the
Studio `export`), by `POST /api/vector/exports` and `POST /api/vector/vectorize`
(section 7.12). `/api/tiers` exposes `vectorExportsPerDay`, `vectorFormats`
(array), `vectorProjects`, `vectorMaxDurationMs` and
`vectorVideo{maxHeight,maxFps,maxSeconds}` for every tier. Formats are a
cumulative ladder: each tier also gets every format of the tier below, so an
override can widen a tier but never invert the ladder. Countable formats:
`svg_animated, lottie, react_tsx, js_ts, flutter, gif, png_sequence, mp4, webm,
import_lottie, import_svg_vectorize` (`svg_static` is free and never counted).
**Pro has its own Motion row (MM49)**: 150 exports/day, Premium's formats plus
`png_sequence,mp4,webm`, unlimited projects, raster video 2160p / 60 fps / 60 s.
Pro's formats are unioned with Premium's, so `TIER_PRO_VECTOR_FORMATS` only needs
to name what Pro adds. Operator: every format, uncounted, unlimited projects,
raster caps at the deployment ceilings (4320 px, 240 fps, `MAX_VIDEO_DURATION_SECONDS`).

| Var | Default | Effect |
| --- | --- | --- |
| `TIER_ANON_VECTOR_EXPORTS_PER_DAY` | `2` | Motion exports + import conversions per UTC day, anonymous (session id, else hashed IP). |
| `TIER_FREE_VECTOR_EXPORTS_PER_DAY` | `5` | Same, free accounts. |
| `TIER_PREMIUM_VECTOR_EXPORTS_PER_DAY` | `30` | Same, Premium. |
| `TIER_PRO_VECTOR_EXPORTS_PER_DAY` | `150` | Same, Pro (MM49). |
| `TIER_ANON_VECTOR_FORMATS` | `svg_animated` | Comma list of countable formats. |
| `TIER_FREE_VECTOR_FORMATS` | `svg_animated,lottie,import_lottie,import_svg_vectorize` | Same (plus anonymous's). |
| `TIER_PREMIUM_VECTOR_FORMATS` | free's + `react_tsx,js_ts,flutter,gif` | Same (plus free's). |
| `TIER_PRO_VECTOR_FORMATS` | `png_sequence,mp4,webm` (+ Premium's) | Same (plus Premium's), MM49. |
| `TIER_ANON_VECTOR_PROJECTS` | `1` | Saved-project cap; anonymous means "one browser-only project" (the server never stores anonymous Motion projects). `-1` = unlimited. |
| `TIER_FREE_VECTOR_PROJECTS` | `3` | Saved Motion projects, free. |
| `TIER_PREMIUM_VECTOR_PROJECTS` | `25` | Saved Motion projects, Premium. |
| `TIER_PRO_VECTOR_PROJECTS` | `-1` (unlimited) | Saved Motion projects, Pro (MM49). |
| `TIER_ANON_VECTOR_MAX_DURATION_MS` | `10000` | Animation duration cap for every counted export; `0` = none. |
| `TIER_FREE_VECTOR_MAX_DURATION_MS` | `0` | Same, free. |
| `TIER_PREMIUM_VECTOR_MAX_DURATION_MS` | `0` | Same, Premium. |
| `TIER_PRO_VECTOR_MAX_DURATION_MS` | Premium's (`0`) | Same, Pro (MM49). |
| `TIER_ANON_VECTOR_VIDEO_MAX_HEIGHT` / `_MAX_FPS` / `_MAX_SECONDS` | `0` / `0` / `0` | Raster export caps (GIF, PNG sequence, MP4, WebM); `0` = no cap on that axis. Anonymous has no raster format. |
| `TIER_FREE_VECTOR_VIDEO_MAX_HEIGHT` / `_MAX_FPS` / `_MAX_SECONDS` | `0` / `0` / `0` | Same, free (no raster format). |
| `TIER_PREMIUM_VECTOR_VIDEO_MAX_HEIGHT` / `_MAX_FPS` / `_MAX_SECONDS` | `720` / `0` / `15` | "GIF 720p / 15 s" (no fps cap unless set). |
| `TIER_PRO_VECTOR_VIDEO_MAX_HEIGHT` / `_MAX_FPS` / `_MAX_SECONDS` | `2160` / `60` / `60` | Pro raster caps (MM49): every raster format, incl. MP4/WebM/PNG sequence. A 61 s, 2161 px or 61 fps request answers 422 `vector_cap_exceeded`. |
| `VECTOR_MAX_DOC_BYTES` | `4194304` (4 MiB) | Largest saved Motion document; the sanitizer refuses anything bigger (422). |

#### Darkroom export formats (MM118)

A Darkroom export is container × video codec × audio codec from the output table
(`internal/services/studio_outputs.go`; `GET /api/studio/export-options` serves it with
the live plan per token and the caller's own set). The plan gate is tokens: a request
whose container, video codec or audio codec is not in the caller's `StudioFormats`, or
that needs the Advanced picker (a combination no preset names, a non-default audio
bitrate, mono) without `StudioAdvanced`, is **403 `format_not_in_plan`**
`{error, message, limitKey: "studio_format", required, option, upgradePath}`, refused
before the export allowance is charged (the same pre-quota gate as the height rule) and
re-checked on render-again. Tokens: `mp4, mov, mkv, mp3, wav, h264, hevc, aac, pcm_s16le`.
Cumulative like Motion's formats: each tier also gets every token of the tier below, and
Advanced once on stays on up the ladder, so the defaults list only what a tier adds.
Operator: every token and Advanced. Every export still costs one `exportsPerDay` unit.

| Var | Default | Effect |
| --- | --- | --- |
| `TIER_ANON_STUDIO_FORMATS` | `mp4,h264,aac,mp3,wav,pcm_s16le` | Output tokens anonymous can export (MP4 H.264, MP3, WAV). Anonymous has no H.265 since MM118. |
| `TIER_FREE_STUDIO_FORMATS` | `hevc` (+ anonymous's) | Free adds H.265 MP4. |
| `TIER_PREMIUM_STUDIO_FORMATS` | `mov,mkv,webm,opus,vp9,vorbis,subs_embedded` (+ free's) | Premium adds MOV and MKV (MM118), WebM, `.opus`/Opus, VP9, Vorbis and the embedded captions track (MM119). |
| `TIER_PRO_STUDIO_FORMATS` | `av1,prores,flac,pcm_s24le` (+ Premium's) | Pro adds AV1, ProRes 422 MOV, FLAC and 24-bit WAV (MM120). |
| `TIER_ANON_STUDIO_ADVANCED` / `TIER_FREE_STUDIO_ADVANCED` | `false` / `false` | The Advanced picker (combinations, audio bitrate 128/192/256/320, mono). |
| `TIER_PREMIUM_STUDIO_ADVANCED` / `TIER_PRO_STUDIO_ADVANCED` | `true` / `true` | Same, Premium and Pro. |

Migration `20261105002_studio_export_outputs` must run **before** the MM118 binary serves:
it adds `container, video_codec, audio_codec, audio_bitrate, audio_channels` to
`studio_exports` (backfilled from `format`) and widens the `format` CHECK to the derived
labels (`h264, hevc, mp3, wav` and `<container>_<video>_<audio>`). Rows a pre-MM118
binary writes after it (no container) read back with the parts their `format` means.
Verify a MOV/MKV export on the host with `ffprobe -v error -show_entries
format=format_name:stream=codec_name,codec_tag_string outputs/<jobId>/converted.mov`
(HEVC in MOV/MP4 must show `hvc1`; MKV carries no tag and no faststart).

**MM119 (WebM, Opus, embedded captions, CPU encode gate).** Migration
`20261106001_studio_export_webm_opus` must run **before** the MM119 binary serves: it widens
the `studio_exports` CHECKs (container `webm`/`opus`, video `vp9`, audio `opus`/`vorbis`,
bitrates 64/96/160, the 14 new derived labels, captions mode `embedded`). Without it the
history row of a WebM/Opus/embedded export fails to insert (logged; the render still runs).

| Var | Default | Effect |
| --- | --- | --- |
| `STUDIO_CPU_ENCODE_CONCURRENCY` | `2` | Server-wide number of CPU-bound Darkroom export encodes (libvpx-vp9) running at once; more wait as **Queued** (job `currentStage: "queued"`, wait in `queueWaitMs` and `studio_render_completed.cpuQueueMs`). NVENC and audio exports never wait. Each VP9 encode uses `-threads 16`; on the 32-thread host two concurrent 1080p encodes each kept ~86 % of a lone encode's speed (design §9). Raise it only with spare cores; lower it to 1 if the API host gets sluggish during WebM exports. |

Verify on the host: `ffprobe -v error -show_entries stream=codec_type,codec_name,sample_rate:stream_tags=language,title outputs/<jobId>/converted.webm`
(WebM: `vp9`, `opus` 48000, and with embedded captions a `webvtt` stream tagged with the
language and `title=Captions`; MKV shows `subrip`, MP4/MOV `mov_text`; `.opus` is one `opus`
stream at 48000). Admin `/darkroom` → CPU encode queue shows the wait p50/p95.

**MM120 (Pro formats: AV1, ProRes 422, FLAC, 24-bit WAV).** Migration
`20261106120_studio_export_pro_formats` must run **before** the MM120 binary serves (container
`flac`, video `av1`/`prores`, audio `flac`/`pcm_s24le`, 23 new derived labels). Without it the
history row of a Pro-format export fails to insert (logged; the render still runs).

- **AV1** uses `av1_nvenc` when a real 256x256 probe encode on `CONTENT_STUDIO_GPU_INDEX`
  succeeds (RTX 5080: ~300 fps at 1080p), else `libsvtav1` behind the CPU encode gate, else the
  export **fails** with "AV1 export is unsupported on this server" (`ErrStudioAV1Unavailable`,
  never a silently different codec). If it fires: `ffmpeg -encoders | grep -E "av1_nvenc|libsvtav1"`,
  then `CUDA_VISIBLE_DEVICES=<idx> ffmpeg -f lavfi -i color=s=256x256:d=0.1 -c:v av1_nvenc -f null -`.
  The probe result is cached per process: restart the API after fixing the driver.
- **ProRes** (`prores_ks`, CPU) takes a CPU encode slot too (2160p ran at 14.5 fps on the host).
  Files are large (~1.2 GB per minute at 1080p30, ~4.6 GB at 2160p30); an export whose
  estimate exceeds the plan's `maxFileBytes` (Pro 5 GiB = ~4.5 min at 1080p30) or the output
  disk's free space minus 2 GiB is refused with 413 `too_large` before any job starts.
- Verify on the host: `ffprobe -v error -show_entries stream=codec_name,codec_tag_string,profile,pix_fmt,sample_rate,bits_per_raw_sample outputs/<jobId>/converted.mov`
  (ProRes: `prores` `apcn` `Standard` `yuv422p10le` + `pcm_s24le` `in24` 48000/24; AV1 MP4:
  `av1` `av01`; `.flac`: `flac` 48000/24).

#### Video summary frame budgets and deep synthesis (MM74)

`/api/tiers` exposes `summaryMaxFrames` (frames sampled for one summary) and
`summaryDeep` (may ask for `depth: deep`) on every tier. Anonymous `0` means the
feature needs sign-in: `POST /api/summarize/start` answers 403
`{"error":"signin_required"}` from a pre-quota gate, so nothing is charged. One
summary spends one `ai_ops`. Duration follows `TIER_*_MAX_VIDEO_SECONDS`.
`summaryDeep` is Pro only (operator inherits Pro) and only matters when
`OLLAMA_SUMMARY_DEEP_MODEL` + `_URL` are set; otherwise `deep` silently runs as
`standard`.

| Var | Default | Effect |
| --- | --- | --- |
| `TIER_ANON_SUMMARY_MAX_FRAMES` | `0` | Frame budget, anonymous; `0` = sign-in required. |
| `TIER_FREE_SUMMARY_MAX_FRAMES` | `24` | Frame budget, free. |
| `TIER_PREMIUM_SUMMARY_MAX_FRAMES` | `48` | Frame budget, Premium. |
| `TIER_PRO_SUMMARY_MAX_FRAMES` | `96` | Frame budget, Pro (and operator). |
| `SUMMARY_RATE_LIMIT_PER_SESSION_PER_HOUR` | `6` | Route bucket `summarize_start` (tool `video_summary`), per session. Operator exempt. |
| `SUMMARY_RATE_LIMIT_PER_IP_PER_HOUR` | `12` | Same bucket, per IP. |

#### Billing add-on (Stripe, MM17) - ships dark

Billing is **off** until `BILLING_ENABLED=true` AND all four values below are set
(`Config.BillingConfigured()`); until then every `/api/billing/*` route answers 503
`billing_unavailable` (except `GET /billing/status`, which reports
`purchasable:false`) and `/api/tiers` reports `premiumPurchasable:false`.

`GET /billing/status` also returns `periodsPaid` (MM33 yearly nudge): the count of
processed `invoice.paid` rows in `mm_billing_events` for the user's current
subscription, monthly plans only (omitted for yearly / no subscription / billing
off). No Stripe call. Migration `20261024006_billing_events_attribution` (server
only, not yet run) adds `user_id` + `subscription_id` to `mm_billing_events`; the
processor stamps them on `invoice.paid`, so the count starts at deploy and
history before it is not counted.

| Variable | Default | Meaning |
| --- | --- | --- |
| `BILLING_ENABLED` | `false` | Master switch. |
| `STRIPE_SECRET_KEY` | - | Secret API key (`sk_test_...` / `sk_live_...`). Secret; never logged. |
| `STRIPE_WEBHOOK_SECRET` | - | Signing secret of the webhook endpoint (`whsec_...`). Secret. |
| `STRIPE_PRICE_PREMIUM_MONTHLY` | - | Stripe Price id for the monthly plan. The client never sends a price id. |
| `STRIPE_PRICE_PREMIUM_YEARLY` | - | Stripe Price id for the yearly plan. |
| `STRIPE_PRICE_PREMIUM_MONTHLY_RETAIN7` | - | Optional. Monthly $7.00 retention price id (lookup key `premium_monthly_retain7`). Unset = the $7 offer is never shown. |
| `STRIPE_PRICE_PREMIUM_MONTHLY_RETAIN6` | - | Optional. Monthly $6.00 retention price id (lookup key `premium_monthly_retain6`). Unset = the $6 offer is never shown. |
| `STRIPE_API_VERSION` | SDK constant | Optional override of the `Stripe-Version` header. Leave unset. |
| `STRIPE_AUTOMATIC_TAX` | `false` | Off by decision (2026-10-24): no tax is added at Checkout; customers pay the listed $8 / $80. `true` adds Stripe Tax (`automatic_tax.enabled`, `billing_address_collection=auto`) and only works after Stripe Tax is activated with tax registrations. |
| `BILLING_GRACE_DAYS` | `7` | How long Premium survives `past_due` / `invoice.payment_failed`. |
| `BILLING_PUBLIC_BASE_URL` | `https://media-manipulator.com` | Prefix for Checkout success/cancel and Portal return URLs. |
| `BILLING_PRICE_MONTHLY_USD` / `BILLING_PRICE_YEARLY_USD` | `8` / `80` | Display-only numbers for `/api/tiers`; the charge is whatever the Stripe Price says. |
| `STRIPE_PRICE_PRO_MONTHLY` | - | MM39. Optional. Stripe Price id of Pro monthly ($15, lookup key `pro_monthly`). Pro is sold only when both Pro ids are set (`proPurchasable`); Premium does not need them. |
| `STRIPE_PRICE_PRO_YEARLY` | - | MM39. Optional. Stripe Price id of Pro yearly ($150, lookup key `pro_yearly`). |
| `BILLING_PRICE_PRO_MONTHLY_USD` / `BILLING_PRICE_PRO_YEARLY_USD` | `15` / `150` | MM39. Display-only Pro numbers for `/api/tiers`. |
| `BILLING_EUR_COUNTRIES` | EU-27 + `IS LI NO CH GB AD MC SM VA ME XK AX GF GP MQ YT RE BL MF PM` (47) | MM69. ISO 3166-1 alpha-2 codes (comma or space separated, any case) whose visitors get `defaultCurrency: "eur"` from `/api/tiers`; everyone else (and an unknown country) gets `usd`. Display default only: Checkout charges the currency the page sent. Since MM69 every `BILLING_PRICE_*_USD` value is a currency-neutral **numeral**, served as both `prices.usd` and `prices.eur`. |

* Cancellation state and retention offer (`docs/design/BILLING_RETENTION_OFFER.md`). The Customer Portal
  cancels at period end, so `status` stays `active` with `cancel_at_period_end` and/or `cancel_at`; the API
  treats either as cancelled (mirror column `cancel_at_period_end`, tier stays Premium until
  `current_period_end`, `customer.subscription.deleted` then downgrades to Free). `GET /billing/status` adds
  `endsAt`, `priceMonthlyUSD` and `offer`; for a cancelled-but-active plan it makes ONE Stripe
  Subscription retrieve (plus no other Stripe call). `POST /billing/retain {offer}` makes one
  Subscription update (`cancel_at_period_end=false`, `cancel_at` unset, item price swap,
  `proration_behavior=none`, `billing_cycle_anchor=unchanged`, idempotency key `retain-<subId>-<offer>`).
  The **restricted Stripe key now needs "Subscriptions: Write"** (it had Read). Create the two monthly
  prices on the existing Premium product and keep them OUT of the Customer Portal's switchable plans. No
  migration. Analytics: `server_subscription_retained`.
* **Pro plan (MM39, `docs/design/PRO_TIER.md`).** The webhook's tier now follows the
  subscription item's **Price id**: the four Premium ids (`STRIPE_PRICE_PREMIUM_MONTHLY`,
  `_YEARLY`, `_MONTHLY_RETAIN7`, `_MONTHLY_RETAIN6`) grant `premium`, the two Pro ids grant
  `pro`. An **unknown price id grants `premium`, never `pro`**, logs
  `billing: subscription price id is not configured; granting premium` (with the
  subscription and price id) and counts `mm_billing_unknown_price_total`; a non-zero
  counter means a price env var is wrong or a Dashboard price is being sold that the API
  does not know. Status rules (grace, revoke) are unchanged.
  - `POST /billing/checkout {interval, plan?}`: `plan` is `premium` (default) or `pro`;
    the price id is still only from config.
  - `POST /billing/change-plan {target}`: Premium->Pro is one Subscription update
    (same-interval Pro price, `proration_behavior=create_prorations`,
    `billing_cycle_anchor=unchanged`, idempotency key `plan-<subId>-<priceId>`): the
    customer pays the difference now and keeps the renewal date. Pro->Premium creates a
    **Subscription Schedule** (`from_subscription`, then two phases: Pro until
    `current_period_end`, Premium after, `end_behavior=release`, metadata
    `mm_plan_change=1`): no refund, Pro until the period ends. `DELETE /billing/change-plan`
    releases that schedule ("Keep Pro").
  - `GET /billing/status` reads the schedule in the same Subscription retrieve
    (`expand[]=schedule`), so no extra Stripe call.
  - The retention offer stays Premium-only: `POST /billing/retain` answers 409
    `offer_not_available` for a Pro subscription.
  - **Restricted key: add "Subscription Schedules: Write"** (Subscriptions: Write is
    already needed by the retention offer). No new webhook events: the schedule's switch
    arrives as `customer.subscription.updated`.
  - Customer Portal: allow switching among all four paid Prices (MM38).
  - Analytics: `server_plan_changed {from, to, source: change_plan|webhook|portal}`
    plus (MM41) the new price's `interval`, `amount_cents`, `currency` and `plan` (= `to`);
    every `server_subscription_*` event carries `plan`. Catalog entries: analytics MM41.
    **Deploy order: analytics MM41 first, then this API, then the UI.** Events sent
    before the analytics catalog lands are stored `is_unknown=true` and skipped by
    every rollup; the analytics repo's `docs/RUNTIME_VERIFICATION.md` §20 counts
    them and has the one-off reclassification. Admin `/revenue` splits MRR, active
    subscriptions and checkouts by plan from these events (a lower bound; this
    database is the source of truth). Go-live checklist and queries:
    `docs/tickets/MM41-pro-analytics-admin-go-live.md` (workspace).
  - Live-test queries (owner card; replace `$1` with the user id):
    `SELECT tier, tier_source, tier_expires_at, stripe_subscription_id, subscription_status
    FROM mm_users WHERE id = $1;` ·
    `SELECT tier, granted_by, reason, created_at FROM mm_tier_grants WHERE user_id = $1
    ORDER BY created_at DESC LIMIT 5;` ·
    `curl -s localhost:59997/metrics | grep mm_billing_unknown_price_total` (must stay 0
    after the live price ids are set).
  - Inspect a user: `SELECT tier, tier_source, tier_expires_at FROM mm_users WHERE id = $1;`
    and `SELECT tier, granted_by, reason, created_at FROM mm_tier_grants WHERE user_id = $1
    ORDER BY created_at DESC LIMIT 5;` (webhook rows have `granted_by='stripe'`).
* **Currency: USD or EUR at the same numerals (MM69, `docs/design/PRO_TIER.md` §7).**
  Every Price (Premium monthly/yearly, Pro monthly/yearly, RETAIN7, RETAIN6) is a
  multi-currency Price: USD default plus `currency_options.eur` with the same unit amount
  (Mitch 2026-10-26: new price ids, set in the `STRIPE_PRICE_*` env vars).
  - **Checkout always sends `currency`** (`usd` or `eur`). Stripe's rule: when a Price has
    `currency_options` and the session sets no `currency`, Checkout picks the currency
    **from the buyer's IP address**. Before MM69 the API set none, so between adding the
    EUR option and deploying MM69, European buyers were shown and charged euros by
    Stripe regardless of what `/pricing` displayed (same numerals, so the same number).
    With MM69 the session currency is the one the page sent (`POST /billing/checkout
    {currency}`); a body without one (a pre-MM69 UI) is charged `usd`.
  - **Lock.** Stripe fixes a Customer's currency once it has been invoiced and refuses a
    session in another one. Checkout reads the Customer's `currency` (one extra
    `customers.retrieve` for returning customers; falls back to `mm_users.billing_currency`
    if that read fails) and answers **409 `currency_locked {currency}`** instead of a
    Stripe error. The restricted key needs **Customers: Read** (it already has Customers:
    Write, which includes it).
  - **Mirror.** The webhook writes `mm_users.billing_currency` from the Subscription's
    `currency` (the item price's `currency` is only the Price default, `usd`).
    `GET /billing/status` backfills it for older subscriptions (once per user).
  - **Plan changes and retention keep the currency.** `change-plan` (upgrade) and
    `retain` swap only the price id; Stripe keeps the subscription's currency. The
    Pro->Premium **Subscription Schedule pins both phases' `currency`** to the
    subscription's: rewriting the phases replaces what `from_subscription` copied, and a
    phase without a currency would price the Premium phase in the Price default (USD).
  - `GET /api/tiers` adds `defaultCurrency` (MaxMind country via `geo.ExtractIP`, then
    Cloudflare's `CF-IPCountry`, else `usd`; never the server's own location) and
    `prices: {usd, eur}`; it is now `Cache-Control: private, max-age=300` (per-caller).
  - Account settings gain `currency` (`usd|eur`, null = never chosen).
  - **Migration (server only, before deploying MM69):**
    `20261026001_add_billing_currency` (nullable `mm_user_settings.currency`,
    `mm_users.billing_currency`, both CHECKed to `usd|eur`). The MM69 binary's user
    SELECT names `billing_currency`: deploy it against an unmigrated DB and every account
    read fails.
  - Sandbox check: open Checkout from an account whose email is
    `test+location_FR@example.com` with the page on USD; the session must say USD (it
    would say EUR without the explicit `currency`). Inspect: `SELECT billing_currency FROM
    mm_users WHERE id = $1;` and `SELECT currency FROM mm_user_settings WHERE user_id = $1;`.
* Stripe Tax is not used (Mitch, 2026-10-24: individual seller, no tax registrations). Leave `STRIPE_AUTOMATIC_TAX` unset. If that ever changes: activate Stripe Tax with registrations in the Dashboard, set both Prices to tax behaviour `exclusive`, then set `STRIPE_AUTOMATIC_TAX=true`.
* Pinned Stripe API version (stripe-go v87.0.0): `2026-09-30.endive`. Create the
  webhook endpoint at that version. The API still verifies events from another
  release train (see `internal/billing/stripe_client.go`), because it re-fetches the
  Subscription instead of trusting the event body.
* Webhook: `POST /api/billing/webhook` (no Firebase auth; signature only, 5 minute
  tolerance, 1 MiB cap). Events: `checkout.session.completed`,
  `customer.subscription.created|updated|deleted`, `invoice.paid`,
  `invoice.payment_failed`. Local test: `stripe listen --forward-to localhost:59997/api/billing/webhook`.
* Migration `20261023003_add_billing` adds the Stripe columns to `mm_users` and the
  `mm_billing_events` idempotency table; apply with `go run ./internal/migrations up` BEFORE
  enabling billing. Subscription tier changes are audited in `mm_tier_grants` with
  `granted_by='stripe'`.
* Go-live (live keys, endpoint, Portal config, taxes) is **section 4.13**, written in MM21.

### 4.12 Product-analytics emission (media_manipulator_analytics)

The API emits a small set of **server-truth** product-analytics events to the
analytics service on port 59998 (`internal/analyticsemit`). This is a second,
deliberately lossy consumer that sits alongside — never replaces — the `mm_*`
operational telemetry: `mm_*` is the durable, audit-grade, billing-grade record;
this feed exists because a browser cannot reliably report an outcome it was not
present for (a tab closed mid-transcode takes its `job_completed` with it).

**Disabled by default.** With `ANALYTICS_SERVER_KEY` unset, every emission in the
process is a no-op and the API behaves exactly as it did before the feed existed.

| Var | Default | Effect |
| --- | --- | --- |
| `ANALYTICS_INGEST_URL` | `http://127.0.0.1:59998` | Analytics service base URL. Localhost by default: both services run on this box, and routing through nginx + Cloudflare to reach 127.0.0.1 would add latency and two more failure modes. |
| `ANALYTICS_SERVER_KEY` | *(empty — disabled)* | **Secret.** Must match an entry in the analytics service's `SERVER_KEYS`. Authorizes `source='server'` events, which that service trusts more than browser events. Unlike the browser write key, this is not public. |
| `ANALYTICS_EMIT_BUFFER` | `512` | In-memory queue depth. When full, events are dropped and counted — `Emit` never blocks a request. |
| `ANALYTICS_EMIT_FLUSH_MS` | `2000` | Batching interval. Batches are also sent at 100 events, which is the analytics service's `MAX_BATCH_EVENTS`. |
| `ANALYTICS_EMIT_TIMEOUT_SECONDS` | `5` | Per-POST timeout. |

**What is emitted, and from where**

| Event | Call site |
| --- | --- |
| `server_job_created` | `services.JobManager.RecordJobCreated` (the handlers' `recordJobCreated` path) |
| `server_job_completed` / `server_job_failed` | `services.JobManager.recordTransition`, on the first terminal transition |
| `server_download_served` | `ConversionHandler.DownloadFile`, after the file is written. MM80: a Range request that does not start at byte 0 (a resume) is not counted; a signed-link download takes visitor/session/tier from the token and adds `via: "signed_link"` |
| `server_quota_rejected` | `middleware.RequireQuota`, the 429 branch |
| `server_rate_limited` | `limits.Limiter.recordEvent`, blocked decisions only |
| `server_signup_completed` | `AccountHandler.Sync`, when the upsert created the row |

**How to enable**

1. On the analytics service, add a secret to `SERVER_KEYS` (convention: an `mms_`
   prefix, to distinguish it at a glance from the public `mmk_web_` browser key).
2. Put the same value in this API's `.env` as `ANALYTICS_SERVER_KEY`.
3. Restart the API. The boot log says `analytics emission enabled` with the
   resolved endpoint — or `analytics emission disabled` if a value is missing.

**How to verify**

```bash
curl -s localhost:59997/metrics | grep mm_analytics_emit
# mm_analytics_emit_events_total{result="sent"}   should climb during real traffic
# mm_analytics_emit_batches_total{status="ok"}    likewise
```

Then run a job through the site and check the analytics database:

```sql
SELECT event_name, is_bot, country_code, tool_slug
  FROM events WHERE source = 'server' ORDER BY event_ts DESC LIMIT 10;
```

`is_bot` must be **false** and the geo columns **NULL** — the analytics service
skips both bot detection and geo enrichment for server batches. (One exception,
MM232: an event of Mitch's own monitoring crawler is `is_bot` with
`bot_source = 'mmcrawler'`, on purpose. `middleware.CrawlerMark` recognises a crawler
request with `analyticsemit.IsMMCrawler`: an `MMCrawler` user agent, or `mm_crawler=1`
as a cookie or query parameter. It remembers that request's visitor id for 24 hours
in memory (at most 4,096 ids), and `Emit` sends every event of that visitor with
`"crawler": "mmcrawler"`. It changes nothing else: quotas, rate limits, usage counters,
jobs and the access log treat the crawler like anyone. The analytics service also
labels a server event from its visitor's crawler client events, which covers a real
Chrome opened with `?mm_crawler=1`. Nothing to set.) (Geo would stamp
this datacentre onto every job outcome; the bot check is worse, because the stock
Go user agent matches its bot regex and bot-flagged events are excluded from the
identity tables, which would leave every server event stored and invisible to every
join. This emitter also sends an explicit `User-Agent:
media-manipulator-api/analyticsemit` as a second lock on that door.)

**What failure looks like**

| Symptom | Meaning |
| --- | --- |
| `mm_analytics_emit_events_total{result="failed"}` climbing + `ERROR analytics emit batch failed after retry` | The analytics service is unreachable or answering non-2xx. Each batch is tried twice and then abandoned. |
| `{result="dropped"}` climbing + one `WARN analytics emit buffer full` | The service is up but too slow to keep pace, so the queue filled. |
| `{result="skipped_no_identity"}` climbing | Requests are arriving without valid `X-MM-Visitor-ID` / `X-MM-Session-ID` UUIDs. Expected for curl and old cached bundles; a sustained climb means the UI stopped sending the headers. |
| 401s from the analytics service | `ANALYTICS_SERVER_KEY` is not in that service's `SERVER_KEYS`. |

**None of these are incidents.** Nothing in this feed is authoritative; losing
analytics events during an analytics outage is the designed trade, and `mm_*`
remains the complete record. Do not add retries, a durable outbox, or blocking
behaviour to make it lossless — an analytics problem must never be able to slow or
fail a conversion.

### 4.13 Billing go-live (Stripe)

Stub: the live-mode switch, webhook endpoint creation and Portal configuration
checklist is written in MM21. Env vars and behaviour are in the section 4.11
"Billing add-on" above.

### 4.14 Transactional email (MM31)

Five emails through Resend (`POST https://api.resend.com/emails`, plain `net/http`, no SDK):
`welcome`, `ai_job_finished`, `expiry_digest`, `payment_failed`, `account_deleted`.
Code: `internal/email`; log table `mm_email_log` (migration `20261024004`).

**Off by default.** Unless `EMAIL_ENABLED=true` AND `EMAIL_PROVIDER_API_KEY` AND `EMAIL_FROM`
are all set, a `NoopSender` is used: it logs `email disabled` once (with the reason, never a
secret) and every trigger is a no-op that touches neither the database nor analytics.

| Var | Default | Effect |
| --- | --- | --- |
| `EMAIL_ENABLED` | `false` | Master switch. |
| `EMAIL_PROVIDER_API_KEY` | *(empty)* | **Secret.** Resend API key. Never logged, never in errors or log rows. |
| `EMAIL_FROM` | *(empty)* | From header, e.g. `Media Manipulator <hello@your-domain>`. The domain must be verified in Resend. |
| `EMAIL_REPLY_TO` | *(empty)* | Optional Reply-To. |
| `EMAIL_PUBLIC_BASE_URL` | `BILLING_PUBLIC_BASE_URL`, else `https://media-manipulator.com` | Prefix of links inside emails. |
| `EMAIL_DIGEST_INTERVAL_HOURS` | `24` | How often the expiry-digest worker scans. `0` disables the worker. |

| Email | Trigger | Dedupe key (`mm_email_log`) | Toggle |
| --- | --- | --- | --- |
| `welcome` | first creation of the `mm_users` row (`POST /api/account/sync`), verified address only | `once` | none |
| `ai_job_finished` | AI job (ai_ops tools or `options.ai`) that ran > 120 s, signed-in owner, no status read (GET status or SSE) in the last 60 s at completion | job id | `email_ai_job_finished`, default **off** |
| `expiry_digest` | worker; live `output_dir`/`studio_project` ledger rows expiring within 3 days (parked and 9999 rows never match); counts + top 5 names | 3-day window (`w<unix/259200>`) | `email_expiry_digest`, default **on** |
| `payment_failed` | Stripe `invoice.payment_failed` in `internal/billing` | 3-day window (Stripe retries with new event ids) | none |
| `account_deleted` | `DELETE /api/account` finished in one pass; sent to the address captured before the row was deleted; no links | `deleted` | none |

Delivery: best-effort goroutine, 10 s timeout, at most 3 attempts per log row (backoff 2 s, 8 s),
then `status='failed'`. A 4xx other than 408/429 is permanent and not retried. A `pending` row
abandoned by a crash is re-claimable after 10 minutes. No bodies are stored. Analytics:
`server_email_sent {kind, status}`; server events without browser ids are dropped by the
emitter (welcome has them from the sync request; background sends do not), so `mm_email_log`
is the real record: `SELECT kind, status, count(*) FROM mm_email_log GROUP BY 1,2;`.

Locales: strings come from `internal/email/locales/<locale>.json`, generated from the UI repo
(`media-manipulator-ui/i18n/locales/<locale>/interface/email.json`) with
`go run ./scripts/gen-email-locales` (`-check` fails on drift). A missing locale or key falls
back to `en-us`. The user's language is `mm_users.locale`, set from the optional `locale` field
of `POST /api/account/sync`. After changing a template or locale file run
`go test ./internal/email -update` and review the golden diffs.

**Contact form (MM85).** `POST /api/contact` mails the site's contact form through the same
sender, plain text, to `CONTACT_TO` with Reply-To set to the visitor; subject
`[MM contact] <subject label> — <name> (<reference>)`. No database row (the email is the record), no
quota charge, no analytics on the server (the UI emits `contact_submitted`). With the `NoopSender`
(email off) the route answers `503 contact_unavailable` and the page shows the mailto fallback.

| Var | Default | Effect |
| --- | --- | --- |
| `CONTACT_TO` | `support@media-manipulator.com` | Inbox that receives contact-form mail. |
| `CONTACT_PER_SESSION_PER_HOUR` | `3` | `contact` limiter bucket, per `X-MM-Session-ID` per hour. |
| `CONTACT_PER_IP_PER_HOUR` | `10` | `contact` limiter bucket, per IP per hour. The dial to turn if the form is abused (there is no CAPTCHA). |

Settings API (additive; MA23 adds `pushJobFinished`, default `true`, see 4.16): `GET/PATCH /api/account/settings` also carry `emailAiJobFinished` (default `false`) and `emailExpiryDigest` (default `true`); an email-only PATCH is valid. **Deploy:** run migration `20261024004_add_transactional_email` before this build serves traffic (settings reads select the new columns and `mm_users.locale`).

**Go-live checklist (Mitch):** verify the sending domain in Resend (add the DKIM CNAME/TXT and
SPF TXT records Resend shows, optionally DMARC), create an API key with "sending access" only,
set `EMAIL_PROVIDER_API_KEY`, `EMAIL_FROM`, `EMAIL_ENABLED=true` in the server env (never in a
repo), run migration `20261024004`, restart, then send yourself a test by signing up with a
fresh verified account. Roll back by setting `EMAIL_ENABLED=false`.

### 4.15 Voices (MM77)

Voice cloning, voice design, voice conversion and the shifter (ADR-0015,
`docs/design/VOICES.md`). The engines run in the resident **`mm-voices`**
service on GPU 0 (`127.0.0.1:8791`, unit `deploy/mm-voices.service`, install
`docs/INSTALL_VOICES.md`, service row in §12.8); the API drives it over HTTP
(`internal/services/voices_client.go`). **Ships dark:** with `VOICES_ENABLED`
unset every counted voices route answers 503 `voices_unavailable` (refunded)
and `/api/voices/capabilities` reports `enabled:false`. The shifter
(`/api/voices/shift`) is ffmpeg only and works with the service down.

API env (in `/home/mwintrow/media-manipulator/api/.env`):

| Var | Default | Effect |
| --- | --- | --- |
| `VOICES_ENABLED` | `false` | Master switch for the AI voice routes. Also reported as `voices` by `GET /api/features` (MM207): on, the site's `/voices` page leads with the three voice tools; off, it keeps Mitch's two ElevenLabs voices first. A restart is needed for a change, and the page follows within its hour of ISR. |
| `VOICES_URL` | `http://127.0.0.1:8791` | mm-voices base URL. `/health` is cached 10 s. |
| `VOICES_TIMEOUT_SECONDS` | `300` | One synthesis / conversion call (covers a 10-20 s cold load and a 15-minute Pro convert). |
| `VOICES_SCRATCH_DIR` | `/opt/media-manipulator-ai/tmp/voices` | Shared with the unit (same value there). The API writes inputs and the service writes outputs here; the service refuses any path outside it. Owned by `mwintrow`. |
| `VOICES_VRAM_MIB` | `6000` | Size of the `TaskVoices` scheduler slot taken (on the voices card) before every service call, so a restoration job does not land there mid-synthesis. |
| `GPU_SCHEDULER_DEFAULT_VOICES_DEVICE` | `cuda:0` | The card mm-voices is pinned to; the lease is forced onto it and the `gpu` telemetry lease records it. |
| `VOICES_RATE_LIMIT_PER_SESSION_PER_HOUR` | `5` | `voices_create` bucket (POST `/api/voices`, `/api/voices/design`). Operators exempt. |
| `VOICES_RATE_LIMIT_PER_IP_PER_HOUR` | `20` | Same bucket, per IP. |
| `VOICES_DESIGN_PREVIEWS_PER_HOUR` | `3` | Uncounted `/api/voices/design/preview` renders per description hash per session (or account) per hour. |
| `VOICES_DESIGN_PREVIEW_RATE_LIMIT_PER_IP_PER_HOUR` | `30` | Per-IP bucket `voices_design_preview` on `/api/voices/design/preview` (uncounted renders still use the GPU). Operators exempt. |
| `VOICES_CONSENT_TEXT_VERSION` | `2026-10-28` | Stored with every cloned voice (`mm_voices.consent_text_version`). Bump it when the consent copy changes (MM78). |
| `VOICES_SPEECH_CHECK` | `true` | Whisper `no_speech_prob` check on a new reference clip (first 30 s). |
| `VOICES_NO_SPEECH_THRESHOLD` | `0.6` | Mean `no_speech_prob` above which a clip is refused (400 `no_speech_detected`). |
| `VOICES_SPEECH_CHECK_MODEL` | `small` | Whisper model for that check (through the normal `WHISPER_CT2_*` path and scheduler). |

Tier env (`TIER_<ANON\|FREE\|PREMIUM\|PRO>_VOICES_*`; operator = unlimited saves, conversion on, deployment ceilings):

| Var suffix | anon / free / premium / pro | Effect |
| --- | --- | --- |
| `_VOICES_SAVED` | 0 / 1 / 5 / 25 | Saved-voice cap (403 `voice_limit`). Anonymous is always 0 whatever the env says. |
| `_VOICES_MAX_SECONDS` | 30 / 60 / 300 / 900 | Generated seconds per request; speak text cap = this × 18 characters (400 `text_too_long`). |
| `_VOICES_CONVERT` | false / true / true / true | AI conversion allowed (403 `voice_convert_not_in_plan`). |
| `_VOICES_CONVERT_MAX_SECONDS` | 0 / 60 / 300 / 900 | Conversion input length (413 `voice_input_too_long`). |

mm-voices unit env (in `deploy/mm-voices.service`, not the API's `.env`):
`CUDA_VISIBLE_DEVICES=GPU-8c5d035f-59ba-2501-42eb-ec4d97a71527`,
`HF_HOME=/var/lib/creatv/hf`, `VOICES_HOST=127.0.0.1`, `VOICES_PORT=8791`,
`VOICES_SCRATCH_DIR`, `VOICES_IDLE_UNLOAD_SECONDS=600`,
`VOICES_BUILTIN_PRESETS_DIR=/opt/media-manipulator-ai/models/voices/presets`
(drop `<id>.wav` + optional `<id>.json` to add a preset, no restart),
`VOICES_CHATTERBOX_REPO`, `VOICES_QWEN_DESIGN_REPO`, `VOICES_QWEN_CUSTOM_REPO`
(the CustomVoice weights are the local dir
`/home/mwintrow/models/qwen3-tts/Qwen3-TTS-12Hz-1.7B-CustomVoice`). Python is
the existing venv `/home/mwintrow/ai/qwen3-tts/.venv`.

Quota: one `ai_ops` for create (the preview render), design, speak, preset
speak and convert; one `ops` for shift; preview, rename, delete and GETs are
free. Sign-in (401 `sign_in_required`) and plan (403
`voice_convert_not_in_plan`) refusals run before the charge; every other 4xx/5xx
and every failed job is refunded (MM73).

Data: table `mm_voices` (migration `20261028001_mm_voices`, run on the server
before this build serves `/api/voices`), ledger kind `voice` plus `s3_object`
children `voices/<userId>/<voiceId>/reference.wav` and `preview.mp3`. Voice
delete and account deletion retire all three; the sweeper's S3 allowlist
includes `voices/`. The data export lists voices in `voices.json` (no audio).
Jobs: `mm_conversion_jobs.tool` = `voice_tts` | `voice_convert` |
`voice_shift`, `mode` = the voice id or preset name; results `speech.mp3`
(download) + `speech.wav` in the job output dir.

**Rollback:** set `VOICES_ENABLED=false` and restart. To remove the table,
first delete the `voices/` objects (they are voice samples), then run the down
migration.

### 4.16 Push notifications (MA23)

FCM push for "your job finished". Ships **dark**: nothing is sent until `PUSH_ENABLED=true`.

| Variable | Default | Meaning |
|---|---|---|
| `PUSH_ENABLED` | `false` | Build the FCM sender and wrap the email notifier with the push notifier. Also needs `FIREBASE_PROJECT_ID` (shared with auth) and the database. Unset/false, or an FCM init failure (logged as `push: FCM init failed; email only`), leaves email-only behaviour exactly as before. |
| `FIREBASE_PROJECT_ID`, `GOOGLE_APPLICATION_CREDENTIALS` | | Already used for auth; the same credentials send FCM. Never print them. |

**IAM:** the API's service account needs **Firebase Cloud Messaging API Admin** (`roles/firebasecloudmessaging.admin`) in addition to its auth role, and the **Firebase Cloud Messaging API (V1)** must be enabled for the project. Without the role every send fails (logged `push: FCM send failed`, counted `mm_push_sends_total{outcome="failed"}`), tokens are NOT disabled, and the email path still runs.

**Rule** (`services/job_notify.go` `aiTools`: AI job, > 120 s, signed-in owner, no status read in the last 60 s; once per job; since MA56 an Aperture `photo_heal` counts as an AI job, `photo_export` does not): `push_job_finished` on (default) and at least one active token accepted by FCM -> push only, no email. Otherwise (setting off, no tokens, every send failed, store error) -> the email service, which applies its own `email_ai_job_finished` opt-in (default off). One fan-out per job; one send per locale group of the user's tokens (token locale, else account locale, else en-us).

**Push-only renders (MA58):** `services/job_notify.go` `pushOnlyTools` (`studio_export`, a Darkroom render from the phone or the web) uses the same rule (> 120 s, signed-in owner, unwatched, once per job) but sets `JobFinished.PushOnly`: the push notifier sends "Your Darkroom export is ready" (per-tool title `CompletedTitles` in `internal/push/messages*.go`, all 18 locales) and **never** falls back to email; the email service also drops a `PushOnly` job, so with `PUSH_ENABLED=false` nothing is sent for renders. Web-only users get nothing (decided by Mitch 2026-11-19). AI tools (`aiTools`) are unchanged. Verify: start a > 120 s export from the app (Pro test account), background it, expect the push, no email; `server_push_sent{tool="studio_export"}`.

**Tokens:** table `mm_push_tokens` (migration `20261101001_add_push_tokens`, run `go run ./internal/migrations up` BEFORE deploying; the settings column `mm_user_settings.push_job_finished` rides with it). At most 10 active tokens per user (older ones become `disabled_reason='superseded'`). FCM `unregistered` / `invalid` verdicts disable the token (`mm_push_tokens_disabled_total{reason}`). A token re-registered by another account moves to that account.

**Verify with a test account:** 1) register a token from a preview build (MA24) or `curl -X POST /api/account/push-tokens -H "Authorization: Bearer <id token>" -d '{"token":"<fcm token>","platform":"android","appVersion":"dev","locale":"en"}'` (204); 2) run an AI job longer than 120 s and close the app; 3) expect the notification, no email, and `mm_push_sends_total{platform="android",outcome="sent"}` +1.

**Disable a token by SQL:** `UPDATE mm_push_tokens SET disabled_at = now(), disabled_reason = 'manual' WHERE token = '...';` (a user's whole set: `WHERE user_id = '<uuid>'`). Inspect without exposing tokens: `SELECT platform, app_version, last_seen_at, disabled_at, disabled_reason FROM mm_push_tokens WHERE user_id = '<uuid>';`.

**Metrics:** `mm_push_sends_total{platform,outcome=sent|failed|token_disabled}`, `mm_push_tokens_disabled_total{reason}`. **Analytics:** `server_push_sent` (lower bound: dropped when the job's creator sent no visitor/session ids; the counter and table are the record).

**Rollback:** `PUSH_ENABLED=false` and restart (email-only). Tokens stay in the table; the down migration drops the table and the setting column.

### 4.17 Aperture (MM95/MM96)

Aperture (code name `photo`, ADR-0017) is the photo editor. MM95 ships the server side of projects: the original photo and its proxy/thumbnail on disk, the saved `PhotoDoc`, ownership, revisions, tiers. Ships **on**: `PHOTO_ENABLED` defaults to true and there is nothing to configure. MM96 adds the renderer (`scripts/server/photo_render.py`, a CPU NumPy/OpenCV script in its own venv), the export and batch jobs, the AI subject mask (rembg) and heal (LaMa), and the three stateless twins anonymous visitors use. (Numbered 4.17 because 4.16 is taken by push notifications.)

| Variable | Default | Meaning |
|---|---|---|
| `PHOTO_ENABLED` | `true` | `false` turns the project routes off (503 `photo_disabled`) and `/api/photo/capabilities` reports `enabled:false`. |
| `PHOTO_DIR` | `uploads/photo` | One directory per project: `<PHOTO_DIR>/<projectId>/{original.<ext>,proxy.jpg\|png,thumb.jpg\|png,masks/,bases/}`. The default sits **inside** `UPLOAD_DIR`; the cleanup worker knows it and never treats `PHOTO_DIR` itself as an orphan job. Point it at a roomier disk if you like. |
| `PHOTO_MAX_DOC_BYTES` | `8388608` | Cap of one saved `PhotoDoc` (PUT 413 `photo_doc_too_large`, sanitizer `doc_too_large`). |
| `PHOTO_MAX_MEGAPIXELS` | `120` | Deployment ceiling on an uploaded original, checked from the EXIF-oriented size **before** the proxy is made. 413 `photo_too_many_pixels {maxMegapixels}`. (The per-tier export cap is `TIER_*_PHOTO_MAX_MEGAPIXELS`.) |
| (no variable) PSD reader | logged at start-up | MM220. The API runs `convert -list format` once at start-up (`magick convert` where ImageMagick 7 is installed) and logs `photo: ImageMagick lists a PSD reader; Aperture opens Photoshop files (PSD, PSB) flattened` with the coder's row, or `lists no PSD reader` / `PSD reader check failed` (warn). Without a reader, PSD and PSB uploads get 415 `photo_unsupported_source` before anything is stored or charged, and `/api/photo/capabilities` reports `psd:false` (the editor then hides its Photoshop line). Check with `journalctl -u media-manipulator-api.service \| grep -i psd`. Fix by installing ImageMagick with its PSD coder and restarting. |
| `PHOTO_INGEST_TIMEOUT_SECONDS` | `60` | Budget of the synchronous ingest (size probe + proxy + thumbnail). On timeout/failure the row is `failed` with `error` and the call answers 502 `photo_ingest_failed`. |
| `RATE_LIMIT_PHOTO_PROJECTS_PER_SESSION_PER_HOUR` / `_PER_IP_PER_HOUR` | the `RATE_LIMIT_UPLOADS_*` values (30 / 60) | Bucket `photo_projects`, applied to `POST /api/photo/projects` only. Operators are exempt. |
| `PHOTO_PYTHON` | `/opt/media-manipulator-ai/venvs/photo/bin/python` | MM96. The venv interpreter (`numpy`, `opencv-python-headless`, `pillow`, `scipy`). Together with `PHOTO_RENDER_SCRIPT` it decides `capabilities.render` (both files must exist at boot; checked once). |
| `PHOTO_RENDER_SCRIPT` | `/opt/media-manipulator-ai/scripts/photo_render.py` | MM96. The deployed copy of `scripts/server/photo_render.py`. |
| `PHOTO_RENDER_TIMEOUT_SECONDS` | `300` | MM96. Budget of one render (python step); on expiry the job fails and the `ops` unit is refunded. |
| `PHOTO_RENDER_CONCURRENCY` | `2` | MM96. Simultaneous renders (each is CPU and RAM hungry: roughly 0.5 GB per 10 MP in float64 below 4 MP, float32 above; note the peak RSS of your first 24 MP render here). |
| `PHOTO_SUBJECT_MODEL` | `isnet-general-use` | MM96. rembg model of the subject mask (must be one of the background-removal models). `capabilities.aiMasks` = `AI_ENABLED` and `AI_REMBG_BIN` exists. |
| `PHOTO_SUBJECT_TIMEOUT_SECONDS` | `90` | MM96. Subject mask budget; expiry answers 504 `photo_subject_timeout` and refunds. |
| `PHOTO_HEAL_TIMEOUT_SECONDS` | `300` | MM96. Heal job budget (LaMa); `capabilities.heal` = `AI_ENABLED` and `AI_LAMA_PYTHON` + `AI_REMOVE_OBJECT_SCRIPT` exist. |
| `RATE_LIMIT_PHOTO_EXPORT_PER_SESSION_PER_HOUR` / `_PER_IP_PER_HOUR` | the `RATE_LIMIT_UPLOADS_*` values (30 / 60) | MM96. Bucket `photo_export`: project export, batch and the stateless export. |
| `RATE_LIMIT_PHOTO_AI_PER_SESSION_PER_HOUR` / `_PER_IP_PER_HOUR` | `30` / `60` | MM96. Bucket `photo_ai`: subject masks and heal (project and stateless). |
| `TIER_<ANON\|FREE\|PREMIUM\|PRO>_PHOTO_PROJECTS` | `0` / `5` / `50` / `-1` | Server project cap (`-1` unlimited; anonymous 0: anonymous visitors have no server projects, only one browser-local project). |
| `TIER_<T>_PHOTO_MAX_MEGAPIXELS` | `12` / `12` / `120` / `120` | Export cap in megapixels (the UI offers 12 / 24 / 64 / 120 under the cap). Enforced by MM96's export: `min(requested, tier cap, PHOTO_MAX_MEGAPIXELS)` is passed to the renderer as `--max-megapixels`. |
| `TIER_<T>_PHOTO_BATCH` | `0` / `3` / `10` / `25` | Photos per batch apply (MM99/MM96). |
| `TIER_<ANON\|FREE\|PREMIUM\|PRO>_PHOTO_CONTENT_LAYERS` | `8` / `8` / `32` / `32` | MM221. Text and shape (MM222) layers together per Aperture doc (Mitch, 2026-12-10). 32 is the sanitizer's hard ceiling (`photo.MaxContentLayers`); a higher value has no effect. Operator as Pro. Served as `photoContentLayers` in `/api/tiers` and `/api/photo/capabilities`; a save, export, batch or preset over it is 403 `photo_content_limit {limit, used, upgradePath}`. |
| `TIER_<ANON\|FREE\|PREMIUM\|PRO>_PHOTO_PRESETS` | `0` / `10` / `100` / `-1` | MM103. Saved Aperture presets per account (`-1` unlimited; anonymous 0: guests keep presets in the browser). **PROPOSED numbers, not yet confirmed by Mitch.** Operator unlimited. Served as `photoPresets` in `/api/tiers` and `/api/photo/capabilities`. |
| `RATE_LIMIT_PHOTO_PRESETS_PER_SESSION_PER_HOUR` / `_PER_IP_PER_HOUR` | `200` / `400` | MM103. Bucket `photo_presets`: `POST /api/photo/presets` and `POST /api/photo/presets/:id/thumbnail` only. |
| `TIER_<ANON\|FREE\|PREMIUM\|PRO>_CAPTION_LOOKS` | `0` / `0` / `10` / `-1` | MM122 (decided Q10). Saved Darkroom caption looks per account (`-1` unlimited). Operator unlimited. Served as `captionLooksSaved` in `/api/tiers`; `limit` in `GET /api/studio/caption-looks`. Needs migration `20261106122_studio_caption_looks`. |
| `TIER_<ANON\|FREE\|PREMIUM\|PRO>_CAPTION_WORD_EDIT` | `false` / `false` / `true` / `true` | MM122 (decided Q10). The per-word caption timing and emphasis editor; an export of a project whose owner lacks it ignores emphasis. Served as `captionWordEdit` in `/api/tiers`. |
| `RATE_LIMIT_CAPTION_LOOKS_PER_SESSION_PER_HOUR` / `_PER_IP_PER_HOUR` | `200` / `400` | MM122. Bucket `caption_looks`: `POST /api/studio/caption-looks` only. |

Operator derives from Pro with `photoProjects` unlimited. `/api/tiers` serves `photoProjects`, `photoMaxMegapixels`, `photoBatch` for every tier. `MaxOutputHeight` does **not** apply to Aperture (a test pins that the photo handler never consults it). Project CRUD is not in `quotaRoutes` and spends no allowance. MM96 routes: export (project and stateless), batch (n units, charged inside the handler) and subject mask (project and stateless) spend `ops`; heal (project and stateless) spends `ai_ops`; every one is refunded on a 4xx/5xx and when its job fails (MM73).

**Aperture analytics and gating (MM101).** Three more rows for this table's neighbours:

| Variable / event | Default | Notes |
|---|---|---|
| `server_photo_export_counted {format, tier, megapixels_bucket, batch}` | on when `ANALYTICS_INGEST_URL` + `ANALYTICS_SERVER_KEY` are set | Emitted once per accepted `POST /api/photo/projects/:id/export`, `POST /api/photo/export` and `POST /api/photo/batch` (a batch is ONE event, `batch:true`, bucket of its largest output). Needs the caller's `X-MM-Visitor-ID` + `X-MM-Session-ID`; the editor sends the visitor id only with analytics consent, so consent-less exports are skipped by the emitter as `skipped_no_identity` (the job and ledger rows stay the ground truth). Deploy the analytics service (with its MM101 migrations) BEFORE this API, or the name is stored `is_unknown`. |
| 403 `photo_batch_limit {limit, upgradePath}` | n/a | The batch is longer than the tier's `TIER_<T>_PHOTO_BATCH` (free 3, premium 10, pro 25). Nothing was charged or saved. `upgradePath` is the next rung that raises it. Anonymous gets 403 `sign_in_required` instead (`photoBatch` 0). The UI shows the upgrade CTA and sends `photo_export_gated {reason: batch}`. |
| 403 `photo_content_limit {limit, used, upgradePath}` | n/a | MM221. The doc has more text and shape layers than `TIER_<T>_PHOTO_CONTENT_LAYERS` (8 / 8 / 32 / 32). Nothing was saved or rendered. The UI shows the cap from `/api/tiers` and sends `photo_content_gated`. |
| 422 `photo_doc_invalid {code: outline_mismatch}` | n/a | MM221 conformance check (every save, export, batch, preset): a stored text glyph outline is not the outline of that glyph in the server's font file (`CONTENT_STUDIO_FONTS_DIR`). A real browser never sends one; a burst of them means a tampered client or the UI's font files differ from the API's (run `node scripts/gen-photo-fonts.mjs --check` in the UI). If the font directory is unreadable the check is skipped with the log line `photo: text outline check disabled`. |
| 403 `photo_projects_limit {limit, used, upgradePath}` | n/a | A new saved project would exceed `TIER_<T>_PHOTO_PROJECTS` (free 5, premium 50, pro unlimited). Delete projects (or raise the tier); existing ones are untouched. The UI sends `photo_export_gated {reason: projects}`. |

The admin `/aperture` page (admin UI, behind the analytics `/v1/admin/photo/*` datasets) shows funnel, export health (client vs `server_photo_export_counted`), gating hits and top adjustments.

#### Install (Mitch, once; MM96)

```bash
sudo -u <api-user> python3 -m venv /opt/media-manipulator-ai/venvs/photo
/opt/media-manipulator-ai/venvs/photo/bin/pip install --upgrade pip
/opt/media-manipulator-ai/venvs/photo/bin/pip install "numpy==2.4.6" "opencv-python-headless==5.0.0.93" "pillow==13.0.0" "scipy==1.17.1"
/opt/media-manipulator-ai/venvs/photo/bin/pip install "skia-python==144.1"   # MM221/MM222: fills text and shape layers (imported only when a doc has one)
sudo cp scripts/server/photo_render.py /opt/media-manipulator-ai/scripts/photo_render.py
rm -rf /tmp/photo-goldens && mkdir /tmp/photo-goldens
cp -r internal/photo/testdata/goldens internal/photo/testdata/golden-docs internal/photo/testdata/docs internal/photo/testdata/images /tmp/photo-goldens/
cp internal/photo/testdata/golden-manifest.json /tmp/photo-goldens/ 2>/dev/null || true   # present once MM98's goldens are merged
cp internal/photo/testdata/shape-paths.json /tmp/photo-goldens/   # MM222: the shape path goldens (the selftest fails without it once shape_* goldens exist)
/opt/media-manipulator-ai/venvs/photo/bin/python -I /opt/media-manipulator-ai/scripts/photo_render.py --selftest /tmp/photo-goldens/goldens
```

The pins above are the versions the script was verified with on the MacBook (Python 3.11; skia-python 144.1 with Python 3.12, MM221). **MM221 text layers:** `skia-python==144.1` (BSD) fills the stored glyph outlines; it has manylinux x86_64 wheels for cp39-cp315. Without it a doc with a text layer fails to render (`ModuleNotFoundError: skia`) while every other doc still renders. The `text_*` goldens are measured with the tolerance class `text` (mean ≤ 0.5, p99 ≤ 8, max ≤ 64 over the text layers' bounds, colour premultiplied by alpha plus the alpha itself; the doc's own class elsewhere); MacBook measurement 2026-12-10: max ≤ 15, p99 ≤ 5, mean ≤ 0.37 on all 24. **MM222 shape layers** (rect, rounded rect, ellipse, line with arrow heads, polygon; solid or two-stop gradient fill; solid, dashed or dotted stroke) store only params: the script computes the paths with the same rules as the UI's `lib/photo/content/shapePath.ts` and fills them with the same skia-python, so no new dependency. The selftest first checks the 18 `shape_*` raster goldens with the same `text` class, then recomputes every case in `shape-paths.json` and requires each coordinate within 1e-6 (`PASS path <case> max …`, then `shape paths: 16 cases, 0 failed`). MacBook measurement 2026-12-11: shape goldens max ≤ 16, p99 ≤ 4, mean ≤ 0.23; path cases max 0. `--selftest <dir>` expects `docs/`, `golden-docs/`, `images/` (and the optional `golden-manifest.json`, which supplies the per-golden `borderPx`) next to `<dir>`, so pass the `goldens` folder of the copied tree. It prints one `PASS|FAIL` line per golden with mean / p99 / max error and exits 1 on any FAIL. Paste the lines into the MM96 ticket log. The `ops` allowance is not touched; no migration is needed. After the deploy `GET /api/photo/capabilities` must report `render:true, aiMasks:true, heal:true`.

**Database:** run `go run ./internal/migrations up` for `20261103001_photo_projects` BEFORE deploying this build (MM96 adds no migration).

---

### 4.18 Medi assistant (MM104)

Medi (code name `assistant`, ADR-0018, design `docs/design/MEDI_ASSISTANT.md`) is the site guide and editing copilot, on hosted Claude models through OpenRouter. It ships **dark**: with `ASSISTANT_ENABLED` unset every `/api/assistant/*` route answers 404 except `GET /api/assistant/capabilities`, which answers `{"enabled":false}`. It never uses a GPU or Ollama.

| Variable | Default | Meaning |
|---|---|---|
| `ASSISTANT_ENABLED` | `false` | The kill switch. `false`: 404 everywhere but capabilities. |
| `ASSISTANT_OPENROUTER_API_KEY` | (unset) | Medi's own OpenRouter key. Unset = Medi off whatever `ASSISTANT_ENABLED` says (a boot warning says so). Never falls back to `OPENROUTER_API_KEY` (the DR chat lab's). Never log or paste it. |
| `ASSISTANT_OPERATOR_ONLY` | `false` | `true`: only the operator tier sees `enabled:true` (MM106 evals before launch). |
| `ASSISTANT_GUIDE_ENABLED` | `true` | `false`: guide messages 404. |
| `ASSISTANT_COPILOT_SURFACES` | *(empty)* | Copilot surfaces that answer (CSV). Empty or unset = no copilot. Add a surface only after its eval passes (`photo` MM108, `studio` MM109, `vector` MM110). Until 2026-11-05 the default was `photo,studio,vector` and a set-but-empty value fell back to it, so clearing the line did not turn the copilots off. |
| `ASSISTANT_MODEL_GUIDE` / `_COPILOT` / `_PLAN` / `_TITLE` | `anthropic/claude-haiku-5.5` / `anthropic/claude-sonnet-5.5` / `anthropic/claude-opus-5.5` / `anthropic/claude-haiku-5.5` | OpenRouter slugs, confirmed against the live catalog 2026-11-04. Effort low / medium / high; `temperature`/`top_p` are never sent. |
| `ASSISTANT_MAX_TOKENS_GUIDE` / `_COPILOT` / `_PLAN` | `2048` / `8192` / `32768` | Output cap per call. Above the design's 1024/4096/8192 because OpenRouter turns `reasoning.effort` into a thinking budget that is a share of `max_tokens` (low 20 %, medium 50 %, high 80 %, floor 1024). |
| `ASSISTANT_PROVIDER_ORDER` | `anthropic` | `provider.order`, sent with `allow_fallbacks:false` and `data_collection:"deny"`, so text and frames go to OpenRouter and Anthropic only. |
| `ASSISTANT_ATTRIBUTION_URL` | `https://media-manipulator.com` | `HTTP-Referer`; the `X-OpenRouter-Title` is "Media Manipulator" (the DR chat lab keeps "Double Raven Chat Lab"). |
| `ASSISTANT_DAILY_SPEND_CAP_USD` | `10` | Today's UTC sum of `assistant_usage_events.cost_usd` (re-read every 30 s) plus in-flight reservations. At the cap: copilot `503 assistant_paused`, guide answers from retrieval only. Resets 00:00 UTC. |
| `ASSISTANT_TOOL_MAX_ROUNDS` | `4` | Upstream rounds per request (server tools `search_help`/`get_recipe`/`get_tool_page`). Past it: `error {code:"tool_limit"}`. |
| `ASSISTANT_MAX_EDIT_ROUNDS` | `3` | `apply_edits` calls per turn (the verify loop; MM115 raised it from 2 so a visual edit can be adjusted twice, each time citing a meter). |
| `ASSISTANT_PLAN_TURN_COST` | `3` | `assistant_turns` units a "Plan my edit" turn spends. |
| `ASSISTANT_BUILD_STEP_TURN_COST` | `0` | `assistant_turns` units each step of "Build it" (Darkroom, MM210) spends on top of the plan; 0 = free (Mitch, 2026-12-10). Only a step that follows a plan in the same conversation, at most 20 after it, gets this price; any other `buildStep` message costs one ordinary turn. Unlike the other costs, `0` is accepted. Sent to the panel as `capabilities.costs.buildStep`. |
| `ASSISTANT_MAX_FRAME_BYTES` | `307200` | Preview JPEG cap (magic-byte checked). Frames go upstream only and are never stored or logged. |
| `TIER_<FREE\|PREMIUM\|PRO>_ASSISTANT_TURNS_PER_DAY` | `5` / `50` / `150` | Copilot turns per day (metric `assistant_turns`, `/api/tiers` field `assistantTurns`). **Proposed numbers** (design §11 Q3). Anonymous is always 0 (copilot needs an account); operator uncounted. |
| `RATE_LIMIT_ASSISTANT_GUIDE_PER_SESSION_PER_HOUR` / `_PER_IP_PER_HOUR` / `_PER_USER_PER_HOUR` | `20` / `40` / `60` | Bucket `assistant_guide`: anonymous per session + IP, signed in per account. |
| `RATE_LIMIT_ASSISTANT_COPILOT_PER_USER_PER_HOUR` | `60` | Bucket `assistant_copilot` (a burst guard; the daily metric is the real limit). Operators are exempt from both buckets. |

**Charging.** `POST /api/assistant/chat` is a `DeferQuota` route. Guide messages, `editResult` continuations and the operator spend nothing; an anonymous copilot message is `401 sign_in_required` before any charge; a copilot message spends one `assistant_turns`, a plan three (refused with `429 quota_exceeded {needed}` before counting when it does not fit). Every unit is refunded when the upstream fails before anything reached the user.

**Analytics (MM107).** Every finished chat turn emits `server_assistant_turn_counted {surface, model_tier, outcome, cost_usd_micros, cost_bucket, cached_ratio_bucket}` (tier in the context) through `ANALYTICS_*`. It needs the caller's `X-MM-Visitor-ID`/`X-MM-Session-ID` (consent-gated), so it is a lower bound; `assistant_usage_events` stays the spend record. Deploy the analytics catalog (MM107) before this build. The spend-cap answer and the guide's out-of-scope line are localized for all 18 site locales (`internal/assistant/static.go`).

**Database:** run `go run ./internal/migrations up` for `20261104001_assistant` (tables `assistant_conversations`, `assistant_messages`, `assistant_message_feedback`, `assistant_usage_events`; metric `assistant_turns`; ledger kind `assistant_conversation`) BEFORE deploying this build. Usage rows are purged after 13 months (purge rule `assistant_usage`).

#### OpenRouter key (Mitch, once)

1. openrouter.ai → **Settings → Keys** → **Create key**, name "Media Manipulator Medi".
2. Set a **credit limit** on the key (the hard backstop behind the $10/day cap; for example $300 a month, or a daily limit of $10–15).
3. Put it in the API's server env as `ASSISTANT_OPENROUTER_API_KEY=...` (never paste it into a chat, a ticket or a commit) and restart the API.
4. Leave `ASSISTANT_ENABLED` unset until MM107's legal copy is live; for the MM106 evals set `ASSISTANT_ENABLED=true` + `ASSISTANT_OPERATOR_ONLY=true`.

---

### 4.19 GPU burst (MM124)

GPU burst (code name `burst`, ADR-0020, design `docs/design/GPU_BURST_EC2.md`) runs a queued GPU job on an on-demand EC2 instance when the home GPUs are full. MM124 ships only the **dark core**: config, profiles, the `burst_runs` ledger with hard spend caps, the EC2 provider, the Tailscale key minter, the reaper, the planner's launch/terminate bookkeeping and `cmd/burst-ctl`. **Nothing schedules a burst yet** (the scheduler hook is MM127, the worker is MM125). With `BURST_ENABLED` unset the API logs one `burst: disabled ...` line at boot and nothing else, except the reaper when the `BURST_AWS_*` credentials are present. The scheduler and every tool are untouched.

Enabled but missing any of AWS credentials, subnets, security group, instance profile, one AMI, or Tailscale OAuth credentials logs once and behaves as disabled (fail closed). The AWS client is built from `BURST_AWS_*` static credentials, never the default chain, so the S3 client keeps its own credentials.

| Variable | Default | Meaning |
|---|---|---|
| `BURST_ENABLED` | `false` | Kill switch for launching. The reaper ignores it. |
| `BURST_SCOPE` | `operator` | `operator` or `all` (who may burst; used by MM127). |
| `BURST_WORKLOADS` | *(empty)* | CSV of profile keys that may burst (`remove_background`, `ai_upscale`, `redact_text`, `remove_object`, `deepfilter`, `demucs`, `frame_interpolation`, `whisper-ct2`, `restore-`, `image-restore-`, `ollama`, `voices-`). Empty = none. Never-rows (`face_privacy`, `rembg[photo]`, `lama[photo]`, analysis) cannot be listed. |
| `BURST_AWS_REGION` | `us-west-2` | EC2 region. |
| `BURST_AWS_ACCESS_KEY_ID` / `BURST_AWS_SECRET_ACCESS_KEY` | (unset) | The `mm-burst-controller` IAM user's own keys (MM123). Their presence starts the reaper. Never log or paste. |
| `BURST_SUBNET_IDS` | (unset) | CSV, one subnet per AZ; launch tries candidates x subnets. |
| `BURST_SECURITY_GROUP_ID` | (unset) | SG with no inbound rules. |
| `BURST_INSTANCE_PROFILE` | (unset) | Worker instance profile name (S3 `burst/*` only). |
| `BURST_AMIS` | (unset) | `family:arch=ami-...` CSV, e.g. `image:x86_64=ami-...`. Families: `image`, `audio`, `video`, `restore`, `ollama`, `voices`. MM126 builds the first four (one AMI per family serves L4 and Blackwell; the builder prints the line). |
| `BURST_REFUSE_STALE_IMAGES` | `false` | MM126. `true` = do not launch from an image whose `runtime-manifest` tag differs from the host (`ErrStaleImage`). Default: stale images still run, the drift is only logged and flagged. |
| `BURST_ROOT_DEVICE` | `/dev/sda1` | MM126. Root device name used for the root-volume size override at launch. `/dev/sda1` is what AWS reports for the Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04) build 20261106 (verified 2026-11-10). Set it only if a `build-image.sh` result box says otherwise. |
| `BURST_INSTANCE_TYPES_<FAMILY>` | profile default | Override the candidate list, e.g. `BURST_INSTANCE_TYPES_IMAGE=g6e.xlarge,g6.xlarge`. A benchmark result is a config change. |
| `BURST_PRICE_USD_PER_HOUR` | `g6.xlarge=0.80,g6e.xlarge=1.86,g7.2xlarge=2.52` | `type=price` CSV. **Unverified third-party figures until MM128**; check with `burst-ctl prices`. |
| `BURST_EBS_USD_PER_GB_MONTH` / `BURST_EGRESS_USD_PER_GB` | `0.08` / `0.09` | Cost-formula rates (unverified until MM128). |
| `BURST_DAILY_SPEND_CAP_USD` / `BURST_MONTHLY_SPEND_CAP_USD` | `25` / `250` | Hard caps, UTC day and month. Settled spend plus live reservations is re-read every 30 s. An offer that would cross a cap is `cap_refused` and never launches. A running instance is never killed for the cap. |
| `BURST_MAX_INSTANCES` | `2` | Live runs at once. |
| `BURST_MAX_INSTANCE_MINUTES` | `120` | Worker self-shutdown timer; the reaper terminates anything older than this + 15 min. |
| `BURST_BOOT_TIMEOUT_SECONDS` | `600` | Boot deadline (MM127). |
| `BURST_KEEP_FAILED_MINUTES` | `0` | Keep a failed instance for debugging (0 = terminate at once). |
| `BURST_REAPER_INTERVAL_SECONDS` | `60` | Reaper period (plus once at boot). |
| `BURST_WORKER_PORT` | `7781` | Worker control port over Tailscale (MM125). |
| `BURST_S3_PREFIX` | `burst/` | Transient staging prefix in `S3_BUCKET` (`burst/<runId>/`). |
| `TAILSCALE_OAUTH_CLIENT_ID` / `TAILSCALE_OAUTH_CLIENT_SECRET` / `TAILSCALE_TAILNET` | (unset) | OAuth client with the `auth_keys` scope for the tag. Never log or paste the secret. |
| `BURST_TAILSCALE_TAG` | `tag:mm-burst` | Tag on every minted key (single-use, ephemeral, preauthorized, 10 min). |
| `BURST_TRIGGER_DEBOUNCE_SECONDS` / `BURST_MIN_PREDICTED_WAIT_SECONDS` | `3` / `120` | Read here, used by the MM127 trigger. |

**AWS and Tailscale resources** (created by MM123 on 2026-11-09, region us-west-2; ids are not secrets; the keys live only in the server `.env`):

| Item | Name / id |
|---|---|
| Controller IAM user | `mm-burst-controller` (policy `mm-burst-controller`: RunInstances only for g6.xlarge, g6.2xlarge, g6e.xlarge, g7.2xlarge, g7.4xlarge, g7e.2xlarge with tag `mm-burst=1`; terminate only tagged; S3 only `burst/` + `burst-images/`). Key in `BURST_AWS_ACCESS_KEY_ID` / `BURST_AWS_SECRET_ACCESS_KEY` |
| Worker role / instance profile | `mm-burst-worker` (`AmazonSSMManagedInstanceCore` + inline `mm-burst-worker-s3`) |
| Network | default VPC `vpc-081178f4ede5bd9a8`; S3 gateway endpoint `vpce-04ec0e4ef5fed2ae0`; EBS encryption by default on |
| Security group | `sg-005b8dbe0db36040e` (`mm-burst-worker`, no inbound) |
| Subnets (one per AZ, 2a–2d) | `subnet-09c4144b464a3413e,subnet-0a5cdaee4febb78d9,subnet-0ffa06d407397f990,subnet-0d76e4ea060032607` |
| S3 staging | lifecycle rule `mm-burst-staging` on `burst/` (expire 1 day, abort multipart 1 day), beside the seven pre-existing rules |
| AWS Budgets | `mm-burst-monthly` $250 (alerts 50/80/100 % actual + 100 % forecast; action at 100 % actual attaches `mm-burst-deny-launch` to `mm-burst-controller`, automatic, via role `mm-burst-budgets-action`); `mm-burst-daily` $25 alert only. Both filter on service "Amazon Elastic Compute Cloud - Compute" until the `mm-burst` cost tag is activated |
| Cost-allocation tag | `mm-burst`: activate in Billing → Cost allocation tags after the first tagged instance exists (MM127) |
| AMIs | `<MM126: ami-... per family>` (built by `scripts/burst/build-image.sh`; see `docs/INSTALL_BURST_IMAGES.md`) |
| ffmpeg package copy | `s3://media-manipulator/burst-images/apt/ffmpeg8-noble-amd64.tar` (made by `scripts/burst/mirror-ffmpeg.sh`; a signed copy of `ppa:ubuntuhandbook1/ffmpeg8` so image builds do not need Launchpad; see `docs/INSTALL_BURST_IMAGES.md`) |
| mmcv wheel (restore image) | `s3://media-manipulator/burst-images/wheels/mmcv-2.1.0-torch<venv torch>-cp312-sm_89-sm_120.whl` + `.json` (made by `scripts/burst/build-mmcv-wheel.sh` on the server; both GPU generations; rebuild after a torch change in the `restore-vsr-mm` venv) |
| Image builder IAM user | `mm-burst-builder` (policy `scripts/burst/iam/mm-burst-builder-policy.json`: RunInstances only g6.xlarge/g7.2xlarge + tag `mm-burst=1` + profile `mm-burst-worker`; CreateImage/tags; Deregister/DeleteSnapshot only with tag `mm-burst-image=1`; SSM `/aws/service/deeplearning/*`; S3 `burst/*` and read `burst-images/*`). Key lives in `~/.aws/credentials` profile `mm-burst-builder` on the server, never in `.env`. |
| Tailscale | tag `tag:mm-burst` (owner `autogroup:admin`); grant `tag:creatv` → `tag:mm-burst` tcp 7781, 11434, 8791; no grant from `tag:mm-burst`; policy `tests` enforce both; OAuth client (Trust credentials) scopes Auth Keys write (tag `tag:mm-burst`) + Devices Core read; `TAILSCALE_TAILNET=-` (the client's own tailnet) |

**Executor, worker and user-data (MM125).** Nothing runs until MM127 routes a tool through the executor; this is what exists.

- **Deploy build line (new).** Build the worker next to the API binary, in the same deploy step: `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o burst-worker ./cmd/burst-worker` (run in the repo root on the server; the API looks for `burst-worker` beside its own executable, then in its working directory). On startup, when burst is fully configured, the API hashes it and uploads it to `s3://<bucket>/burst/bin/<sha256>/burst-worker` if absent; the hash goes into each run's user-data, so a worker change needs no AMI rebuild. The `burst/` lifecycle rule expires the object after a day, so every launch re-checks (one HEAD) and re-uploads. With no binary the API logs `burst: no burst-worker binary next to the API` and the user-data builder fails closed. The reaper never treats `burst/bin/` as a run prefix.
- **User-data holds two secrets**: the single-use Tailscale key (10 minutes of life) and the per-run HMAC token. Both are visible to anyone with `ec2:DescribeInstanceAttribute` on the account; that is acceptable because the key is single-use and expires and the token is per run. They are never logged, never stored in `burst_runs`, and the token lives in API memory only for the run. The script writes `/etc/mm-burst/run.json` (0600) and removes cloud-init's copy.
- **Worker protocol** (`internal/burst/wire`): `GET /v1/health`, `POST /v1/runs` (409 when an instance already accepted its one spec; 507 `disk_guard` when free scratch is under 3x the input size), `GET /v1/runs/{id}?cursor=`, `POST /v1/runs/{id}/cancel`. Every request carries `X-MM-Burst-Ts` and `X-MM-Burst-Sig = hex(HMAC-SHA256(runToken, METHOD + REQUEST_URI + BODY + TS))`; more than 60 s of skew or a bad signature is 401. The worker listens on its tailnet IP only, powers the instance off after `orphanMinutes` (10) without an authenticated request, and arms a 5-minute shutdown once the outputs are uploaded.
- **Staging layout**: `burst/<runId>/in/<n>/<rel>` + `in/manifest.json`; `out/<n>/<rel>` + `out/manifest.json` (size + sha256 per file). Files over 64 MiB use multipart; 8 parallel transfers. Outputs download to a temp sibling, are verified, then renamed together; any mismatch fails `staging_out` and places nothing.
- **Worker address.** The API finds the worker through the Tailscale devices API (`GET /api/v2/tailnet/-/devices`, scope Devices Core read), matching hostname `mm-burst-<runId8>`. `TAILSCALE_TAILNET=-` is correct.

**To undo everything** (CloudShell): delete the budget action and budgets, detach/delete the policies, delete user `mm-burst-controller` (keys first), role + instance profile `mm-burst-worker`, role `mm-burst-budgets-action`, SG `sg-005b8dbe0db36040e`, endpoint `vpce-04ec0e4ef5fed2ae0`, lifecycle rule `mm-burst-staging`; in Tailscale delete the OAuth client and the three ADDED (GPU burst) policy blocks.

**Migration.** `20261108001_burst_runs` creates the `burst_runs` ledger (no filenames, no user content, no keys). The retention purger deletes terminated rows after 400 days (rule `burst_runs`, hourly, dry-run follows `RETENTION_SWEEP_DRY_RUN`).

**burst-ctl** (run from the repo root on the server; it reads the same `.env`):

- `go run ./cmd/burst-ctl manifest <family> [--json|--paths|--excludes|--from-dest]` (MM126): the host runtime fingerprint of a worker-image family; a pure filesystem read that never loads `.env`. `status` now also lists each configured image with `stale: true|false`.

- `go run ./cmd/burst-ctl status`: live instances, today's and this month's spend against the caps.
- `go run ./cmd/burst-ctl runs --since 24h`: recent runs, state and cost.
- `go run ./cmd/burst-ctl reap`: one reaper pass as a dry run; add `--yes` to terminate. From the CLI's point of view every tagged instance is an orphan, except a launch-test less than 15 minutes old.
- `go run ./cmd/burst-ctl launch-test --workload remove_background --i-know-this-costs-money`: launches one instance with a no-op user-data that shuts down in 5 minutes, waits for running, terminates, prints the cost (expect under $0.05). The live smoke; deferred to MM127 in the MM124 session because MM123 was not finished.
- `go run ./cmd/burst-ctl prices`: AWS Pricing API against `BURST_PRICE_USD_PER_HOUR` (the controller needs `pricing:GetProducts`).

**How to stop everything now.** Set `BURST_ENABLED=false` and restart the API, then `go run ./cmd/burst-ctl reap --yes` (terminates every `mm-burst=1` instance and deletes `burst/` staging prefixes). For a hard stop at AWS: detach the controller user's policies or attach the deny-`RunInstances` policy by hand (the monthly budget action does this at $250).

### 4.20 Lab (MM138)

Mitch's private Lab (`docs/design/OPERATOR_LAB.md`, ADR-0021): `/api/lab/*` plus a hidden English-only `/lab` page for models the product cannot sell (non-commercial, research, deal-required, copyleft, or too big for the home cards). One account uses it; everyone else gets the router's own 404, indistinguishable from a missing route.

| Variable | Default | Meaning |
|---|---|---|
| `LAB_EMAILS` | empty | CSV of lowercase emails. **Empty turns the Lab off for everyone.** Operator tier alone is not enough: the caller must be a verified Firebase email, resolve to the operator tier (`OPERATOR_EMAILS`, re-derived per request) **and** be listed here. Startup prints `lab: enabled for N account(s)` or `lab: disabled` (a count, never the addresses). |
| `LAB_DAILY_SPEND_CAP_USD` | `10` | Lab sub-cap per UTC day. Enforced with the burst ledger's `Reserve` on `burst_runs` rows with `purpose = 'lab'`; the burst caps (`BURST_DAILY/MONTHLY_SPEND_CAP_USD`) still apply on top. |
| `LAB_MONTHLY_SPEND_CAP_USD` | `100` | Lab sub-cap per UTC month. |
| `LAB_ALLOW_LOCAL` | `true` | A `FitsHome` model runs on a free home card (scheduler priority Standard, never Premium; the Lab yields to customers) and bursts only when no card frees up within a few seconds and burst is configured. |
| `LAB_SESSION_IDLE_SECONDS` | `120` | After a burst run, the instance waits this long for another run of the same model (a queued job reuses it at once), then terminates. |

**Routes** (all behind the gate): `GET /api/lab/models` (registry rows, licence, instance, estimate, `available`), `POST /api/lab/jobs` (multipart: `request` JSON `{model, params, inputs:{name:{fromJob}}}` plus a file part per upload input; 202 `{jobId}`, 400 bad params, 409 `lab_cap`, 503 `lab_unavailable`), `GET /api/lab/spend` (today and month vs the Lab caps, warm sessions), `POST /api/lab/sessions/{model}/end`. A Lab job is an ordinary job (`mode`/`tool` = `lab_<model>`, options `lab: true`); status, events, result and download use the existing job routes, which refuse a Lab job (404) to anyone failing the gate as defence in depth, and `POST /api/jobs/:id/share` answers 404 for it.

**Burst not configured.** A model that needs a remote GPU fails closed (`503 lab_unavailable`; the page shows why). `FitsHome` models (CodeFormer) still run on the home GPU. CodeFormer for customers stays off (`IMAGE_RESTORE_CODEFORMER_ENABLED=false`); the Lab reaches it through its own registry row.

**Sessions and the reaper.** A burst run leaves its instance up (`burst_runs.session_until` = now + idle). The reaper treats a parked instance as live only while `session_until` is in the future; `BURST_MAX_INSTANCE_MINUTES` still kills it. The worker runs in session mode (`"session": true` in its run file), accepts a new run once the previous finished, and has no finished-run shutdown; its orphan timer (10 minutes without an authenticated request) is the backstop.

**Migration.** `20261111001_lab_burst_runs_purpose`: nullable `purpose` (`burst|lab`, default `burst`) and `session_until` on `burst_runs`, plus a partial index. Additive; old rows read as `burst`. Mitch runs it.

**Adding a Lab model.** Add one `LabModel` row to `registry()` in `internal/lab/registry.go` and its `Command` func (returns an `exec.Spec`: steps, declared inputs/outputs/scratch, `CardArgs`). Fields: `Key` (tool is `lab_<Key>`), `Name`, `Area` (voice|image|video), `Licence` and `LicenceURL`/`SourceURL`, `Family` (`lab-voice|lab-image|lab-video`; `BURST_AMIS` needs `<family>:x86_64`), `InstanceCandidates`, `MinGPUMemGiB`, `FitsHome`/`HomeVRAMMiB`, `ParamsSchema` (JSON Schema subset; drives server validation and the UI form), `Inputs`, `Outputs`, `ResultFile` (one file in the job's output dir), `EstSeconds`. Its burst profile is generated with `LabOnly: true`; nothing else needs editing, and the isolation tests (`internal/lab/isolation_test.go`, `internal/handlers/lab_isolation_test.go`) cover it automatically.

**Voice models (MM139).** Four rows, all `Family: lab-voice`, `Area: voice`, all with a required `consent` boolean (the product's consent text, stored on the job as `options.consent`, `consentAt`, `consentTextVersion`; `POST /api/lab/jobs` answers `400 consent_required` without it). None is `FitsHome`.

| Tool | Model | Licence label | Instance candidates | `MinGPUMemGiB` | Inputs |
|---|---|---|---|---|---|
| `lab_fish_s2` | Fish Audio S2 Pro (5B) | `noncommercial` (Fish Audio Research License) | g6e.xlarge, g7.2xlarge | 24 (the install doc says "at least 24 GB") | reference audio + its transcript + text; `[tag]` style |
| `lab_indextts2` | IndexTTS-2 and 2.5 (`version` param) | `deal_required` (bilibili Model Use License) | g6e.xlarge, g7.2xlarge | 16 (estimate) | reference audio, optional emotion reference, text, emotion vector or text; 2.5 adds language and speed |
| `lab_seedvc` | Seed-VC (speech to speech) | `copyleft` (GPL-3.0, repo archived) | g6.xlarge, g6e.xlarge, g7.2xlarge | 12 (estimate) | source speech + target reference; steps, pitch, f0 model |
| `lab_cosyvoice3` | Fun-CosyVoice3 0.5B | `permissive` (Apache-2.0) | g6.xlarge, g6e.xlarge, g7.2xlarge | 12 (estimate) | reference audio (+ transcript for zero-shot), text |

Result: one `result.wav` per job (`ResultFile`). The image `lab-voice` needs `BURST_AMIS=lab-voice:x86_64=ami-...`; without it the models read `available: false` ("no worker image for lab-voice in BURST_AMIS"). Estimated run times (`EstSeconds` 45 to 90) are not measured; the first live runs replace them.

**Build the `lab-voice` image (Mitch, MM139).** It is a *fresh install*: nothing is exported from the host. Run on the server in tmux: `scripts/burst/build-image.sh lab-voice $(date -u +%F)`. It builds on g7.2xlarge (the default for a fresh family; the builder policy allows only g6.xlarge and g7.2xlarge), prints the estimate (about $5, estimated) and asks `y/N`. The builder (`provision-lab-voice.sh`) installs uv and the `hf` downloader, then per model a venv under `/opt/media-manipulator-ai/venvs/lab-voice-<m>/`, the model's code at a pinned commit under `repos/lab-voice/<m>/`, and pinned-revision weights under `models/lab-voice/<m>/` (about 34 GB of weights, summed from the Hugging Face file sizes; the four venvs add an estimated 25 to 35 GB on top of the 48 GB base), plus the wrappers in `scripts/lab/`. Each model writes `versions.json` (repo commit, weight revisions, pip-freeze hash, python and torch); `scripts/lab/runtime_manifest.py` hashes those and the wrappers into the AMI's `runtime-manifest` tag. `burst-ctl status` shows the family as `stale: false`, note "fresh install (no host runtime to compare)": the drift check never compares it with the host, so a host change never marks it stale; a rebuild is a new `build-image.sh lab-voice` run. No Hugging Face token is needed: every checkpoint used is public and un-gated (checked 2026-11-11); the build still unsets every token variable, deletes `~/.cache/huggingface/token` and the smoke case `hf-token-absent` fails the image if one exists. The smoke runs one sentence per model, offline (`HF_HUB_OFFLINE=1`), with the real wrappers. Weights are pinned to revisions in `provision-lab-voice.sh`; to move to a newer checkpoint edit the pins, rebuild, and re-run the smoke. `prune-images.sh` handles the family like the others.

**The personal-use rule (Mitch's, not enforced by code).** Lab outputs are for personal use only; never in Media Manipulator or CreaTV marketing, products or client work. Clone only your own voice or someone's with their permission.

**Shared burst runtime.** `cmd/api/burst_runtime.go` `newBurstRuntime(cfg, pool, s3Client, prov, prefixes, drift, logging) *burstRuntime` returns the planner, remote executor, staging store, token holder and both ledgers when burst is `Configured()`, else nil. `startBurst` builds it and `cmd/api/lab_wiring.go` passes it to the Lab. MM127 session b reuses it for `NewBurstPlanner(...)` and `runGPUStep`.

### 4.21 Monitor metrics (AA09)

What the admin monitor reads from this API through the server's Prometheus (`localhost:9090` scrapes `localhost:59997/metrics` every 15 s; no Prometheus change needed). Design: `../docs/admin-app/design/API_OUTBOX_AND_METRICS.md` §1, ADR AA-0008. Every label is a closed set; no user id, file name or email is ever a label.

| Variable | Default | Meaning |
|---|---|---|
| `JOBS_NORMAL_SECONDS` | unset (code defaults) | Optional per-family override of the normal job duration, `family=seconds,family=seconds` (for example `video=3600,ai=2400`). Defaults (`internal/services/job_family.go` `NormalJobSeconds`): image 120, video 1800, audio 600, ai 1800, metadata 60, studio 1800, vector 300, photo 300, voices 600, summary 1800, other 900. Malformed pairs, unknown families and values <= 0 are ignored with a WARN. Nothing to set for normal operation. |

**Job family** (`services.JobFamily(tool, mediaKind)`, see `CONTEXT.md`): `studio_*` studio, `vector_*` vector, `photo_*` photo, `voice_*` voices, `video_summary` summary, `image_restore`/`video_restore`/`document_scan`/`caption_translator`/`transcribe`/`ai_*`/`lab_*` ai, `metadata_*`/`metadata`/`inspect_metadata` metadata; anything else by media kind (image/video/audio), else `other`. A job created without facts (no `RecordJobCreated`) is `other`.

| Metric | Type | Labels | Meaning and source | Refresh |
|---|---|---|---|---|
| `mm_conversion_jobs_total` | counter | `family`, `status` (`completed`/`failed`) | Finished jobs, counted once per job in `JobManager.recordTransition` (guard `countedTerminal`). `cancelled` is reserved and never emitted. | on the event |
| `mm_jobs_overdue` | gauge | `family` (all 11, 0 when none) | In-memory jobs in `processing` older than 3x the family's normal duration (age from `CreatedAt`). Read by `jobs.stuck`. | 30 s |
| `mm_job_oldest_processing_seconds` | gauge | — | Age of the oldest in-memory `processing` job; 0 when none. | 30 s |
| `mm_gpu_queue_depth` | gauge | `gpu="all"` | Callers parked in the shared GPU scheduler (`SharedGPUScheduler().Snapshot().Waiting`); 0 on a CPU-only host. | 30 s |
| `mm_billing_webhook_unprocessed` | gauge | — | `SELECT count(*) FROM mm_billing_events WHERE processed_at IS NULL AND error IS NOT NULL`. Keeps its last value while the DB is unreachable. | 30 s |
| `mm_billing_webhook_failures_total` | counter | `type` (the 6 handled Stripe types, else `other`) | `billing.Processor.Handle` got an error from processing (Stripe retries; a replay never counts). | on the event |
| `mm_assistant_spend_usd` | gauge | `window="today"` | Medi spend today, UTC (`assistant.SpendCap.Spent`, its own 30 s DB cache plus reservations). | 30 s |
| `mm_assistant_spend_cap_usd` | gauge | — | `ASSISTANT_DAILY_SPEND_CAP_USD` (10). | 30 s |
| `mm_burst_spend_usd` | gauge | `window` (`today`/`month`) | Burst spend from `burst.Ledger.Spent` (settled + reservations). Absent with no database. | 30 s |
| `mm_burst_spend_cap_usd` | gauge | `window` | `BURST_DAILY_SPEND_CAP_USD` (25) / `BURST_MONTHLY_SPEND_CAP_USD` (250). | 30 s |
| `mm_burst_instance_oldest_seconds` | gauge | — | `max(now() - launched_at)` over `burst_runs` rows with `terminated_at IS NULL AND launched_at IS NOT NULL`; 0 when none. Frozen on DB error. | 30 s |
| `mm_burst_orphan_instances` | gauge | — | Those rows whose `job_id` is not an active in-memory job, except a parked Lab session (`purpose='lab'` and `session_until > now()`). Frozen on DB error. | 30 s |
| `mm_worker_last_success_timestamp_seconds` | gauge | `worker` (`retention`, `cleanup`, `burst_reaper`, `notify_outbox`) | Unix time of the last successful pass: `cleanup` after a tick with status ok, `retention` after a ledger sweep with no error, `burst_reaper` after a non-dry pass with no errors; `notify_outbox` after every dispatcher pass with no transport or DB error (AA16, §4.22). | on the event |
| `mm_worker_interval_seconds` | gauge | `worker` | The configured interval (`CLEANUP_INTERVAL_SECONDS` 900 for cleanup and retention, `BURST_REAPER_INTERVAL_SECONDS` 60). | at start |

**Collector.** `cmd/api/monitor_metrics.go`: one goroutine, started only when `METRICS_ENABLED`, refreshes the 30 s gauges once at start and every 30 s, each pass under a 3 s timeout; `/metrics` never queries anything. The SQL-backed gauges keep their last value on an error or timeout (a database outage freezes them instead of slowing a scrape) and the collector logs `monitor metrics: ...` at WARN at most once per 10 minutes.

**Absent series.** A worker that is not running exports **no** series for its label: cleanup disabled (`CLEANUP_ENABLED=false`) has no `cleanup`/`retention`; no ledger sweeper has no `retention`; no `BURST_AWS_*` credentials has no `burst_reaper`. The monitor treats absence as "not running", not as "overdue". A gauge also stays absent until its first refresh after a restart (up to 30 s; the worker heartbeats until the worker's first pass).

**Check (on the server):**

```bash
curl -s localhost:59997/metrics | grep -E 'mm_(jobs_|job_oldest|gpu_queue|billing_webhook|assistant_spend|burst_|worker_)'
curl -s localhost:59997/metrics | grep -c '^mm_conversion_jobs_total'   # >= 1 after the first finished job
```

### 4.22 Notify outbox (AA16)

A durable, low-volume path from this API to the admin monitor (ADR AA-0008, design `../docs/admin-app/design/API_OUTBOX_AND_METRICS.md` §2). Table `mm_notify_outbox` (migration `20261122001_add_notify_outbox`, doc `internal/migrations/docs/mm_notify_outbox.md`). Rows are written from deploy; delivery starts when `NOTIFY_OUTBOX_ENABLED=true`. The receiver is analytics `POST /v1/monitor/events` (AA17). `internal/analyticsemit` is unrelated and unchanged.

| Variable | Default | Meaning |
|---|---|---|
| `NOTIFY_OUTBOX_ENABLED` | `false` | Starts the dispatcher. Leave false until AA17 is deployed. |
| `NOTIFY_ANALYTICS_URL` | `http://127.0.0.1:59998` | Analytics base URL; the dispatcher POSTs to `<url>/v1/monitor/events`. Nothing to set. |
| `NOTIFY_MONITOR_KEY` | empty | **Secret.** Sent as `X-MM-Monitor-Key`; the same value goes into analytics `MONITOR_EVENT_KEYS`. Empty with the flag on: one ERROR at boot (`notify outbox: dispatcher not started`), no dispatcher, rows keep accumulating. Never logged. |

**Where rows are written.**

- **Billing** (`internal/billing/processor.go`), in the webhook's one transaction. `Handle` = `InsertBillingEvent` (own statement, the idempotency gate, unchanged) → `fetch` (Stripe `GetSubscription` with `schedule` and `customer` expanded, and the user lookup, **no transaction open**) → `Store.WithTx { LockUser (SELECT … FOR NO KEY UPDATE: serialises webhooks for one account without blocking inserts into tables that reference `mm_users(id)`) · AttributeBillingEvent · SetStripeCustomer · UpdateSubscriptionState · SetBillingCurrency · SetUserTier (tier + mm_tier_grants audit) · BillingTotals · InsertOutbox… · MarkBillingEvent(processed) }`. Any error rolls all of it back (no outbox row for an effect that did not happen), then a second small transaction writes `MarkBillingEvent(false, err)` plus a `billing_webhook_failed` row; Stripe retries. Analytics emits and the payment-failed email run only after the commit. The synthetic paths (`ApplyCheckout`, `Resync`, `ApplyRetained`, `ApplyPlanChange`) run the same transaction without the processed mark. If the binary starts before the migration has run (boot probe `to_regclass`), billing skips its outbox rows (counted, one ERROR at boot) rather than failing webhooks; restart after migrating.
- **Sign-up** (`telemetry.Store.UpsertUserWithOutbox`, from `POST /api/account/sync`): the upsert and, when it created the account, `SELECT count(*) FROM mm_users` and the row under a SAVEPOINT. A failed outbox write rolls back to the savepoint; the account still commits and the sync answers as before.
- **Contact** (`ContactHandler`): after a successful send (there is no business row). Honeypot, invalid and failed sends write nothing; an insert failure never changes the 202.

**Payloads** (no email, name, user id, Stripe id, message body or payment detail; `TestOutboxPayloadsHaveNoPII`):

| `type` | Payload fields | `test_mode` |
|---|---|---|
| `signup` | `tier`, `method` (`email\|google\|apple\|other\|unknown`), `platform` (`web\|android\|ios`, from a `MediaManipulator/…` User-Agent), `country` (ISO-2 from MaxMind then `CF-IPCountry`, `""` unknown), `total_users` | false |
| `subscription_created` | `plan` (`premium\|pro`), `interval`, `amount_cents` (price unit amount, 0 unknown), `currency` (`usd\|eur`, `""` unknown), `country` (Stripe Customer address country, `""` none), `active_subscribers`, `mrr_cents_usd`, `mrr_cents_eur` | `!livemode` |
| `plan_changed` | `from_plan`, `to_plan`, `interval`, `direction` (`up\|down`), `effective` (`now` when the tier changed in this event; `period_end` for a scheduled MM39 downgrade, one row per schedule + pending price) | `!livemode` |
| `subscription_cancelled` | `plan`, `interval`, `at_period_end` (true when a cancellation is first scheduled; false on the terminal transition), `active_subscribers` | `!livemode` |
| `payment_failed` | `plan`, `interval`, `attempt` (invoice `attempt_count`, 1 when absent), `grace_ends_at` (RFC 3339, now + `BILLING_GRACE_DAYS`) | `!livemode` |
| `billing_webhook_failed` | `stripe_event_type` (a handled type, else `other`), `error_class` (`stripe_fetch\|user_resolve\|db_write\|tier_write\|other`) | `!livemode` |
| `contact_submitted` | `topic` (`bug\|billing\|privacy\|press\|other`), `reference` (12 characters) | false |
| `review_submitted` | `rating` (1-5), `has_text`, `consent_public`, `locale`, `tool` (`""` = whole site), `tier` (`free\|premium\|pro`, at submit). Written by `PUT /api/reviews/me` **on create only** (never an edit), in the review's transaction under a savepoint (a failed insert keeps the review). No text, no name, no user or job id. Mirrored by the analytics monitor (MM150). Needs migration `20261129001_add_reviews` (widens the type CHECK). | false |
| `tool_feedback_received` | `kind` (`result\|general`), `verdict` (`up\|down\|failed` for a result; **for a general record the general kind `idea\|problem\|other`**, which the MM165 monitor reads for its "Feedback: Idea" title; the payload has no separate field), `tool` (the job's API tool id copied from the job row, `""` for general), `reasons_count` (how many chips, never which), `has_text`, `tier` (`anonymous\|free\|premium\|pro`; operator stored as pro). Written by `PUT /api/feedback/jobs/:jobId` on insert when the record has text or `verdict='failed'`, and on the first update that adds text; by `POST /api/feedback/general` always (a general record always has text). A quiet 👍 or a bare 👎 writes nothing. In the feedback transaction under a savepoint (a failed insert keeps the feedback). No text, no reasons, no email, no user, session or job id. Mirrored by the analytics monitor (MM165, rule `feedback.new`). Needs migration `20261201001_add_tool_feedback`. | false |

Synthetic billing events have no Stripe envelope; their `test_mode` comes from the secret key's prefix (`sk_live_`/`rk_live_` = live). **Totals** (`active_subscribers` = `mm_users` with a subscription id and status `active|trialing|past_due`; MRR = each at the configured `BILLING_PRICE_*_USD` numeral for its plan (from `tier`) and interval, yearly / 12, split by `billing_currency`, never summed) are read in the billing transaction after its own writes. They are the API's view and can differ slightly from the analytics billing summary (built from events; retention-offer prices and coupons are not visible here). AA20's milestone rules use these numbers; recaps use the panel's.

**Dispatcher** (`internal/notifyoutbox/dispatcher.go`): every 5 s, in one transaction, `SELECT … WHERE delivered_at IS NULL AND next_attempt_at <= now() ORDER BY next_attempt_at, created_at LIMIT 20 FOR UPDATE SKIP LOCKED`, then `POST` the batch (5 s timeout, `Content-Type: application/json`, `User-Agent: media-manipulator-api/notify-outbox`, `X-MM-Monitor-Key`). Body `{"events":[{"id","type","occurred_at","test_mode","payload"}]}`; `id` is the row uuid and the receiver's dedupe key (at-least-once). 2xx: `delivered_at = now()`. A **refusal** (4xx other than 408/429) of a batch of more than one row is resolved in the same pass, still holding the claim: the dispatcher resends the rows one at a time, marks each one the receiver accepts delivered, and backs off only the rows refused on their own; if a single resend hits a 5xx/408/429/timeout/network error, that row and every row not yet resent back off together. Any other failure (5xx, 408, 429, timeout, network, or a refused single-row batch): each row gets `attempts + 1`, `next_attempt_at = now() + 10 s, 30 s, 2 min, 10 min, then 1 h` and `last_error` = `http_<status>|timeout|network`. A refused row is retried for ever too, logged at ERROR (usually a wrong key or an event the receiver cannot parse). Failure logs are throttled to one per 10 minutes. Row ids: a Stripe webhook's rows are uuid v5 of the event id + type (a redelivered event inserts nothing new); the scheduled plan change's is uuid v5 of the schedule + pending price; sign-up, contact and synthetic billing rows are random. Rows are never deleted by the dispatcher; the cleanup purger's `notify_outbox` rule deletes **delivered** rows older than 30 days.

**Metrics.** `mm_notify_outbox_pending`, `mm_notify_outbox_oldest_seconds` (AA09 collector, 30 s, frozen on a DB error), `mm_notify_outbox_deliveries_total{outcome=delivered|retry}`, `mm_notify_outbox_write_failures_total{type}`, `mm_worker_last_success_timestamp_seconds{worker="notify_outbox"}` (after every pass with no transport or DB error, empty passes included) and `mm_worker_interval_seconds{worker="notify_outbox"}` = 5. With the flag off there is no `notify_outbox` worker series (absent = not running).

**Inspect (on the server, read-only):**

```sql
SELECT type, created_at, attempts, last_error FROM mm_notify_outbox WHERE delivered_at IS NULL ORDER BY created_at LIMIT 20;
```

**Replay.** Rows retry by themselves. To hurry them after fixing the receiver (this changes state; Mitch runs it): `UPDATE mm_notify_outbox SET next_attempt_at = now() WHERE delivered_at IS NULL;`. Re-sending a delivered row is harmless (the receiver dedupes on `id`): `UPDATE mm_notify_outbox SET delivered_at = NULL, next_attempt_at = now() WHERE id = '<uuid>';`.

### 4.23 Reviews and the admin group (MM149)

Reviews (`docs/design/REVIEWS.md`, ADR-0022): one live review per account, approved by hand, plus the server-side ask ladder. Needs migration `20261129001_add_reviews` (tables `mm_reviews`, `mm_review_prompt_state`; outbox type `review_submitted`). **`REVIEWS_ENABLED` stays unset until MM154 (legal copy) ships.** The `/api/admin` group is independent: it mounts whenever `API_ADMIN_EMAILS` is set, so the admin UI (MM152) works while collection is dark. The admin UI signs in to its own Firebase project, so set `API_ADMIN_FIREBASE_PROJECT_ID` too, or every panel call is a 404. Startup prints `reviews: enabled|disabled` and `api admin: enabled allowlisted_accounts=N|disabled` (a count, never the addresses).

| Variable | Default | Meaning |
|---|---|---|
| `REVIEWS_ENABLED` | `false` | Mounts `/api/reviews/*`. Off = every review route is the router's 404 and the UI hides every surface. Also reported as `reviews` by `GET /api/features` (MM190; the UI does not read it there yet). |
| `API_ADMIN_EMAILS` | empty | CSV of lowercase emails. **Empty = `/api/admin` does not mount.** A caller passes only with a verified Firebase email on the list; everyone else gets the router's own `404 page not found` (the `lab.Gate` posture). A review by a listed email (or an operator) is `is_staff` and never public. |
| `API_ADMIN_FIREBASE_PROJECT_ID` | empty | MM149 follow-up. The **dedicated admin Firebase project** the admin panel signs in to (the admin UI's `NEXT_PUBLIC_ADMIN_FB_PROJECT_ID`; a project id, not a secret). **Set:** `/api/admin` verifies the Bearer token itself against this project; the email must be on `API_ADMIN_EMAILS`, `email_verified` is **not** required (that project has no public sign-up, the same rule as the analytics service's admin auth), and a site-project token gets the 404. The `api_admin` bucket then counts per admin uid inside the group. **Unset** (or equal to `FIREBASE_PROJECT_ID`): the site project's principal, verified email required (anyone can create a site account). Verifying an ID token needs only the project id (aud/iss checks plus Google's public securetoken certs); no admin-project service account, no new secret — the SDK only needs the existing `GOOGLE_APPLICATION_CREDENTIALS` to construct the client. Startup prints `api admin: auth via the admin Firebase project` or `... via the site Firebase project`; an init failure logs one ERROR and the group answers 404 to everyone (fail closed). |
| `REVIEW_MIN_ACCOUNT_AGE_HOURS` | `48` | Qualification: account age. `0` turns the rule off. |
| `REVIEW_MIN_COMPLETED_JOBS` | `3` | Qualification: completed jobs (`mm_conversion_jobs.status='completed'` by `user_id`). |
| `REVIEW_MIN_DISTINCT_DAYS` | `2` | Qualification: distinct UTC days with a completed job. Waived for premium, pro (and operator). |
| `REVIEW_FAIL_COOLDOWN_MIN` | `60` | No automatic ask within this many minutes of a failed job (`reason: cooldown`). `0` off. |
| `REVIEW_PROMPT_LIFETIME_MAX` | `3` | Lifetime cap on automatic asks per account (`reason: capped`). Values below 1 mean 1. |
| `REVIEWS_MARQUEE_MIN` | `8` | Echoed as `marquee_min` in the admin summary (the UI owns the marquee threshold). |
| `REVIEWS_ME_PER_USER_PER_HOUR` | `10` | Bucket `reviews_me`: `PUT`/`DELETE /api/reviews/me`, per signed-in user. Operators exempt. |
| `REVIEWS_PROMPT_EVENTS_PER_USER_PER_HOUR` | `30` | Bucket `reviews_prompt`: `POST /api/reviews/prompt-events`, per user. |
| `API_ADMIN_PER_USER_PER_HOUR` | `1200` | Bucket `api_admin`: every `/api/admin/*` request (only while the group exists). |

**CORS:** `https://admin.media-manipulator.com` is allowed; the admin UI's dev server (`next dev`, `http://localhost:3000`) was already on the list.

**Ladder** (`mm_review_prompt_state`, `internal/reviews`): ignored `shown` +14 d, `not_now` +30 d, `abandoned` +30 d, `never` = opted out, a submit = never again; a `shown` within 12 h is a no-op (refresh, two tabs). `account` / `link` surfaces never count. Reviews are **not** in `mm_retained_objects`: the sweeper never touches them; account delete removes both tables' rows (`DeleteUserSettingsAndGrants`), the export lists `reviews.json`.

**Inspect (on the server, read-only):**

```sql
SELECT status, count(*) FROM mm_reviews WHERE deleted_at IS NULL GROUP BY status;
SELECT count(*) FILTER (WHERE opted_out), sum(shows) FROM mm_review_prompt_state;
```

### 4.24 Tool feedback (MM164)

Tool feedback (`docs/design/TOOL_FEEDBACK.md`, ADR-0023): a private 👍/👎 on one result (reasons and an optional note on 👎, failure reports with their own reasons), open to guests (keyed by `X-MM-Session-ID`), plus the general "Send feedback" box, read only in the admin inbox. Needs migration `20261201001_add_tool_feedback` (table `mm_tool_feedback`, doc `internal/migrations/docs/mm_tool_feedback.md`; outbox type `tool_feedback_received`). **`FEEDBACK_ENABLED` stays unset until MM154 (legal copy) ships.** Startup prints `feedback: enabled|disabled`.

| Variable | Default | Meaning |
|---|---|---|
| `FEEDBACK_ENABLED` | `false` | Mounts `/api/feedback/*` **and** `/api/admin/feedback*` (the latter also needs the `/api/admin` group, i.e. `API_ADMIN_EMAILS`, §4.23). Off = every feedback route is the router's 404, no feedback bucket runs, and the UI hides every surface. `GET /api/features` reports it as `feedback` (MM190), which is how the UI decides; a restart is needed for a change, and browsers may keep the old answer for up to 5 minutes (plus the tab's `sessionStorage`). |
| `FEEDBACK_PUT_PER_USER_PER_HOUR` | `60` | Bucket `feedback_put`: `PUT /api/feedback/jobs/:jobId`, per signed-in user, or per guest session. Operators exempt. Nothing to set. |
| `FEEDBACK_PUT_PER_IP_PER_HOUR` | `120` | Same bucket, per IP (guests). Nothing to set. |
| `FEEDBACK_GENERAL_PER_USER_PER_HOUR` | `5` | Bucket `feedback_general`: `POST /api/feedback/general`, per user or guest session. Nothing to set. |
| `FEEDBACK_GENERAL_PER_IP_PER_HOUR` | `10` | Same bucket, per IP. Nothing to set. |

**Ownership.** A job answer needs the caller to own the job, by the downloads' durable rule (`handlers/ownership.go`: the account; or, for a job with no account owner, the guest session), merged with the in-memory owner map so a job that has not reached Postgres still counts. Anyone else, a caller with no identity, a missing job and a Lab job all get `404 {"error":"Job not found"}`. `tool`, `mode`, `media_kind`, `job_status`, `job_error_code` (the `analyticsemit.ErrorType` class, never the raw message), `duration_ms` and the input size bucket are copied by the server (in-memory job first, then `mm_conversion_jobs` + the input `mm_media_assets` row); body fields with those names are ignored. `verdict='failed'` needs a failed job, `up`/`down` a completed one (`422 verdict_mismatch`). The honeypot `website` answers like a save and stores nothing.

**Retention.** Not ledgered. Purge rule `tool_feedback_text` (hourly, 5,000 rows per statement, dry-run follows `RETENTION_SWEEP_DRY_RUN`) nulls `body`, `reply_email` and `session_id` after 2 years. Account deletion anonymises the author's rows (`user_id`, `body`, `reply_email` cleared). The export lists them as `feedback.json` (inbox status and admin note are internal and not exported).

**Inspect (on the server, read-only):**

```sql
SELECT kind, verdict, count(*) FROM mm_tool_feedback WHERE created_at > now() - interval '7 days' GROUP BY 1, 2;
SELECT status, count(*) FROM mm_tool_feedback GROUP BY status;
```

### 4.25 AI app connector (MM208, MM209)

Outside AI apps (Claude, ChatGPT) sign in to a user's account through OAuth and then read and edit the project open in that user's Darkroom tab through a remote MCP server (`docs/design/DARKROOM_AGENT_MCP.md` in the private docs repo). It replaces the MM184 spike (`MCP_SPIKE_*` and `/api/mcp-spike/*` are gone). Package `internal/connector`: the authorization server is `github.com/luikyv/go-oidc` v0.25.0 (OpenID-certified; PKCE S256 required, the `iss` response parameter, resource indicators, refresh token rotation, token revocation), the MCP server is the official Go MCP SDK (`github.com/modelcontextprotocol/go-sdk`, stateless Streamable HTTP). Startup logs `connector: ENABLED address=... public=...` when it mounts.

**Deploy first:** run migration `20261210001_add_connector` (`go run ./internal/migrations up`) BEFORE the new binary starts; it adds the four `mm_connector_*` tables and the `connector_calls` usage metric and deletes nothing. Until it runs, the purger logs a warning an hour for each `connector_*` rule and `MCP_ENABLED=true` fails on the first sign-in.

**Connector address:** `PUBLIC_API_BASE_URL` + `/mcp` (production: `https://api.media-manipulator.com/mcp`). That address is all a user pastes into the AI app; the app discovers the rest.

| Variable | Default | Meaning |
|---|---|---|
| `MCP_ENABLED` | `false` | Mounts the connector. Off = every route below is the router's 404. Needs the database (no DB = stays off). |
| `MCP_PUBLIC` | `false` | `false` = operators only (`OPERATOR_EMAILS`, re-checked on every request including each MCP call): anyone else gets 404 from `/api/connector/*` and from `/mcp` even with a valid token. `true` = any signed-in account, the public beta (MM209): `/api/features` then reports `connector: true`, so Darkroom shows "Connect an AI app" (beta) and the pricing page shows the daily AI app calls row. **Do not set it until MM208's Privacy Policy and Terms text has merged and deployed.** |
| `MCP_CALLS_PER_MINUTE` | `20` | Tool calls per connected app (per grant) per minute, in Redis with an in-memory floor. Nothing to set. |
| `MCP_RESULT_TIMEOUT_SECONDS` | `15` | How long a tool call waits for the linked tab's answer. Nothing to set. |
| `MCP_EXTRA_ORIGINS` | empty | CSV of extra browser `Origin` values `/mcp` accepts besides `https://claude.ai`, `https://claude.com`, `https://chatgpt.com`, `https://chat.openai.com` (no `Origin` = accepted). Nothing to set. |
| `MCP_CLIENT_HOSTS` | `claude.ai,claude.com,chatgpt.com` | Hosts whose client ID metadata documents the server will fetch. Any other `client_id` is refused, so the server never fetches an address an outsider chose. Nothing to set. |
| `MCP_ACCESS_TOKEN_SECONDS` | `900` | Access token lifetime. Nothing to set. |
| `MCP_REFRESH_TOKEN_DAYS` | `30` | Refresh token lifetime; each use replaces it. Nothing to set. |
| `MCP_CONSENT_URL` | `https://media-manipulator.com/connect/authorize` | The site's consent page; `?session=<id>` is added. Nothing to set. |
| `TIER_FREE_CONNECTOR_CALLS_PER_DAY` | `20` | Daily tool calls, free accounts (`connectorCallsPerDay` in `/api/tiers`). Guests are always 0. Mitch confirmed 0/20/200/600 on 2026-12-09. `-1` = unlimited. |
| `TIER_PREMIUM_CONNECTOR_CALLS_PER_DAY` | `200` | Same, Premium. |
| `TIER_PRO_CONNECTOR_CALLS_PER_DAY` | `600` | Same, Pro. Operators are unlimited. |

**Routes (root of the API host, outside `/api`):**

| Method | Path | Purpose |
|---|---|---|
| GET | `/.well-known/oauth-protected-resource`, `/.well-known/oauth-protected-resource/mcp` | Protected resource metadata (RFC 9728): resource `…/mcp`, the one authorization server, the three scopes. |
| GET | `/.well-known/oauth-authorization-server` | Authorization server metadata (RFC 8414): `client_id_metadata_document_supported: true`, `token_endpoint_auth_methods_supported: ["none"]`, PKCE `S256`, no `registration_endpoint`. |
| GET/POST | `/connect/authorize`, `/connect/authorize/{session}` | Starts sign-in (validates client, redirect, PKCE, resource), sets an HttpOnly binding cookie and redirects to the site's consent page; `/{session}?approval=` finishes it. Gin's log, the request log and `mm_api_requests` see `/connect/authorize/redacted`. |
| POST | `/connect/token` | Code exchange and refresh (rotation; a reused code revokes the grant). |
| POST | `/connect/revoke` | Token revocation (RFC 7009). |
| POST/GET/DELETE | `/mcp` | The MCP endpoint. Bearer access token in the `Authorization` header only; 401 with `WWW-Authenticate: Bearer resource_metadata=…` starts sign-in. Own `Origin` rule (403 for an unknown one); skips the site's browser CORS allowlist. |

Site routes (Firebase token, all 404 to non-operators while `MCP_PUBLIC` is false): `GET|POST /api/connector/consent` (the consent page's data and the Allow/Deny answer; the answer returns the one-time finish address), `GET /api/connector/grants` and `DELETE /api/connector/grants/:id` (Account → Connected apps), `GET /api/connector/status` (`{enabled, public, address, connectedApps, links}`), `GET /api/connector/link?projectId=` (the tab's SSE stream: `linked`, `read` (view `project` or `transcript`), `edits`, `plan`, `replaced`, `stopped`; the project's name for `list_projects` comes in the `X-MM-Project-Name` header, never the query), `POST /api/connector/result` (the tab's answer), `POST /api/connector/stop {linkId}` (MM209: the banner's Stop; the link ends at once, and every tool answers "the user pressed Stop" until a tab links again).

**Tools (MM209):** 25, grouped by what a person asks for. Read: `get_project`, `get_transcript`, `list_projects` (only the projects open in the user's tabs). Cut: `split`, `trim`, `move_clip`, `delete_clip`, `cut_range` (`ripple_delete_range`). Look: `grade`, `apply_look`, `set_transition`. Frame: `set_transform`, `set_keyframes`, `set_canvas`. Text: `add_title`, `set_caption_style`, `set_caption_words`. Time: `set_speed`, `freeze_frame`. Sound: `audio_preset`, `set_volume`, `set_ducking`. Marker: `add_marker`. Build: `add_clip` (MM210). Plan: `propose_plan` (numbered steps in the tab's banner; changes nothing). Each edit tool takes `{edits: [1..24 ops of its one kind], summary?}`; its schema is generated at start-up from `internal/assistant/ops/schema/studio.json` (`internal/connector/toolspec.go`), so a new op with no tool fails `TestToolListMatchesOpSchema`. One call = one edits command = one undo step in the tab, labelled with the app's name and the summary. No tool generates captions, voiceover or audio, exports, starts any job, deletes a project or touches the account; those answer with the Darkroom button the user should press. With no tab open every tool answers "Open the project in Darkroom first".

**Client registration:** client ID metadata documents only (the MCP spec's SHOULD; Claude and ChatGPT both use one when the metadata advertises it). The document is fetched over HTTPS from an allowed host, no redirects, 16 KiB cap, private and loopback addresses refused, its `client_id` must equal its URL, cached 10 minutes. Dynamic client registration is not offered (deprecated in the spec).

**Tokens:** opaque; only SHA-256 hashes are stored (`mm_connector_tokens`, `mm_connector_grants`). A connector token is refused on `/api/*` (Firebase only) and a Firebase token is refused on `/mcp`. The token signing key go-oidc requires is generated per process (opaque tokens do not use it), so nothing to set.

**Limits:** daily calls per account (metric `connector_calls` in `mm_usage_counters`, fails closed if the ledger errors, refunded when the tab never answered) plus the per-grant minute window. An AI app's edits never spend Medi's turns.

**Tables** (migration `20261210001_add_connector`): `mm_connector_sessions`, `mm_connector_grants`, `mm_connector_tokens`, `mm_connector_calls` (tool, outcome, op count, duration; no project content). Retention purge: calls after 30 days; expired tokens and sessions after a day; revoked, expired or never-finished grants. Account deletion cascades every row; the account export lists connected apps in `connected-apps.json` (no tokens).

**nginx / Cloudflare:** `/.well-known/oauth-*`, `/connect/*` and `/mcp` sit at the root of the API host, outside `/api`. After deploying, `curl -sS https://api.media-manipulator.com/.well-known/oauth-protected-resource` must return JSON from the API; if nginx answers with its own 404 page, add those three prefixes to the API host's proxy (same upstream and headers as `/api/`). Cloudflare must not cache them.

**More than one API process breaks the tab link:** the tab's SSE link and the AI app's MCP call must reach the same process (the link registry is in memory; MM209 kept it there because the API runs one process, RUNBOOK §2; moving it to Redis pub/sub, design §5, is a follow-up before a second process). Sign-in, tokens and grants are in Postgres and survive restarts; a restart only drops open tab links (and a Stop: the tab relinks only when the user presses "Let AI apps work here again").

**Turn off:** unset `MCP_ENABLED` and restart (grants stay in the database and work again when it is turned back on). **Disconnect one app for a user:** Account → Connected apps, or `UPDATE mm_connector_grants SET revoked_at = now() WHERE id = '<grant>'` plus `DELETE FROM mm_connector_tokens WHERE grant_id = '<grant>'`.

**Inspect (on the server, read-only):**

```sql
SELECT app, count(*) FILTER (WHERE revoked_at IS NULL) AS live, count(*) FROM mm_connector_grants WHERE connected_at IS NOT NULL GROUP BY app;
SELECT tool, outcome, count(*) FROM mm_connector_calls WHERE created_at > now() - interval '1 day' GROUP BY 1, 2;
```

### 4.26 App waitlist (MM180)

A visitor leaves an email address on the home page or in the footer and gets **one** email when the Media Manipulator app is available for the platform they ticked (Android, iPhone). Not a newsletter. Double opt-in. Package `internal/waitlist` (pure rules), `internal/telemetry/waitlist_store.go`, `internal/handlers/waitlist.go`. Needs migration `20261210002_add_app_waitlist` (table `mm_app_waitlist`, doc `internal/migrations/docs/mm_app_waitlist.md`). No switch: the routes mount always and the UI's legal text ships with the form. It uses the existing `EMAIL_*` values (§4.14); with email off `POST /api/waitlist` answers `503 waitlist_unavailable` and the UI shows "try later".

| Variable | Default | Meaning |
|---|---|---|
| `WAITLIST_PER_SESSION_PER_HOUR` | `3` | Bucket `waitlist`: `POST /api/waitlist`, per `X-MM-Session-ID` (or signed-in user). Operators exempt. Nothing to set. |
| `WAITLIST_PER_IP_PER_HOUR` | `10` | Same bucket, per IP. The dial to turn if the form is abused. Nothing to set. |
| `PUBLIC_API_BASE_URL` | `https://api.media-manipulator.com` | Prefix of the confirm and unsubscribe links in the email (they hit this API). Nothing to set. |
| `EMAIL_PUBLIC_BASE_URL` | the site | Where those links land (`/<lang>/?waitlist=confirmed\|expired\|removed\|unknown`). Nothing to set. |

**Routes.** `POST /api/waitlist {email, platforms: ["android","ios"], locale, source: home|footer, website}` answers `202 {"status":"accepted"}` for every plausible address (new, repeated, already confirmed, honeypot), so the answer never tells whether an address is listed; `400 invalid_waitlist {field: email|platforms|body}`; `503 waitlist_unavailable`; `502 waitlist_send_failed` (Resend refused; the new row is rolled back). A repeat for an **unconfirmed** address adds the new boxes and resends at most every 10 minutes, 3 emails in all, with fresh tokens (older links stop working); a **confirmed** address is never changed and gets no mail. `GET /api/waitlist/confirm?token=&lang=` confirms (303 to the site). `GET /api/waitlist/unsubscribe?token=&lang=` **deletes the row** (303); `POST` of the same URL is the mail client's one-click unsubscribe (RFC 8058, `List-Unsubscribe-Post`), always 200. `GET /api/admin/waitlist/summary` (admin group, §4.23): `{total, confirmed, unconfirmed, platforms: {android: {confirmed, unconfirmed}, ios: {…}}, sources: {home, footer}}`, never an address.

**Privacy.** The address is lower-cased, never logged, never sent to analytics. Only SHA-256 hashes of the 256-bit tokens are stored. gin's stdout request line skips the confirm and unsubscribe paths (their query string holds the token); `mm_api_requests` stores only a hash of any query string. The responses set `Referrer-Policy: no-referrer`.

**Retention.** Not ledgered. Purge rule `app_waitlist_unconfirmed` deletes a row nobody confirmed 7 days after its last confirmation email; `app_waitlist_expired` deletes every row 24 months after it was added. Unsubscribe deletes at once. Account deletion (step `settings`) deletes the row holding the account's email. The export lists it as `waitlist.json` when the account's email is verified. Sending the launch email (and deleting each row it reaches) is a later ticket.

**Inspect (on the server, read-only):**

```sql
SELECT confirmed_at IS NOT NULL AS confirmed, android, ios, count(*) FROM mm_app_waitlist GROUP BY 1, 2, 3;
```

## 5. HTTP API surface

All routes live under `/api/` except `/healthz` and the MM208 connector's root paths (`/.well-known/oauth-*`, `/connect/*`, `/mcp`; §4.25).

| Method | Path | Purpose | Long-running? |
| --- | --- | --- | --- |
| GET | `/healthz` | Process liveness. | No |
| GET | `/api/health` | Same, namespaced under `/api`. | No |
| GET | `/api/system/health` | MM34 status-page feed: `{status healthy/degraded/down, service, version, uptimeSeconds, checks{database, redis (omitted if unconfigured), storage: ok/fail}, queue{gpuEnabled, running, waiting}}`. 200 for healthy/degraded, 503 for down (body still valid). down = DB ping fails; degraded = Redis ping or output-dir write fails. 1 s probe timeouts, 5 s cache, no error strings/hosts/paths. Public, never quota-charged. | No |
| GET | `/api/stats/public` | MM145 public jobs counter (site footer + `/sign-up`): `{"jobsCompleted": <int64>, "asOf": "<RFC3339 UTC>"}`, `Cache-Control: public, max-age=30`. Counts `mm_conversion_jobs WHERE status='completed'` (already includes studio_export, photo_export, voice_tts, captions…; operator rows included) **+** all `vector_exports` (Motion, server-counted, never a job) in one query; `studio_exports` is deliberately not added (its renders are already jobs). 30 s in-process cache, single-flight; on a DB error the last good value is served (its `asOf` stays the time it was read); no value yet or telemetry DB disabled → `503 {"error":"stats_unavailable"}` (`no-store`). Public, never quota-charged, not in a route bucket (GlobalIPRPS applies). No per-tool breakdown. | No |
| GET | `/api/features` | MM190 public feature switches: `{"reviews": <bool>, "feedback": <bool>, "stems6": <bool>, "speakers": <bool>, "connector": <bool>, "voices": <bool>}` (`stems6` MM201; `speakers` MM200; `connector` MM209: `MCP_PUBLIC` on and the connector mounted; `voices` MM207: `VOICES_ENABLED` with a `VOICES_URL`, the configuration rather than mm-voices' live health), always mounted, always `200`, `Cache-Control: public, max-age=300`. Read once at startup from the same handlers that mount `/api/reviews/*` (`REVIEWS_ENABLED`) and `/api/feedback/*` (`FEEDBACK_ENABLED`), so it never says on for an unmounted route. No auth, no session, nothing per caller; never quota-charged, not in a route bucket (GlobalIPRPS applies). The UI asks it whether to offer "Send feedback" (it replaced the old `GET /api/feedback/jobs/feedback-probe`, whose expected 404 showed in every tab's console); an API without it answers 404 and the UI falls back to the old probe. A new switch is a new field. | No |
| GET | `/api/reviews/me` | MM149 (only when `REVIEWS_ENABLED`). Signed in. `200 {review: Review\|null, prompt: {eligible, reason: ok\|not_qualified\|cooldown\|opted_out\|capped\|has_review\|unverified, next_eligible_at}, qualification: {completed_jobs, distinct_days, account_age_hours}}`, `no-store`. `401 sign_in_required`; `503 reviews_unavailable` without a DB. | No |
| PUT | `/api/reviews/me` | MM149. Signed in, verified email. Body `{rating 1-5, body? (normalised: trim, whitespace collapsed, HTML/control stripped; 20-500 chars when present), tool?, job_id?, display_mode name_initial\|first_name\|anonymous, role? (≤ 40), consent_public, locale, source result\|studio_export\|photo_export\|vector_export\|account\|link}` → `200 Review`. Create or edit (an edit returns status to pending/private, clears featured, keeps `tier_at_submit`). `status` = `private` without consent or body, else `pending`. Sets prompt `last_action=submitted`; writes outbox `review_submitted` on create only. `403 review_requires_verified_email` / `403 review_requires_usage` (0 completed jobs); `422 invalid_review {field}`. Bucket `reviews_me` (10/h/user). | No |
| DELETE | `/api/reviews/me` | MM149. Signed in. Soft delete, `204`, idempotent. Bucket `reviews_me`. | No |
| POST | `/api/reviews/prompt-events` | MM149. Signed in. `{action: shown\|not_now\|never\|abandoned, surface, job_id?}` → `204`; applies the ladder (RUNBOOK §4.23); `shown` within 12 h is ignored. `422 invalid_prompt_event {field}`. Bucket `reviews_prompt` (30/h/user). | No |
| GET | `/api/reviews/featured` | MM149. Public. `?locale=&limit=` (default 24, max 48) → `{reviews: PublicReview[], total_featured}`; only approved + featured + not staff + live; viewer locale first, then `featured_rank`, then `moderated_at DESC`. `Cache-Control: public, s-maxage=300`. `PublicReview` = `{id, rating, body, locale, tool, display_name, role, tier, created_at}` (no user id, email, job id or tier source). | No |
| GET | `/api/admin/reviews` | MM149 admin (email on `API_ADMIN_EMAILS` with an admin-project token when `API_ADMIN_FIREBASE_PROJECT_ID` is set, else a verified site-project email; everyone else 404, §4.23). `?status=&rating=&featured=&cursor=&limit=` (default 50, max 100) → `{reviews: AdminReview[] (with author {email, tier_now, completed_jobs, signup_at}), next_cursor}`; keyset on `(created_at, id) DESC`, opaque cursor. Bucket `api_admin`. | No |
| PATCH | `/api/admin/reviews/:id` | MM149 admin. `{status? pending\|approved\|rejected, reject_reason? spam\|personal_info\|off_topic\|abusive\|duplicate\|other, featured?, featured_rank? int\|null, locale?}` → `200 AdminReview` (author null), stamps `moderated_by/at`. `422 featured_requires_approved` / `reject_reason_required` / `not_publishable` (private feedback) / `invalid_status` / `invalid_patch {field}`; `404 review_not_found`. | No |
| GET | `/api/admin/reviews/summary` | MM149 admin. `{counts_by_status {pending, approved, rejected, private}, featured, marquee_min, rating_histogram {"1".."5"} (approved+pending+private, non-staff), avg_rating_all (same set, null when empty), prompt_state {shown_total, opted_out, capped}}`. | No |
| PUT | `/api/feedback/jobs/:jobId` | MM164 (only when `FEEDBACK_ENABLED`). Optional auth: an account, or a guest by `X-MM-Session-ID`. Body `{verdict up\|down\|failed, reasons? (closed set per verdict: down `quality, not_expected, too_slow, wrong_settings, other, artifacts, audio_artifacts, inaccurate_text, export_mismatch`; failed `failed_on_file, too_long, unhelpful_error, other`; up none), body? (normalised like reviews, ≤ 1000), reply_email? (guests only; ignored when signed in), surface result\|studio_export\|photo_export\|vector_export\|failed, locale, website (honeypot)}` → `200 Feedback {id, kind, job_id, verdict, reasons, body, reply_email, tool, surface, locale, created_at, updated_at}`. One record per job and viewer, upserted: an omitted `reasons`/`body`/`reply_email` keeps the stored value (reasons reset when the verdict changes), a sent one replaces it (`""`/`[]` clears). Job facts copied by the server (§4.24). `404` not the caller's job; `422 invalid_feedback {field}`; `422 verdict_mismatch {job_status}`. Writes outbox `tool_feedback_received` for text or failed. Bucket `feedback_put` (60/h user or session, 120/h IP). | No |
| GET | `/api/feedback/jobs/:jobId` | MM164. Optional auth (as PUT). `200 {feedback: Feedback\|null}` (a reopened result shows the saved vote), `no-store`; `404` not the caller's job. Not rate-limited beyond the global RPS guard. | No |
| POST | `/api/feedback/general` | MM164. Optional auth. Body `{general_kind idea\|problem\|other, body (10-1000 after normalisation), reply_email? (guests only), page_path (site path; query and fragment dropped; ≤ 200), locale, surface? footer (default)\|account, website (honeypot)}` → `201 {id}`. `422 invalid_feedback {field}`. Always writes outbox `tool_feedback_received` (general kind in `verdict`). Bucket `feedback_general` (5/h user or session, 10/h IP). | No |
| GET | `/api/admin/feedback` | MM164 admin (the §4.23 gate; only when `FEEDBACK_ENABLED`). `?kind=&verdict=&tool=&reason=&status=&since= (RFC 3339 or YYYY-MM-DD)&has_text=&cursor=&limit=` (default 50, max 100) → `{feedback: AdminFeedback[], next_cursor}`; `AdminFeedback` = every column (`id, kind, verdict, general_kind, reasons, body, reply_email, job_id, tool, mode, media_kind, job_status, job_error_code, duration_ms, input_size_bucket, page_path, surface, user_id, is_guest, tier, locale, status, admin_note, has_link, created_at, updated_at`) plus `author_email` (signed-in authors, else null). Keyset on `(created_at, id) DESC`. `400 invalid_query {field}`. Bucket `api_admin`. | No |
| PATCH | `/api/admin/feedback/:id` | MM164 admin. `{status? new\|read\|actioned\|archived, admin_note? string\|null (≤ 2000, normalised)}` → `200 AdminFeedback` (`author_email` null). `404 feedback_not_found`; `422 invalid_patch {field}`. | No |
| GET | `/api/admin/feedback/summary` | MM164 admin. `?days=7\|30\|90` (default 7) → `{days, from, to, tools: [{tool, up, down, failed_reported, down_rate, prev_down_rate, top_reasons: [{reason, count}] (≤ 3), jobs_completed}], totals: {up, down, failed_reported, down_rate, prev_down_rate, jobs_completed, general}, new_by_kind: {result, general}}`. `down_rate = down / (up + down)` (null with no vote; failure reports counted apart); the previous period is the `days` before `from`; `jobs_completed` = the period's completed `mm_conversion_jobs` of that tool (response rate = answers ÷ jobs_completed). Tools with a result answer in the period, sorted by id. `new_by_kind` counts every record still `new`. | No |
| POST | `/api/waitlist` | MM180. Public. `{email, platforms, locale, source, website}`; always `202` for a plausible address (§4.26); `400 invalid_waitlist`; `503`/`502`. `waitlist` bucket. Never quota-charged. | No (sync, ≤ 15 s) |
| GET, POST | `/api/waitlist/confirm`, `/api/waitlist/unsubscribe` | MM180. Public token links from the confirmation email (§4.26): confirm, or delete the row. GET answers 303 to the site; POST unsubscribe is one-click (200). | No |
| POST | `/api/contact` | MM85. Public. JSON `{name (1-100), email (bare address), subject (bug\|billing\|privacy\|press\|other), message (1-2000 chars), website?}`. `website` is a honeypot: filled → `202` with a reference and nothing sent. Valid → mails `CONTACT_TO` (Reply-To the visitor), `202 {reference}` (12 chars, also in the email subject). `400 {error:"invalid_contact", field}`; `503 contact_unavailable` when email is off; `502 contact_send_failed` when Resend refuses. `contact` bucket (`CONTACT_PER_SESSION_PER_HOUR` 3, `CONTACT_PER_IP_PER_HOUR` 10; operators exempt). Never quota-charged, no DB row. | No (sync, ≤ 15 s) |
| POST | `/api/metadata/inspect` | Inspect a file's metadata with exiftool/ffprobe (no job created). | No (sync, each tool capped at 20 s) |
| POST | `/api/upload` | Multipart upload + conversion. Returns `{jobId}`. Spends one `ai_ops` for a model-run AI operation or a transcription, otherwise one `ops` (MM90, §4.11). | Yes (goroutine) |
| POST | `/api/video-upload/presign` | Presigned S3 PUT URL for the UI to upload a video directly. | No |
| POST | `/api/video-upload/complete` | Tells the API "the S3 upload finished, do something with it". Used by the convert/transcribe flows. Same one-allowance rule as `/api/upload` (MM90). | Yes |
| POST | `/api/ai/faces/detect` | Detect faces and store the boxes for the next conversion. | No |
| POST | `/api/video-transcode/probe` | ffprobe an uploaded S3 video and return the rung selector data. | No |
| POST | `/api/video-transcode/start` | Kick off an HLS or DASH transcode job against an S3 key. Returns `{jobId, probe, selectedRungs}`. | Yes |
| GET | `/api/video-transcode/capabilities` | Report ffmpeg encoder availability + Ollama reachability + caption language catalog. | No |
| GET | `/api/video-restore/capabilities` | AI Video Restoration limits for the caller's plan (MM236: `maxClipSeconds`, `maxFrames`, `aiJobSeconds`, `chunkFrames`, `long`) + per-model availability (stat checks on configured paths). `Cache-Control: private`. | No |
| POST | `/api/video-restore/start` | Kick off a restoration job against an uploaded S3 key: `mode` `compare` (default, up to six models) or `long` (MM236, one model, plans with `restoreLongSeconds`). Charges one `ai_ops` per started `RESTORE_AI_JOB_SECONDS`, all or nothing. Returns 202 `{jobId}`. | Yes (goroutine, queued behind `RESTORE_MAX_CONCURRENT_JOBS`, long runs behind `RESTORE_LONG_MAX_CONCURRENT_JOBS`) |
| GET | `/api/image-restore/capabilities` | AI Image Restoration limits + per-model availability (stat checks on configured paths/flags). | No |
| POST | `/api/image-restore/start` | Multipart (`image` + `options` JSON) → multi-model image restoration job. Returns 202 `{jobId}`. | Yes (goroutine, queued behind `IMAGE_RESTORE_MAX_CONCURRENT_JOBS`) |
| GET | `/api/image-restore/:jobId/results` | Manifest-derived results listing for a completed image-restore job (no fs paths). | No |
| GET | `/api/image-restore/:jobId/result/:resultId` | Stream one result PNG inline (id resolved from the manifest only). | No |
| GET | `/api/video-restore/:jobId/results` | Listing for a completed restore job: `{jobId, original, models[]}` (failed models carry no `fileName`). | No |
| GET | `/api/video-restore/:jobId/result/:name` | Stream one kept MP4 inline with range; `:name` is `original` or a completed model id from the manifest only. Accepts `?sid=`. | No |
| GET | `/api/job/:jobId` | Poll a job's full JSON state. `queueWaitMs` (ms, MM33) is the total time the job parked in the shared GPU scheduler (`GPUScheduler.AcquireTimed`, enqueue to acquire, summed across GPU stages); omitted when the job never queued (also on the SSE status). | No |
| GET | `/api/job/:jobId/events` | SSE event stream of job state changes. Closes on completed/failed. | Yes (open connection) |
| GET | `/api/download/:jobId` | Stream the converted output file for jobs that produced one locally (image/audio/video convert + transcribe). | No |
| POST | `/api/download/:jobId/link` | MM80. Owner only (MM05 header rules: owner `X-MM-Session-ID`, signed-in owner or operator; `?sid=` NOT accepted). Optional body `{fileName}` (save-as name, sanitized). Same lookup as `/download` (404 stranger/missing, 400 not completed, 404 file gone). `200 {url,absoluteUrl,expiresAt,sizeBytes,fileName}`; `url` is `/api/download/:jobId?token=<sealed>`, `absoluteUrl` (MA08) is `PUBLIC_API_BASE_URL` + that (the MM81 `/api/download/:jobId/mp3` ready response carries it too), valid `DOWNLOAD_LINK_TTL_SECONDS` (300). Never charges quota (download of finished work). | No |
| POST | `/api/download/:jobId/mp3` | MM81. "Download as MP3" of a **WAV** result (400 otherwise). Owner only (same lookup and rules as `/link`). First call starts one ffmpeg MP3 320k encode of the finished file into `OUTPUT_DIR/<jobId>/derived.mp3` → `202 {status:"processing"}`; once cached → `200 {status:"ready",url,expiresAt,sizeBytes,fileName}` where `url` is a signed `/api/download/:jobId?token=` whose sealed claims carry `Variant:"mp3"` (serves `derived.mp3` as `<name>.mp3`). Never charges quota (no `ai_ops`); bucket `result_mp3`. | No |
| GET | `/api/download/:jobId/mp3` | MM81. Status poll for the above, owner only: `{status:"none"|"processing"|"failed"|"ready",...}` (ready carries a fresh signed link). Never starts an encode; not rate-bucketed. | No |
| GET | `/api/download/:jobId?token=` | MM80. The token alone authorizes (identical 404 for expired/tampered/other-job tokens, even with owner headers). Attachment, real `Content-Length`, Range `206`/`416`, `Cache-Control: private, no-store`, `Referrer-Policy: no-referrer`, `X-Accel-Buffering: no`. Lets the browser's download manager fetch huge results (no JS buffering). | No |
| GET | `/api/result/:jobId` | Same file as `/download`, served inline with its sniffed MIME and HTTP range (`206`/`416`); unsafe types fall back to an octet-stream attachment. Accepts `?sid=`. | No |
| POST | `/api/jobs/:jobId/share` | MM32. Owner only (MM24 strict check). Body optional `{ttlHours}` (>=1, clamped to 168 and to the remaining retention of the job result files; default 72). `201 {token,url,expiresAt}`; the plaintext token is shown once, only its SHA-256 is stored. `422 share_not_allowed` (metadata report, Darkroom, unknown kind), `409 result_unavailable` / `share_limit` (5 live links). | Owner |
| DELETE | `/api/jobs/:jobId/share` | MM32. Owner only. Revokes every live link. `200 {revoked:N}`. | Owner |
| GET | `/api/share/:token` | MM32. Public. Sanitized descriptor `{kind,fileName,sizeBytes,mime,tool,expiresAt,downloadUrl,thumbnailUrl?}`; 404 (identical body) for unknown, expired, revoked or deleted. Increments `view_count`. Rate limit `RATE_LIMIT_SHARE_PER_IP_PER_HOUR` (1200) per IP. | No |
| GET | `/api/share/:token/file` | MM32. Public. Same serving code as `/api/result` (ranges, nosniff, unsafe types as attachments); `?download=1` forces an attachment. | No |
| GET | `/api/transcript/:jobId` | Serve the `transcribe_result.json` for a transcribe job. | No |
| GET | `/api/analysis/:jobId` | Serve the `analysis.json` (transcript summary + safety review) for a transcribe job. | No |
| GET | `/api/summarize/capabilities` | MM74. `{enabled, vlmModel, summaryModel, deepModel?, deep, deepTiers[], maxFramesByTier{anonymous,free,premium,pro}, outputLanguages[]}`. `enabled` = `SUMMARY_ENABLED` and the `OLLAMA_URL` daemon answers `/api/tags`; `deep` = deep configured and its daemon answers. Public, never charged. Section 7.14. | No |
| POST | `/api/summarize/start` | MM74. Multipart `file` + `options` JSON, or JSON `{s3Key, fileName, fileSizeBytes, options}` after `/api/video-upload/presign`. `options {outputLanguage: auto\|<locale>, depth: standard\|deep}`. 202 `{jobId}`. `ai_ops`; 403 `signin_required` (anonymous) or `summary_not_in_plan` (signed-in tier with a 0 budget) before the charge; 503 `summary_unavailable`; 400 `invalid_options`/`invalid_output_language`/`invalid_depth`/`no_file`/`invalid_s3_key`/`upload_not_found`; 413 `file_too_large` or `{error, reason: video_duration\|audio_duration\|...}`; 422 `unreadable_media`/`no_audio_or_video` (all refunded). Route bucket `summarize_start`. | Yes (queued, `SUMMARY_WORKERS`) |
| GET | `/api/summarize/:jobId/result?format=md\|json` | MM74. `summary.md` (`text/markdown; charset=utf-8`, default) or `summary.json` (`application/json; charset=utf-8`), inline, `nosniff`. Owner only, same helper as `/transcript/:jobId` (stranger: 404 `{"error":"Job not found"}`). 409 `not_ready` until completed; 400 `invalid_format`. | No |
| GET | `/api/tiers` | Public tier matrix: `tiers[]` (anonymous, free, premium, pro; limits per tier), `premiumPurchasable`, `proPurchasable`, MM69 `defaultCurrency` (`usd\|eur`, from the caller's country) and `prices: {usd: {premiumMonthly, premiumYearly, proMonthly, proYearly}, eur: {...}}` (identical numerals). Deprecated, kept one release: `premiumPriceUSD`, `premiumPriceYearlyUSD`, `proPriceUSD`, `proPriceYearlyUSD`. `Cache-Control: private, max-age=300` (MM69; was public). | No |
| GET | `/api/vector/projects` | MM43 Motion. Firebase account required (401 otherwise). `{projects:[{id,name,revision,thumbnailKey?,documentBytes,createdAt,updatedAt}]}`, newest first; never carries `document`. | No |
| POST | `/api/vector/projects` | MM43. Account required. `{name?, document}` (VectorDoc v1, sanitized; 422 `vector_doc_invalid {code,path,message}`, 413 `vector_doc_too_large`). `201` project with `document`, `revision:1`. 403 `vector_projects_limit {limit,used,upgradePath}` at the tier cap (counted inside the insert transaction). Ledgered as `vector_project`. | No |
| GET | `/api/vector/projects/:id` | MM43. Owner only (strict, DB-backed; a stranger or an ownerless row gets the same 404). Project with `document`. | No |
| PUT | `/api/vector/projects/:id` | MM43. Owner only. Header `If-Match: <revision>` (also `"n"` / `W/"n"`); missing 428 `if_match_required`, non-integer 400. Body `{name?, document?, thumbnailKey?}` (`thumbnailKey` must be the caller's own `vector/<uid>/<id>/thumb.png`, `""` clears; else 400). 200 project with `revision+1`; stale 409 `{"error":"revision_conflict","currentRevision":n,"updatedAt":"RFC3339Nano"}` (Studio's keys). | No |
| DELETE | `/api/vector/projects/:id` | MM43. Owner only. Inline ledger sweep of the project (row + thumbnail) then the row. `200 {deleted:{objects,bytes},pending}`. | No |
| POST | `/api/vector/projects/:id/thumbnail` | MM43. Owner only. `{sizeBytes (1..524288), contentType?: "image/png"}` -> `201 {uploadUrl, thumbnailKey, contentType, maxBytes, expiresAt}`; presigned PUT (TTL `S3_PRESIGN_TTL_SECONDS`) pinned to that length and `image/png`; key `vector/<ownerUid>/<projectId>/thumb.png`. 413 over 512 KB. Ledgered as an `s3_object` of the project. | No |
| POST | `/api/vector/exports` | MM43. Optional auth + `X-MM-Session-ID`. `{projectId?, format, durationMs, height, fps}` -> `200 {ok:true, format, tier, limit, remaining (-1 = unlimited), resetsAt}` plus the `X-MM-Quota-*` headers. 400 `vector_format_not_countable` (`svg_static`, unknown); 403 `vector_format_locked {format,tier,upgradePath}`; 422 `vector_cap_exceeded {cap: duration\|height\|fps, max, tier}`; 429 `vector_export_limit {tier,metric,limit,used,resetsAt,upgradePath}`; 503 when the counter cannot be written (fails closed). Call BEFORE running the browser exporter. MM49: every 200 emits `server_vector_export_counted {format, tier}` (needs `X-MM-Visitor-ID` + `X-MM-Session-ID`; the editor sends the visitor id only with analytics consent); Pro unlocks `png_sequence`/`mp4`/`webm` (403 `upgradePath: "pro"` below it). | No |
| POST | `/api/vector/vectorize` | MM43. Optional auth. Multipart `file` (raster image, at most the tier's `MaxFileBytes`) + optional `threshold` (1-99), `turd`. Counted as `import_svg_vectorize` through the same checks BEFORE the job exists (403/429 as above, 400 for SVG/non-image input, which costs nothing), then the potrace converter job: `200 {jobId}`; fetch the SVG with `/api/job/:id` + `/api/download/:id`. Upload rate bucket. | Yes (goroutine) |
| GET | `/api/photo/presets` | MM103. Signed-in only (401 `sign_in_required`). `{presets:[{id,name,category,revision,hasThumbnail,thumbnailUrl,createdAt,updatedAt,layers?}], limit, used}`, newest first; `layers` only with `?full=1`. | Yes |
| POST | `/api/photo/presets` | MM103. `{name (1-60), category?, layers}` → 201. 403 `photo_presets_limit {limit, used, upgradePath}` at the tier cap; 422 `photo_preset_invalid {code, path}` (non-layer doc, unknown layer type, mask `{ref}`, > 64 layers, empty); 413 `photo_preset_too_large` (> 1 MiB). No quota charge. | Yes (`photo_presets` bucket) |
| GET / PUT / DELETE | `/api/photo/presets/:id` | MM103. Owner only; a stranger or bad id is a 404. PUT needs `If-Match: <revision>` (428 / 400 / 409 `revision_conflict {revision}`), body `{name?, category? (null clears), layers?}`. DELETE soft-deletes, then `ExpireNow` on the preset's ledger row. | No |
| POST / GET | `/api/photo/presets/:id/thumbnail` | MM103. POST multipart `file`, a PNG ≤ 64 KB and ≤ 256 px (413 `photo_preset_thumbnail_too_large`, 415 `photo_preset_thumbnail_invalid`); GET serves it (private cache). | POST: yes |
| GET | `/api/photo/capabilities` | MM95 Aperture. Anyone. `{enabled, render, formats:[jpg,png,webp,avif,tiff], maxMegapixels, photoProjects, photoBatch, aiMasks, heal, tier}` for the caller's tier; `render`, `aiMasks`, `heal` report whether the renderer venv + script, rembg and LaMa are installed (checked once at first use). `enabled:false` when `PHOTO_ENABLED=false`. | No |
| GET | `/api/photo/projects` | MM95. Account required (401 `sign_in_required`; anonymous projects are browser-only). `?limit=` (default 50, max 200) `&offset=`; newest first, no doc: `{projects:[{id,name,revision,status,width,height,hasAlpha,originalBytes,originalExt,originalUrl,proxyUrl,thumbUrl,createdAt,updatedAt}]}`. | No |
| POST | `/api/photo/projects` | MM95. Account required. Bucket `photo_projects`. Multipart `file` (JPG, PNG, WebP, AVIF, TIFF, BMP, GIF first frame, HEIC, HEIF, and since MM220 Photoshop PSD/PSB as their stored composite; at most the tier's `MaxFileBytes`) + optional `name`, `doc` (PhotoDoc v1, sanitized). Stores `original.<ext>`, ingests synchronously, `201 {project, doc}` with `status: ready` and `doc.source` = the oriented size; a Photoshop file adds `psd {bits?, colorMode, large}` from its header. 403 `photo_projects_limit {limit,used,upgradePath}`, 413 `photo_too_many_pixels {maxMegapixels}` (a PSD is checked from its header first) / `photo_file_too_large {maxBytes}`, 415 `photo_unsupported_source` (SVG, even renamed; PSD/PSB when ImageMagick lists no PSD reader), 422 `photo_doc_invalid {code,path,message}` / `photo_psd_no_composite {psd}` (MM220: saved without Maximize Compatibility; nothing kept), 502 `photo_ingest_failed {projectId}` (row kept, `status: failed`). | No |
| GET | `/api/photo/projects/:id` | MM95. Owner (or operator); a stranger, a malformed id or a soft-deleted project gets the same 404. `{project, doc}`. | No |
| PUT | `/api/photo/projects/:id` | MM95. Owner. Header `If-Match: <revision>` (also `"n"` / `W/"n"`); missing 428 `if_match_required`, non-integer 400, stale 409 `{error:"revision_conflict", revision}`. Body `{name?, doc?}`; the doc is sanitized (422 `photo_doc_invalid`, 413 `photo_doc_too_large`). 200 `{project, doc}` with `revision + 1`. | No |
| DELETE | `/api/photo/projects/:id` | MM95. Owner. Soft-deletes the row at once, expires the ledger row now and sweeps the directory inline. `200 {deleted:{objects,bytes}, pending}`. | No |
| GET | `/api/photo/projects/:id/original` / `/proxy` / `/thumb` | MM95. Owner. Inline bytes with the real MIME, `Range`, `Cache-Control: private, max-age=3600`. | No |
| GET | `/api/photo/projects/:id/files/*relpath` | MM95/MM96. Owner. Only `masks/<id>.png`, `bases/<hash>.png` and `bases/<hash>.proxy.(jpg\|png)` (regex-validated, two safe segments); anything else 404. | No |
| POST | `/api/photo/projects/:id/export` | MM96. Owner. Bucket `photo_export`; one `ops`. JSON `{doc?, format: jpg\|png\|webp\|avif\|tiff, quality 1..100 (92), metadataMode keep\|strip (keep), maxMegapixels?, name?}`; `doc` is sanitized and saved first (`If-Match` honoured, 409 `revision_conflict`). 202 `{jobId}`; the job (`tool: photo_export`) lands `outputs/<jobId>/<name> (retouched).<ext>` like any conversion (`/api/job`, `/api/result`, download links, history, share). 400 `photo_export_invalid`, 422 `photo_doc_invalid`, 503 `photo_render_unavailable`. | No |
| POST | `/api/photo/batch` | MM96. Owner of every project. Bucket `photo_export`; n x `ops` charged up front, each refunded if its own job fails. `{projectIds[], doc, format, quality, metadataMode}` -> 202 `{jobs:[{projectId,jobId}]}`; the doc is saved to each project (heals cleared, its own `source` size). 403 `sign_in_required` (anonymous), 403 `photo_batch_limit {limit, upgradePath}`. | No |
| POST | `/api/photo/export` | MM96. Anyone (stateless twin). Multipart `file` + `doc` (JSON) + `format`, `quality`, `metadataMode`, `maxMegapixels?`, `name?`. The file is an ordinary `uploads/<jobId>/` input (`upload_dir` ledger row, guests 24 h); `Options.sourcePath` instead of `projectId`; the uploaded file IS the base (`heals` ignored). One `ops`. 202 `{jobId}`. | No |
| POST | `/api/photo/projects/:id/masks/subject` | MM96. Owner. Bucket `photo_ai`; one `ops` (given back on a cache hit). Body `{}` or `{base: <hash>}`. rembg (`PHOTO_SUBJECT_MODEL`) at full resolution under MM94's GPU slot (`rembg[photo]`); cached in `photo_derivatives` (`subject_mask`, `params_hash = sha256(base + model)`). 200 `{maskId, maskRef:"masks/subj-<16hex>.png", url, width, height}`; 504 `photo_subject_timeout`, 502 `photo_subject_failed`, 404 `photo_base_not_found`. | No |
| POST | `/api/photo/masks/subject` | MM96. Anyone. Multipart `file` -> 200 `image/png` (8-bit grey mask, same size as the oriented file); nothing stored; one `ops`; bucket `photo_ai`. | No |
| POST | `/api/photo/projects/:id/heal` | MM96. Owner. Bucket `photo_ai`; one `ai_ops`. Multipart `mask` (PNG at the base's size, white = heal) + `base` (a base hash or `""`). 400 `photo_mask_size {expectedWidth, expectedHeight}`. 202 `{jobId, baseHash, maskRef}`; when the job completes `GET /api/job/:id` carries `healResult {baseHash, baseRef:"bases/<hash>.png", proxyRef:"bases/<hash>.proxy.jpg", maskRef, width, height}` (no output file, `resultMime` empty). `baseHash = sha256(previousBaseHash + sha256(mask bytes))`; a repeat is served from the cache and refunded. | No |
| POST | `/api/photo/heal` | MM96. Anyone. Multipart `file` + `mask`. The job's result is `outputs/<jobId>/healed.png` (`/api/result/:id`, download links); no `healResult`, no derivative row; one `ai_ops`. | No |
| POST | `/api/billing/checkout` | Firebase auth. `{interval: monthly\|yearly, plan?: premium\|pro, currency?: usd\|eur, locale}` -> `{url}`. The session's currency is always set (absent body field = `usd`). 400 `invalid_interval` / `invalid_plan` / `invalid_currency`; 409 `already_subscribed` / `already_on_plan` / `manual_grant_active` / `currency_locked {currency}` (MM69: the Stripe Customer is billed in the other currency); 403 `operator_account`; 503 `billing_unavailable` (also Pro without Pro prices). | No |
| POST | `/api/billing/change-plan` | MM39. Firebase auth, own live subscription only. `{target: premium\|pro}` -> upgrade `{plan:"pro", pendingPlan:null, timing:"immediate"}` or downgrade `{plan:"pro", pendingPlan:{to:"premium", at}, timing:"period_end"}` (repeat downgrade idempotent). 409 `not_subscription` / `same_plan` / `change_not_available` (cancelling, or a schedule this API did not create); 400 `invalid_plan`; 502 `billing_provider_error`; 503 `billing_unavailable`. | No |
| DELETE | `/api/billing/change-plan` | MM39. Same guards. Releases the scheduled downgrade -> `{plan, pendingPlan:null}`; 200 no-op when nothing is scheduled. | No |
| GET | `/api/billing/status` | Firebase auth; answers with billing off (`purchasable:false`). Adds (MM39) `plan` (`premium\|pro\|null`, stored tier of a subscription user) and `pendingPlan` (`{to, at}\|null`, from the Stripe schedule). `offer` is never set for Pro. MM69: `currency` (`usd\|eur\|null`, the subscription's), `currencyLocked` (true once Stripe fixed it: live subscription or a billed past one), `priceMonthly` (any currency; `priceMonthlyUSD` stays USD-only), and `offer.price` + `offer.currency` (`offer.priceUSD` kept, same numeral). | No |
| POST | `/api/billing/retain` | Firebase auth. Retention offer (`docs/design/BILLING_RETENTION_OFFER.md`). 409 `offer_not_available` for Pro (MM39). | No |
| GET | `/api/billing/session/:id` | Firebase auth. Checkout return: `{belongsToUser, paid, tierApplied, plan}` (`plan` MM39). | No |
| GET | `/api/voices/capabilities` | MM77. Public, never 5xx. `{enabled, warm, engines, languages[], designLanguages[], presets[], shiftPresets[], limits:{voicesSaved, voicesMaxSeconds, voicesConvert, voicesConvertMaxSeconds, textMaxChars}, tier, signedIn}`. `enabled:false` when `VOICES_ENABLED` is off or mm-voices is unreachable. | No |
| GET | `/api/voices` | MM77. Account required (401). `{voices:[{id,name,kind,languageHint,description?,seed?,engineVersion,consentAt,consentTextVersion,previewUrl,createdAt,updatedAt}], limit, used}`; `previewUrl` is a presigned GET. | No |
| POST | `/api/voices` | MM77. Account. Multipart `reference` (5-60 s audio) + `name` (1-60), `languageHint`, `consent=true`. 400 `reference_too_short` / `reference_too_long` / `not_audio` / `no_speech_detected` / `consent_required` / `name_invalid` / `language_not_supported` / `reference_required`; 403 `voice_limit {limit,used,tier}`; 503 `voices_unavailable`. `201` voice. One `ai_ops`; `voices_create` bucket. | Sync (~10-30 s) |
| POST | `/api/voices/design` | MM77. Account. `{name, description (<=1000), language (Qwen list), seed?}` → renders the 10 s reference with Qwen3-TTS VoiceDesign (random seed stored when absent) and the preview with Chatterbox. `201` voice (`kind:"designed"`). One `ai_ops`; `voices_create` bucket. | Sync |
| POST | `/api/voices/design/preview` | MM77. Public. `{description, language, seed?}` → `{seed, mime:"audio/mpeg", seconds, audioBase64}`. Not counted; 429 `preview_limit` after 3 per description per session per hour, plus the per-IP `voices_design_preview` bucket (30/h). | Sync |
| PATCH | `/api/voices/:id` | MM77. Owner. `{name}` → voice. 404 for strangers. | No |
| DELETE | `/api/voices/:id` | MM77. Owner. Hides the voice, inline-sweeps its ledger rows (row, reference, preview). `200 {deleted:{objects,bytes},pending}`. Generations already made stay in History until their own retention. | No |
| POST | `/api/voices/:id/speak` | MM77. Owner. `{text (<= tier seconds × 18), language, exaggeration? (0.25-2)}` → `202 {jobId, tool:"voice_tts"}`; poll `/api/job/:id`, fetch `/api/download/:id` (`speech.mp3`). One `ai_ops`. | Yes |
| POST | `/api/voices/presets/:preset/speak` | MM77. Anonymous allowed. Same body; `:preset` from capabilities. `404 preset_not_found`. One `ai_ops`. | Yes |
| POST | `/api/voices/convert` | MM77. Multipart `input` + `voiceId` (owner) or `preset`, optional `language`. 403 `voice_convert_not_in_plan` (anonymous), 413 `voice_input_too_long {limit,seconds}` over `voicesConvertMaxSeconds`. `202 {jobId, tool:"voice_convert"}`. One `ai_ops`. | Yes |
| POST | `/api/voices/shift` | MM77. Multipart `input` + `semitones` (clamped ±12), `formant` (`preserved`\|`shifted`) or `preset` (`deeper`, `higher`, `child`, `elder`, `telephone`). Input up to the tier's `maxVideoSeconds`. `202 {jobId, tool:"voice_shift"}`. One `ops`. No GPU, no mm-voices, no watermark. | Yes |
| POST | `/api/account/push-tokens` | MA23. Firebase auth. `{token (1..4096), platform: ios\|android, appVersion? (<=64), locale?}` -> `204`. 400 `invalid_token` / `invalid_platform` / `invalid_app_version` / `invalid_body`, 409 `account_not_synced`, 503 `push_unavailable`. Re-registering an existing token refreshes it, re-enables it and moves it to the caller. No quota charge. | Yes |
| DELETE | `/api/account/push-tokens` | MA23. Firebase auth. `{token}` -> `204` whether or not a row was deleted (only the caller's own row can be removed; never reveals other users' tokens). | Yes |
| GET | `/api/studio/capabilities` | MM79. Public, always 200, `Cache-Control: private, max-age=10`. `{voices: bool}` = `VOICES_ENABLED`, mm-voices answers `/health`, and Darkroom has its database + S3. The UI's MM backend reads it once per editor load; an API without the route (404) reads as `voices:false`. The CreaTV embed never calls it (`voices:false` hard-coded). | No |
| POST | `/api/studio/projects/:id/voiceover` | MM79 Darkroom "Generate voiceover". JSON `{voiceId? \| preset?, text, language, exaggeration?}` (exactly one of `voiceId`/`preset`). Project owner only (`requireProjectAccess`: 404 for a stranger); a saved voice needs an account (401 `sign_in_required`, answered before the charge by `voicesPreCharge`), a preset works for a guest on their session's project. Same validation and codes as `/api/voices/:id/speak` (400 `voice_required` / `text_required` / `text_too_long {limit,length,maxSeconds,tier}` / `language_not_supported` / `exaggeration_invalid` / `invalid_body`, 404 `voice_not_found` / `preset_not_found`, 503 `voices_unavailable` / `voices_storage_unavailable` / `studio_unavailable`). `202 {jobId, tool:"voice_tts"}`; poll `/api/job/:id`. When the WAV exists the job uploads it to `studio/<date>/<session>/<uuid>.wav`, creates an audio asset ("Generated voiceover <UTC time>.wav"), builds the audio proxy + peaks (the derive tail, `ingestStudioAudio`) and ledgers the row; the completed job carries `assetId` (its `resultUrl` stays the MP3 download). An ingest failure fails the job ("Could not add the voiceover to the project…") and refunds. One `ai_ops` (quotaRoutes `IsStudioVoiceoverPath`). Server truth: `server_job_*` with tool `voice_tts`. | Yes |
| GET | `/api/connector/consent?session=` | MM208 consent page data: app name, redirect host, loopback flag, the three permissions. Signed in; 404 to non-operators while `MCP_PUBLIC` is false (§4.25). | No |
| POST | `/api/connector/consent` | MM208 Allow/Deny `{session, decision}`; returns `{redirect}` (the one-time finish address). | No |
| GET | `/api/connector/grants` | MM208 Account → Connected apps: app, permissions, connected, last used. | No |
| DELETE | `/api/connector/grants/:id` | MM208 Disconnect: revokes the grant and its tokens at once. | No |
| GET | `/api/connector/status`, `/api/connector/link?projectId=`, POST `/api/connector/result` | MM208 Darkroom tab link (SSE) for the AI app's tool calls. | Link is SSE |
| POST | `/api/connector/stop` | MM209 the AI app banner's Stop `{linkId}`: ends that tab's link at once; 404 `unknown_link`. | No |

**CORS** allowed request headers include `If-Match` (MM43, Motion saves).
**CORS** allow-list (in `cmd/api/main.go`): `https://media-manipulator.com`,
`https://www.media-manipulator.com`, `https://dr.media-manipulator.com`
(restricted restoration deployment), `https://*.translate.media-manipulator.com`
(MM92: the per-locale translator deployments, one wildcard rule, `AllowWildcard`
on), `http://localhost:3000`, `http://localhost:41999` and
`https://drportal.wintrow.dev` (Double Raven portal). Add origins there if you
ever serve a staging UI from elsewhere; a browser on an origin that is missing
sees every request fail with a CORS error, and the UI's `/status` page on that
origin reads "Status unavailable" (it used to read "Down").

---

## 6. Job lifecycle

Every job is a `*models.ConversionJob` in `JobManager.jobs[id]`. The state
machine is the same for every workflow; what differs is which `Mode` it
runs in.

```mermaid
stateDiagram-v2
    [*] --> pending: CreateJob
    pending --> processing: UpdateJobStatus(processing)
    processing --> completed: UpdateJobStatus(completed)<br/>+ UpdateJobResult(url)
    processing --> failed: UpdateJobError(reason)
    completed --> [*]
    failed --> [*]
```

### 6.1 Fields populated over time

| Field | When populated | Notes |
| --- | --- | --- |
| `id` | At `CreateJob`. | UUIDv4. |
| `status` | At every status transition. | `pending → processing → completed\|failed`. |
| `progress` | Throughout. | 0–100, `100` only on completed. |
| `originalFile` | At `CreateJob`. | `{name, size, type}`. |
| `options` | At `CreateJob`. | Echoed back to the UI; for transcode jobs includes `mode=transcode`, `protocol`, `dashCodec`, `qualityRungs`, `bundleFormat`, etc. |
| `mode` | Set by handlers. | `"transcode"` for video-transcode jobs; empty otherwise. |
| `currentStage` | Updated by `JobManager.ReplaceStages`. | Most recent stage key (transcode jobs only). |
| `stages[]` | Updated by `JobManager.ReplaceStages`. | Per-stage `{key,label,status,progress,qualityLabel,message}` (transcode jobs only). |
| `transcodeReport` | Set by `SetTranscodeReport` after ffprobe. | Full `VideoProbeResponse`. |
| `resultUrl` | On completion. | For local-result jobs: `/api/download/<jobId>`. For transcode jobs: presigned S3 GET URL. |
| `resultS3Key`, `resultFileName`, `expiresAt` | On transcode completion. | Set by `SetResultMetadata`. |
| `error` | On failure. | Free-form string (often wraps the stderr tail from a subprocess). |

### 6.2 Notification fan-out

After every mutating method (`UpdateJobStatus`, `UpdateJobProgress`,
`UpdateJobResult`, `UpdateJobError`, `SetMode`, `ReplaceStages`,
`SetTranscodeReport`, `SetResultMetadata`), `JobManager.notifySubscribers`
snapshots the job and non-blocking-sends to every subscriber channel. The
SSE handler at `/api/job/:jobId/events` is the only consumer today.

**Finished-job fan-out (MA23):** on a long, unwatched AI job's terminal transition `maybeNotifyFinished` calls the single `JobFinishedNotifier` once with `models.JobFinished{UserID, JobID, Tool, Failed, VisitorID, SessionID}`. With `PUSH_ENABLED` that is `push.Notifier` (FCM first), which calls the wrapped email service only when no push was accepted; otherwise it is the email service directly (section 4.16).

---

## 7. Feature playbooks

### 7.1 Metadata inspect

`POST /api/metadata/inspect` (multipart `file`) - sync. Saves the upload to a
temp file, runs `metadata.Inspect` (exiftool two passes, plus ffprobe for
video/audio) and returns the `MetadataDocument`. The legacy identify route
was removed in MM12 and now returns 404. Binaries: section 9.1; inspector details: the metadata inspector section near the end.

```mermaid
sequenceDiagram
    participant UI
    participant API
    participant Tools as exiftool/<br/>ffprobe
    UI->>API: POST /api/metadata/inspect (multipart)
    API->>API: Save to temp, DetectFile(mimetype)
    API->>Tools: exiftool -json -G1 -s -a (print + -n passes)
    opt video / audio
        API->>Tools: ffprobe -show_format -show_streams
    end
    Tools-->>API: stdout
    API->>API: fold into MetadataDocument + classify
    API-->>UI: 200 MetadataDocument (tool failures become warnings[])
    API->>API: rm temp file
```

**Happy path:** sub-second for images, 1-5 s for video depending on file size.

**Failure modes:**

| Symptom | Likely cause | Check |
| --- | --- | --- |
| 200 with `warnings: ["exiftool unavailable"]` | exiftool not on PATH. | `which exiftool ffprobe`; startup log line `metadata inspector tools ...` |
| 400 `no file provided` | Missing multipart `file` field. | Client request. |
| 400 oversized | Upload over the inspector size cap. | See the metadata inspector section. |
| Empty `entries` | File has no metadata, or both tools failed. | Check `warnings[]`. |

---

### 7.2 Image conversion (+ AI ops)

`POST /api/upload` with `options.format` set to a supported image format
(jpg / png / webp / gif). When `options.ai.enabled` is true and
`options.ai.operation` is non-empty, the AI path runs *instead of* the
normal ImageMagick pipeline.

**AI image ops** (constants in `internal/services/ai_tools.go`):

- `face_privacy` — blur/redact faces. Honors `faceMode` + `faceSelection`.
  Falls back to "all faces" if no selection was uploaded.
- `remove_background` — rembg (ONNXRuntime). Output is forced to PNG.
- `ai_upscale` — RealESRGAN Vulkan. Output forced to PNG. The result is capped by `AI_UPSCALE_MAX_OUTPUT_PIXELS` (MM195). Sizes 2, 4 and (MM195, behind `AI_UPSCALE_8X_ENABLED`) 8; see `AI_UPSCALE_8X_METHOD` for how 8x is made, and for 2x (MM235: 4x then halved for `realesrgan-x4plus` / `-anime`, native `-s 2` only for `realesr-animevideov3`). The document scanner's pre-clean makes its 2x pages the same way (`realesrgan-x4plus` -s 4, then halved, in its own `document-scan-preclean` slot; README-document-scan.md §4.6).
  - **MM195 8x check (Mitch, on the server).** The 2x model files must be there: `ls /opt/media-manipulator-ai/bin/realesrgan-ncnn-vulkan/models/` lists `realesr-animevideov3-x2.param` and `.bin` (the upstream 20220424 zip ships them). Then set `AI_UPSCALE_8X_ENABLED=true` and `AI_UPSCALE_8X_METHOD=x4x2` in the API `.env`, `sudo systemctl restart media-manipulator-api`, and `curl -s localhost:59997/api/features` shows `"upscale8x":true` and the per-model methods. Run 8x on the upscaler page on about 256 x 256, 512 x 512 and 1024 x 768 images; note the seconds (`journalctl -u media-manipulator-api --since -10min | grep 'gpu-scheduler: slot kind=ai_upscale'` gives the slot wait) and look at the edges. Repeat with `x4x4half`. Keep the better one, or set `AI_UPSCALE_8X_ENABLED=false`.
- `redact_text` — Tesseract OCR + ImageMagick masking.
- `remove_object` — simple_lama_inpainting given user-drawn rectangles.

```mermaid
flowchart TD
    Start([POST /api/upload]) --> Save["Save to UPLOAD_DIR/incoming_*"]
    Save --> Detect{Detect type}
    Detect -->|image| AICheck{options.ai.enabled<br/>and operation != none?}
    AICheck -->|yes| AIPath["Converter.runImageAI()<br/>→ Python venv subprocess"]
    AICheck -->|no| MagickPath["Converter.convertImage()<br/>→ magick pipeline"]
    AIPath --> Done([UpdateJobStatus completed])
    MagickPath --> Done
    AIPath --> Fail([UpdateJobError])
    MagickPath --> Fail
```

**Happy path output**: written to
`outputs/<jobID>/converted.<ext>` (or `<ext>` forced by AI op).

**Failure modes:**

| Symptom | Likely cause | Check |
| --- | --- | --- |
| `AI service is not enabled` | `AI_ENABLED=false` in env. | `env | grep AI_ENABLED` |
| `face_privacy: face detection session not found` | UI sent `faceSelection.sessionId` but the session expired (default TTL 30 min) or never existed. | UI should retry detect first. |
| `face_privacy: image SHA mismatch` | User changed the image between detect and convert. | Expected — UI should re-detect. |
| `realesrgan-ncnn-vulkan: ...` errors | Vulkan driver missing or env script not sourced. | `$AI_VULKAN_ENV_SCRIPT` exports + `vulkaninfo` should work. |
| `rembg: ...` errors with `onnxruntime` mentions | CUDA/cuDNN mismatch for ONNXRuntime. | Re-source `$AI_REMBG_ENV_SCRIPT`. |
| `rembg failed` (or any AI tool) with `BFCArena::AllocateRawInternal ... Failed to allocate memory` / CUDA `out of memory` on an idle card | Another GPU user filled the AI GPU first. On 2026-11-02 this was the upload's background analysis loading Ollama `qwen3-vl:8b` (~14.7 GB) on GPU 1 a second before rembg. Since MM94 every AI tool and every Ollama call takes a GPU slot (`gpu-scheduler: slot kind=... card=... waited=...`), and the analysis runs at background priority and, for an AI job, only after it. | 1. `journalctl -u <api unit> --since -10min \| grep gpu-scheduler`: the failing tool's `acquired GPU n` line should be there; if another consumer ran on the card at that time without a `gpu-scheduler` line, it is un-scheduled (a process outside the API, or a new code path). 2. Run the recorder (section 7.2.1) while reproducing. 3. If Ollama's process is still on the card after its `released` line, the daemon ignored `keep_alive` (see section 8.5). 4. If the tool simply needs more than its slot asked for, raise `AI_VRAM_MIB_<TOOL>`. |
| Job silently uses ImageMagick when you expected AI | `options.ai.enabled` was false or `operation` was `"none"`. | Inspect the job's `options` in `GET /api/job/:id`. |
| AI job sits in `processing` at its first progress step, then finishes | It waited for a GPU slot (another AI job, an Ollama call or a Premium job held the card). Expected; `queueWaitMs` on the job says how long. | `grep 'gpu-scheduler: .* queued'` in the API log. |

#### 7.2.1 AI tools on the GPU: slots and VRAM (MM94)

Every GPU step of an AI tool runs inside a GPU slot (section 8): `withToolGPU` in `ai_tools.go` acquires `GPURequest{Kind: <tool>, VRAMRequiredMiB: AI_VRAM_MIB_<TOOL>, ForceIndex: <the tool's card>, Priority: <the job's tier>}`, runs the subprocess with that same card in its env/argv, and releases when it exits. ffmpeg pre/post steps run outside the slot. Face detection (`POST /api/ai/faces/detect`) takes a `face_privacy[detect]` slot with the caller's tier priority.

**VRAM table** (fill from the recorder below; until then every value is the unmeasured 4096 MiB placeholder):

| Op | Slot kind | Card env | Env var for the request | Measured peak (MiB) | Set to |
| --- | --- | --- | --- | ---: | ---: |
| Remove background (rembg, `birefnet-general`) | `remove_background` | `AI_CUDA_GPU` | `AI_VRAM_MIB_REMOVE_BACKGROUND` | **not measured** | 4096 (placeholder) |
| AI upscale (Real-ESRGAN x4) | `ai_upscale` | `AI_VULKAN_GPU` | `AI_VRAM_MIB_AI_UPSCALE` | **not measured** | 4096 (placeholder) |
| Face privacy (+ detect) | `face_privacy` | `AI_CUDA_GPU` | `AI_VRAM_MIB_FACE_PRIVACY` | **not measured** | 4096 (placeholder) |
| Redact text | `redact_text` | `AI_CUDA_GPU` | `AI_VRAM_MIB_REDACT_TEXT` | **not measured** | 4096 (placeholder) |
| Remove object (LaMa) | `remove_object` | `AI_CUDA_GPU` | `AI_VRAM_MIB_REMOVE_OBJECT` | **not measured** | 4096 (placeholder) |
| Clean voice / Remove background noise (DeepFilterNet) | `deepfilter` | `AI_CUDA_GPU` | `AI_VRAM_MIB_DEEPFILTER` | **not measured** | 4096 (placeholder) |
| Isolate / Remove vocals (Demucs htdemucs) | `demucs` | `AI_CUDA_GPU` | `AI_VRAM_MIB_DEMUCS` | **not measured** | 4096 (placeholder) |
| Frame interpolation (RIFE) | `frame_interpolation` | `AI_RIFE_GPU` | `AI_VRAM_MIB_FRAME_INTERPOLATION` | **not measured** | 4096 (placeholder) |
| Analysis VLM `qwen3-vl:8b-instruct-q8_0` | `ollama[analysis-*]`, `ollama[summary-vision]`, doc scan | `OLLAMA_GPU_INDEX_BY_URL` | `OLLAMA_VRAM_MIB_BY_MODEL` | ~14700 (2026-11-02 incident recording, image analysis) | `OLLAMA_VRAM_MIB` 10000 until measured |
| Captions `mm-captions-translategemma-12b` | `ollama[caption-translate]` | `OLLAMA_GPU_INDEX_BY_URL` | `OLLAMA_VRAM_MIB_BY_MODEL` | **not measured** | 10000 (default) |
| Summary text `qwen3.5:9b-q8_0` | `ollama[summary-synthesis]`, doc scan summary | `OLLAMA_GPU_INDEX_BY_URL` | `OLLAMA_VRAM_MIB_BY_MODEL` | **not measured** | 10000 (default) |

Set "Set to" = measured peak rounded up to the next 256 MiB; the scheduler adds `GPU_SCHED_SAFETY_MARGIN_MIB` (512) on top. A number that is too low lets two consumers share a card that cannot hold both; too high only costs queue time.

**Recorder** (server terminal; prints only while something other than the always-on Voices process is on a GPU; Ctrl-C to stop):

```bash
for i in $(seq 1 600); do
  apps=$(nvidia-smi --query-compute-apps=gpu_bus_id,pid,process_name,used_memory --format=csv,noheader | grep -v qwen3-tts)
  if [ -n "$apps" ]; then
    echo "$(date +%T.%3N) | $(nvidia-smi --query-gpu=index,memory.used --format=csv,noheader | tr '\n' ' ') | $(echo "$apps" | tr '\n' ' ')"
  fi
  sleep 0.3
done
```

The peak for an op is the largest `used_memory` of its process (or the card's `memory.used` rise over idle) while it runs, one job at a time with nothing else on the card.

---

### 7.3 Face detection preview

`POST /api/ai/faces/detect` — runs the `face_privacy` script in
`--detect-only` mode, returns face boxes, and stashes them in
`FaceDetectionStore` keyed by a session ID. The UI uses the session ID +
the user's selection on the eventual convert request.

**Important properties of the store:**

- In-process, in-memory map. Restart loses everything.
- TTL is hard-coded at 30 minutes via `NewFaceDetectionStore(30 * time.Minute)`
  in `cmd/api/main.go`.
- Stores **metadata only** — never the uploaded image bytes. The SHA256 of
  the uploaded image is recorded so the convert request can validate the
  user didn't swap images mid-flow.

**Failure modes:**

| Symptom | Cause | Recovery |
| --- | --- | --- |
| `Face detection only supports image files` (400) | UI sent a video or audio. | Client bug. |
| `Face detection failed` (500) | `face_privacy.py` exited non-zero. | `tail $OUTPUT_DIR/<jobID>/...` and check the GPU/Vulkan env. |
| `Face detection store is not configured` | `cmd/api/main.go` didn't construct the store. Should not happen in current build. | Code bug. |

---

### 7.4 Audio conversion (+ AI ops)

`POST /api/upload` with `options.format` ∈ `{mp3, wav, aac, ogg, flac, alac,
opus, ac3, dts}`. AI audio operations (in `ai_tools.go`):

- `remove_background_noise` → DeepFilterNet (`$AI_DEEPFILTER_BIN`).
- `clean_voice` → DeepFilterNet with the polish pass.
- `isolate_vocals` → Demucs `htdemucs --two-stems=vocals`, keep the `vocals.wav` stem.
- `remove_vocals` → the same two-stem Demucs run, keep the `no_vocals.wav` stem
  (Demucs writes the accompaniment itself; nothing is summed). Both stems are
  re-encoded to the job's output format (MM81).

**Failure modes specific to audio AI:**

| Symptom | Cause | Check |
| --- | --- | --- |
| `demucs: model download failed` | First-ever run without network OR HF rate-limited. | Pre-download once with the bin manually so the model lands in `~/.cache/torch`. |
| `deepFilter: not found` | Path doesn't exist or venv is broken. | `$AI_DEEPFILTER_BIN --help`. |
| A BasicVSR++ video restoration fails with `mmagic environment not importable: module 'mediapipe' has no attribute 'solutions'` | The deployed `/opt/media-manipulator-ai/scripts/restore_video.py` is older than 2026-11-12. `from mmagic.apis import init_model` does not import in the `restore-vsr-mm` venv; it failed every BasicVSR++ job from 2026-06-10 on. Deploy the repo copy (`scripts/server/README.md`, "restore_video.py: BasicVSR++ loader"). No pip change is needed. |
| `deepFilter did not produce an enhanced WAV in ...` while `deepFilter` itself exited 0 (clean voice, remove background noise, Darkroom voice clean all fail) | The `audio-clean` venv's `df/io.py` was rewritten by hand on 2026-05-17 because torchaudio 2.11 dropped `torchaudio.save`/`load`/`info`; that rewrite's `save_audio` ignored `--output-dir` and the model suffix, so `deepFilter` overwrote its input and wrote nothing to the output directory. Found 2026-11-10 by the burst audio image's smoke test. | On the GPU host: `/opt/media-manipulator-ai/venvs/audio-clean/bin/python scripts/server/patch_deepfilter_io.py --apply` (backs the file up next to it, restores the upstream output-path rules, self-tests; safe to run twice). Re-run it after reinstalling DeepFilterNet in that venv, then re-export the burst `audio` family (`scripts/burst/export-runtime.sh audio`) and rebuild its image. |
| Output is silent for `isolate_vocals` | The source had no vocals to begin with. | Expected; not an error. |

---

### 7.5 Video conversion

`POST /api/upload` *or* the S3 flow (see 7.6) with
`options.format` ∈ `{mp4, webm, avi, mov, mkv, flv, wmv, prores, dnxhd,
gif}`.

Output codecs are chosen per container by `buildVideoCodecArgs` (single source
of truth — no duplicate `-c:v`/`-c:a` flags): **MP4/MOV** → H.264 + AAC with
`-pix_fmt yuv420p` and `-movflags +faststart`; **WebM** → VP9 + Opus, falling
back to VP8 + Vorbis when the FFmpeg build lacks them (probed once via
`ffmpegSupportsWebMVP9`); **MKV/FLV** → H.264 + AAC; **AVI** → H.264 + MP3;
**WMV** → wmv2 + wmav2; **ProRes/DNxHD** → prores_ks / DNxHR HQ + PCM.

Compression overrides (`videoCodec`, `crf`, `videoBitrateKbps`,
`audioBitrateKbps`, `preset`, `stripAudio`) from the video-compressor /
compress-mp4 pages refine `buildVideoCodecArgs` (H.265 → libx265 +hvc1, AV1 →
libsvtav1, explicit CRF wins over the quality preset, `stripAudio` → `-an`).

**Trim/cut** (`trim_video` specialized mode, `internal/services/specialized_tools.go`):
seek + clip `[startTime, endTime]`. `copyMode: auto` tries a stream-copy
(`-ss START -i input -t DURATION -map 0 -c copy`, no quality loss) and falls
back to a re-encode if the source codec is incompatible with the container;
`stream_copy` forces copy-only; `reencode` is always frame-accurate. Output
defaults to MP4; download suffix `_trimmed`.

Special cases inside `Converter.convertVideo`:

- `format=gif` runs an FFmpeg → gifsicle pipeline (`options.gif`).
- `options.trim` cuts using `-ss` + `-to` before any other filter.
- `options.visualEffects.artistic` triggers FFmpeg filtergraph variants
  (oil-painting, sketch, emboss, edge-detection, posterize, watercolor,
  vintage, etc.).
- `options.temporal.reverse` and `pingPong` need a temporary file because
  `reverse` requires loading the stream end-to-end.
- `options.advanced.stabilization` runs a two-pass FFmpeg (vidstabdetect →
  vidstabtransform).

```mermaid
sequenceDiagram
    participant UI
    participant API
    participant FF as ffmpeg
    UI->>API: POST /api/upload (video)
    API->>API: Save → CreateJob → goroutine
    API->>FF: ffmpeg -ss -to -vf "scale,artistic,..." -c:v ... -c:a ... output.<fmt>
    Note over FF: For GIF: pipe to gifsicle next.<br/>For stabilization: two passes.<br/>For temporal reverse: temp file.
    FF-->>API: exit 0
    API->>API: UpdateJobStatus(completed)
```

**Failure modes:**

| Symptom | Cause | Recovery |
| --- | --- | --- |
| `ffmpeg: Error opening filtergraph` | Unsupported combo of effects on this FFmpeg build. | Reduce options; check FFmpeg version with `ffmpeg -filters`. |
| `Conversion timed out` | Video longer than `COMMAND_TIMEOUT_SECONDS` (default 6h). | Bump the env or shorten input. |
| Resulting MP4 won't play in Safari | `-pix_fmt yuv420p` wasn't included; or H.265 was selected without HVC1 hint. | Add `-pix_fmt yuv420p` for H.264. |
| GIF is huge | Default GIF settings produce big files; tune `gif.width`, `gif.fps`, `gif.colors`, `gif.delay`, `gif.optimize`. | See `GIFOptions` defaults: width 900, fps 12, colors 128, delay 3, optimize 3. |

---

### 7.6 Direct-to-S3 video upload

For files larger than the multipart limit, the UI uploads straight to S3
via a presigned PUT, then asks the API to take it from there.

```mermaid
sequenceDiagram
    participant UI
    participant API
    participant S3
    UI->>API: POST /api/video-upload/presign {fileName, size, contentType}
    API->>API: Validate ext + size + sessionId
    API->>S3: PresignPutObject (TTL=S3_PRESIGN_TTL_SECONDS)
    API-->>UI: {uploadUrl, s3Key, bucket, expiresAt}
    UI->>S3: PUT <uploadUrl> (binary body)
    S3-->>UI: 200
    UI->>API: POST /api/video-upload/complete {s3Key, options}
    API->>S3: HeadObject + GetObject → uploads/<jobID>/original_*
    API->>API: ffprobe + WriteMetadata
    API->>API: CreateJob + goroutine
    API-->>UI: {jobId}
```

**Key construction:** `videos/YYYYMMDD/<sessionID>/<uuid>.<ext>`. The
`sessionID` segment comes from the `X-MM-Session-ID` header (preferred) or
the request body. If neither is provided, a fresh UUID is generated.

**Key validation in `sanitizeUploadedVideoKey`** (the same logic powers both
`/video-upload/complete` and `/video-transcode/probe`):

- Must start with `videos/`.
- Must split into exactly 4 segments.
- Segments 1 + 2 must round-trip through `sanitizeS3PathSegment`.
- Final segment's extension must be in the supported video list.

**Failure modes:**

| Symptom | Cause | Recovery |
| --- | --- | --- |
| `Unsupported video file extension` on presign | `fileName` extension not in `isSupportedVideoExtension`. | Add to the allow-list or rename the file. |
| `Video exceeds maximum upload size` | `fileSizeBytes` > `MAX_VIDEO_UPLOAD_SIZE_BYTES`. | Bump the env or compress. |
| `Uploaded video was not found` on complete | The PUT to S3 failed silently or the key is wrong. | `aws s3 ls s3://$S3_BUCKET/<s3Key>`. |
| `Uploaded video is empty` | PUT succeeded but `ContentLength=0`. | Network issue mid-upload — retry. |
| `Uploaded video size does not match the requested size` | The UI lied about `fileSizeBytes`. | Client bug; verify the UI is sending real `file.size`. |
| `Invalid s3Key` | Key didn't pass `sanitizeUploadedVideoKey`. | Confirm path matches `videos/YYYYMMDD/sessionID/uuid.ext`. |
| `Failed to create upload URL` | S3 presign failed — IAM, region mismatch, or clock skew. | Check `S3:PutObject` permission + system clock + bucket region. |

---

### 7.7 Transcription

Triggered when `options.mode=="transcribe"` on `/api/upload` or
`/api/video-upload/complete`. Pipeline:

```mermaid
flowchart TD
    A([Receive job]) --> B[Probe duration<br/>+ audio metadata]
    B --> C{Has audio?}
    C -->|no| D[Write "no audio" placeholder<br/>+ schedule analysis]
    C -->|yes| E[ffmpeg extract<br/>16k mono pcm_s16le]
    E --> F[GPUScheduler.Acquire]
    F --> G[acquireWhisperPermit]
    G --> H[runWhisperCommand<br/>HF_HUB_OFFLINE=1<br/>CUDA_DEVICE_ORDER=PCI_BUS_ID]
    H --> I[Parse JSON<br/>output_dir/*.json]
    I --> J[Write outputPath<br/>vtt/txt/json]
    J --> K[Persist transcribe_result.json]
    K --> L[Enqueue AnalysisQueue<br/>Ollama summary + safety review]
    L --> M([completed])
```

**`transcribe_result.json` (in `OUTPUT_DIR/<jobID>/`)** contains the full
typed `TranscribeResult` — segments, language, duration, audio metadata,
and whether analysis was enqueued. The UI reads it via
`GET /api/transcript/:jobID`.

**`analysis.json` (same dir)** is written asynchronously by
`AnalysisQueue`. Status fetched via `GET /api/analysis/:jobID` — returns
404 until the analysis finishes.

**Options (MM200).** `speakers: true` (with `speakerCount`: omitted /
`"auto"` / `0` = automatic, or 2 to 8) labels speakers; `wordTimings: true`
adds per-word timings to the JSON file (ignored for VTT, SRT and TXT, so
they never pay for it). Output: VTT `<v Speaker 1>` on each cue; SRT and TXT
`Speaker 1: ` at each change of speaker; JSON `speaker` on each segment and,
with word timings, on each word. Names are `Speaker 1`, `Speaker 2` in order
of first speech, in English in every file. `transcribe_result.json` carries
`speaker` per segment and `speakerCount`. One `ai_ops` as before; length
limits unchanged.

#### 7.7.1 Speaker labels (MM200)

A speakers job runs `TRANSCRIBE_SPEAKERS_BIN` with `--hf_token local-cache
--speaker_num <0|2..8>` inside the same Whisper slot and GPU grant
(scheduler Kind `whisper-ct2[speakers]`, Whisper's VRAM estimate + 1.5 GB).
whisper-ctranslate2 (0.5.6 and later) runs pyannote.audio's
`pyannote/speaker-diarization-community-1` first, frees it, then
transcribes, and puts each line's speaker in its JSON. The placeholder
`--hf_token` only switches the speaker pass on: pyannote ignores a value
that does not start with `hf_`, and `HF_HUB_OFFLINE=1` makes it load from
`$HF_HOME`. The API also sets `PYANNOTE_METRICS_ENABLED=false` (pyannote 4
otherwise sends usage metrics, file duration and speaker count, to
`otel.pyannote.ai`) and `CUDA_VISIBLE_DEVICES=<scheduler card>` with
`--device_index 0`, because pyannote always uses the first visible card.

**Never on a rented GPU.** `whisper-ct2[speakers]` is a Never row in
`internal/burst/profiles.go`: the `audio` image has no pyannote.audio or
speaker model. Promote it only after the image's path list
(`internal/burst/manifest/families/audio.paths`) carries the speakers venv
and the model cache.

**Install (once, on the server; read 2026-12-10).** whisper-ctranslate2
0.5.9 (MIT; README "Diarization") and pyannote.audio 4.0.4 (MIT, the version
its own end-to-end tests pin) in a separate venv, so the main Whisper venv,
captions, summaries and the burst image are untouched:

```bash
sudo python3 -m venv /opt/creatv/whisper-ct2-speakers
sudo /opt/creatv/whisper-ct2-speakers/bin/pip install --upgrade pip
sudo /opt/creatv/whisper-ct2-speakers/bin/pip install "whisper-ctranslate2==0.5.9" "pyannote.audio==4.0.4"
# torch for this host's CUDA 12.8 (Blackwell) if pip chose another build:
sudo /opt/creatv/whisper-ct2-speakers/bin/pip install --force-reinstall torch torchaudio --index-url https://download.pytorch.org/whl/cu128
/opt/creatv/whisper-ct2-speakers/bin/whisper-ctranslate2 --version   # 0.5.9
```

The model is gated: sign in on
<https://huggingface.co/pyannote/speaker-diarization-community-1>, accept
its conditions (it shares your contact details with pyannote and may send
occasional email; the model itself is CC-BY-4.0, commercial use allowed with
attribution, which `/licenses` carries), make a **read-only** token at
<https://hf.co/settings/tokens>, then download it into the shared cache as
the API's user (the token is typed at the prompt, never in a file you
commit or a chat):

```bash
sudo -u <api-user> env HF_HOME=/var/lib/creatv/hf \
  /opt/creatv/whisper-ct2-speakers/bin/hf auth login     # paste the token
sudo -u <api-user> env HF_HOME=/var/lib/creatv/hf \
  /opt/creatv/whisper-ct2-speakers/bin/hf download pyannote/speaker-diarization-community-1
```

Check it runs offline exactly as the API will (any two-voice WAV):

```bash
sudo -u <api-user> env HF_HOME=/var/lib/creatv/hf HF_HUB_OFFLINE=1 PYANNOTE_METRICS_ENABLED=false CUDA_VISIBLE_DEVICES=0 \
  /opt/creatv/whisper-ct2-speakers/bin/whisper-ctranslate2 two-voices.wav --model medium --device cuda --device_index 0 \
  --compute_type float16 --hf_token local-cache --speaker_num 0 --output_format json --output_dir /tmp/spk
grep -o '"speaker": *"[^"]*"' /tmp/spk/two-voices.json | sort | uniq -c
```

Then set `TRANSCRIBE_SPEAKERS_ENABLED=true` (only once the Privacy Policy
sentence is merged and deployed) and restart.

| Symptom | Cause | Recovery |
| --- | --- | --- |
| `speaker labels are switched on but TRANSCRIBE_SPEAKERS_BIN ... is not an executable file` | Switch on, venv missing | Install the venv above or set `TRANSCRIBE_SPEAKERS_ENABLED=false`. |
| `whisper-ctranslate2 failed ... speakers=on` with `Could not download config.yaml ... gated` | Model not in `$HF_HOME/hub` (offline run cannot fetch it) | Run the `hf download` step as the API's user. |
| `Unable to import pyannote.audio` / `torchcodec` warnings | Wrong venv or a torch build that does not match the host CUDA | Reinstall torch from the cu128 index in the speakers venv. |
| Every line is `Speaker 1` | One voice, or voices too alike for automatic | Ask for the exact "Number of speakers". |

**Failure modes:** see [§10 Common incidents](#10-common-incidents-and-recovery)
for the famous HF_HOME, GPU OOM, and binary-resolution issues. The other
ones:

| Symptom | Cause | Recovery |
| --- | --- | --- |
| `whisper-ct2: ... model="medium"` when you expected `large-v3` | `WHISPER_CT2_MODEL` env not set or set in the wrong service env. | Set `WHISPER_CT2_MODEL=large-v3` and restart. |
| Empty transcript even though audio exists | Whisper VAD trimmed everything (music, silence, very faint speech). | Set `WHISPER_CT2_VAD_FILTER=false` and retry. |
| Wrong language detected | Auto-detect failed on short clips. | Pass `options.language` (BCP-47 short code) on the API request. |

---

### 7.8 Transcode to HLS

`POST /api/video-transcode/start` with `protocol=hls`. Produces an Apple
HLS VOD package: `hls/master.m3u8` + per-rendition `index.m3u8` + .ts
segments, optional captions/storyboards/I-frame playlist, packaged as
`.tar.gz` or `.zip` and uploaded to S3.

```mermaid
sequenceDiagram
    participant UI
    participant API
    participant FF as ffmpeg
    participant WCT as whisper-ct2
    participant OL as Ollama
    participant S3
    UI->>API: POST /api/video-transcode/start
    API->>API: ValidateRungs + downloadS3Object + ffprobe
    API->>API: CreateJob mode=transcode + goroutine
    Note over API: Stage timeline begins:<br/>verifying_upload → downloading_source<br/>→ probing_source → validating_options<br/>→ preparing_workspace
    opt generateCaptions
        API->>WCT: transcribe primary VTT
        loop for each extra language
            API->>OL: translateSegments → write captions/<lang>/auto.vtt + subs.m3u8
        end
    end
    opt generateStoryboards
        API->>FF: ffmpeg fps=1/N,scale,pad,tile<br/>→ sprite_NNN.jpg + storyboard.vtt
    end
    loop for each rung in selectedRungs
        API->>FF: ffmpeg libx264 + AAC + HLS VOD
        Note over API: advance stage transcoding_hls_<label>
    end
    API->>FF: ffmpeg select=eq(pict_type,I) @ 240p<br/>→ hls/iframes/iframes.m3u8
    API->>API: rewriteHLSMaster with extras<br/>(captions, iframes, signature)
    API->>API: writeReadme + report.json
    API->>API: createTarGz / createZip
    API->>S3: PutObject results/YYYYMMDD/.../pkg.tar.gz
    API->>S3: PresignGetObject (TTL=S3_RESULT_PRESIGN_TTL_SECONDS)
    API->>API: UpdateJobResult(presignedURL) + completed
    UI->>API: SSE stream from /api/job/:id/events sees the transitions
```

**Stage progress map:**

| Stage | At ~progress | Skipped when |
| --- | --- | --- |
| `queued` | 0 | never |
| `verifying_upload` | 3 | never |
| `downloading_source` | 5 | never |
| `probing_source` | 7→10 | never |
| `validating_options` | 12→15 | never |
| `preparing_workspace` | 18 | never |
| `generating_captions` | 22→30 | `generateCaptions=false`, no audio, or transcription unavailable |
| `generating_storyboards` | 33→40 | `generateStoryboards=false` or ffmpeg fails |
| `transcoding_hls_<label>` | 40→85 (split across rungs) | never |
| `packaging_tarball` | 88→92 | never |
| `uploading_result` | 94→97 | never |
| `creating_download_url` | 99 | never |
| `completed` | 100 | only on success |

**Package layout (HLS):**

```
package/
├── hls/
│   ├── master.m3u8          ← signature comments, EXT-X-SESSION-DATA,
│   │                          EXT-X-MEDIA for each caption track,
│   │                          EXT-X-STREAM-INF per variant,
│   │                          EXT-X-I-FRAME-STREAM-INF
│   ├── 360p/index.m3u8 + segments/360p_*.ts
│   ├── 480p/...
│   ├── 720p/...
│   └── iframes/iframes.m3u8 + iframe_*.ts
├── captions/                 ← one dir per language
│   ├── <primary-lang>/auto.vtt + subs.m3u8
│   └── es/auto.vtt + subs.m3u8 (etc.)
├── storyboards/sprite_001.jpg + storyboard.vtt
├── report.json
└── README.txt
```

**Failure modes:**

| Symptom | Cause | Recovery |
| --- | --- | --- |
| `Invalid s3Key` (400 on /start) | The UI sent a key that doesn't match `videos/YYYYMMDD/sessionID/uuid.ext`. | Confirm the UI is rendering through the standard upload flow. |
| `Uploaded video was not found` | The S3 object expired or was deleted between probe and start. | Re-upload. |
| `360p requires a premium account` etc. | UI selected a rung outside the free allow-list. | Free tops out at `TIER_FREE_MAX_LADDER_HEIGHT` (default 1080), so `360p`-`1080p`; anonymous is capped by `TIER_ANON_MAX_LADDER_HEIGHT` (720), Premium by `TIER_PREMIUM_MAX_LADDER_HEIGHT` (2160). |
| `source video is too small for 720p` | UI ignored `selectableRungs` and submitted a rung > probe.height. | UI bug; confirm probe response was respected. |
| `This video is below the free transcode minimum of 360p…` | Source height < 360. | User-facing — show the message. |
| `captions failed: ...` in stages but job completes anyway | Captions are best-effort. The error lives in `stages[].message` and `report.json.warnings`. | Open the package and check the README. |
| `iframe playlist failed: ...` in warnings | I-frame second-pass ffmpeg invocation failed (rare). Job completes without it. | Inspect the warning; usually a transient ffmpeg parse issue. |
| `s3 upload: ...` | Result PUT failed. | Confirm IAM has `s3:PutObject` on `results/*`. |
| `presign: ...` | PresignGetObject failed. Usually clock skew or expired session token. | Confirm system clock + AWS creds. |

---

### 7.9 Transcode to DASH

Same `/api/video-transcode/start` endpoint with `protocol=dash` and
`dashCodec` ∈ `{av1, vp9}`. AV1 encoder is auto-detected from
`ffmpeg -encoders` in priority order: `av1_nvenc` → `libsvtav1` →
`libaom-av1`. VP9 uses `libvpx-vp9`.

```mermaid
flowchart LR
    A([protocol=dash]) --> B{codec}
    B -->|av1| C[probe ffmpeg -encoders]
    C --> D{av1_nvenc?}
    D -->|yes| E[encode with av1_nvenc]
    D -->|no| F{libsvtav1?}
    F -->|yes| G[encode with libsvtav1]
    F -->|no| H{libaom-av1?}
    H -->|yes| I[encode with libaom-av1]
    H -->|no| J[fail "no supported AV1 encoder"]
    B -->|vp9| K[encode with libvpx-vp9]
```

**Package layout (DASH):**

```
package/
├── dash/
│   ├── manifest.mpd          ← ProgramInformation (signature) +
│   │                          one AdaptationSet per content type
│   ├── 360p/init.mp4 + seg-NNNNN.m4s
│   ├── 480p/...
│   ├── 720p/...
│   └── audio/128k/init.mp4 + seg-NNNNN.m4s   (when source has audio)
├── captions/<lang>/auto.vtt  ← (no subs.m3u8 wrapper needed for DASH)
├── storyboards/...
├── report.json
└── README.txt
```

**Failure modes (DASH-specific):**

| Symptom | Cause | Recovery |
| --- | --- | --- |
| `no supported AV1 encoder found` | None of `av1_nvenc / libsvtav1 / libaom-av1` is in `ffmpeg -encoders`. | Rebuild FFmpeg with libsvtav1 minimum. Check `/api/video-transcode/capabilities`. |
| `dashCodec must be 'av1' or 'vp9'` | UI sent an unknown codec or empty when protocol=dash. | Default to av1 server-side; UI bug. |
| AV1 transcode is super slow | Encoder fell back to `libaom-av1` (CPU only). | Install nvenc or svt-av1. |
| `ffmpeg DASH ...` exit non-zero with `Cannot open dash` | Old ffmpeg without `-f dash` muxer. | Need ffmpeg ≥ 4.x. |

---

### 7.10 Job status + SSE event stream

Two parallel APIs for monitoring a job:

**Ownership (MA08).** Both routes run the result-route ownership check after the
job lookup and before `TouchJobPoll` (a stranger must not suppress the
job-finished email by polling): operator, signed-in owner (`mm_users.id`), or the
owner's session id via `X-MM-Session-ID` or `?sid=` (EventSource cannot send
headers). A stranger gets **404 `{"error":"Job not found"}`**, identical to a
missing job. Jobs with no recorded owner stay open. Switch:
`JOB_STATUS_OWNERSHIP_ENFORCE` (default `false`). Rollout: deploy the web UI
(polls via `authedFetch`, SSE with `?sid=`) -> deploy the API with the flag off ->
watch `job status ownership: would deny` / `mm_job_status_ownership_would_deny_total`
for ~24 h (expected about 0; non-zero is an unfixed caller) -> set `true`, restart.
Edge: a signed-in user whose session id rotated mid-job and whose job is owned only
by session fails the SSE check; the stream errors and the UI falls back to polling,
which sends the Bearer token (works when the owner has a `user_id`).

1. `GET /api/job/:jobId` — single-shot poll, returns the full
   `ConversionJob` JSON. Backwards-compatible with the old UI.
2. `GET /api/job/:jobId/events` — long-lived SSE stream. One `update` event
   per state change; one `:keepalive` comment every 25 s; stream closes
   when status reaches `completed` or `failed`.

```mermaid
sequenceDiagram
    participant UI
    participant API
    Note over UI,API: SSE flow
    UI->>API: GET /api/job/:id/events (Accept: text/event-stream)
    API->>API: JobManager.Subscribe(jobID) → buffered chan
    API-->>UI: event: update\ndata: {full snapshot}\n\n
    loop on every JobManager mutation
        API->>API: notifySubscribers → ch <- snapshot
        API-->>UI: event: update\ndata: {snapshot}\n\n
    end
    loop every 25s
        API-->>UI: : keepalive\n\n
    end
    alt status reaches completed/failed
        API->>API: write final snapshot, close stream
    else client disconnects
        API->>API: Unsubscribe(ch) + close(ch)
    end
```

**Failure modes:**

| Symptom | Cause | Recovery |
| --- | --- | --- |
| SSE never delivers an event but polling works | nginx/ALB buffering `text/event-stream`. | The handler already sets `X-Accel-Buffering: no`; confirm your proxy honors it (nginx `proxy_buffering off;`). |
| SSE delivers the initial snapshot then nothing | The subscriber channel filled up. Slow consumer. | UI should be fast; check for blocking work in the SSE consumer. |
| SSE closes after 60s repeatedly | Proxy idle timeout < 25s keepalive. | Bump the proxy's `proxy_read_timeout` to ≥ 60s. |
| `Job not found` (404) | The job ID doesn't exist, or it finished in an earlier process (a restart cut it off and its row says failed: then the answer is a failed snapshot with `errorCode: interrupted_by_restart`, MM237; a completed one is downloaded through `/api/download/:jobId`). | `JobManager` is in-memory only. |

---

### 7.11 Result download

For local-result jobs (image/audio/video convert, transcribe):
`GET /api/download/:jobId` streams `OUTPUT_DIR/<jobID>/converted.<ext>` (or
`transcript.<ext>`).

For transcode jobs: don't use `/api/download/:jobId` — the
**presigned S3 GET URL** in `job.resultUrl` is the canonical download. The
`resultUrl` field returned from `GET /api/job/:id` is what the UI should
follow.

**Inline results and ownership (MM05).** `GET /api/result/:jobId` serves the
same file as `/download` with the real MIME (`job.resultMime`, sniffed with
`mimetype` plus an extension table for srt/vtt/m3u8/mpd/tar.gz/zip), `Accept-Ranges:
bytes`, `Cache-Control: private, max-age=300` and `X-Content-Type-Options:
nosniff`. Only image (not svg), video, audio, pdf, text/plain, json, vtt and srt
are `inline`; everything else is an octet-stream attachment. `/download` stays an
attachment. Video restoration keeps its per-model MP4s under
`OUTPUT_DIR/<jobID>/results/<modelId>/` with `results/manifest.json`; the
retention worker removes the whole job dir (tarball and `results/` together).

Ownership: `/download`, `/result`, `/transcript`, `/analysis`, the
`/video-restore/:id/results|result/:name`, `/image-restore/:id/results|result/:id`
and `/document-scan/:id/results|result` routes answer **404 `{"error":"Job not
found"}`** (identical to a missing job) unless the caller is an operator, the
signed-in owner (`mm_users.id`), or sends the owner's `X-MM-Session-ID`. Inline
media routes (`/result/:jobId`, `/video-restore/:id/result/:name`,
`/image-restore/:id/result/:resultId`, `/document-scan/:id/result`) also accept
`?sid=<session id>` for `<video>`/`<img>`/`<iframe>`. Jobs with no recorded
owner stay open. Owners live in memory with the job. `RESULT_OWNERSHIP_ENFORCE`
(default `true`; `false` logs would-be denials and allows them) is the rollout
switch.

**Absolute URLs (MA08).** Native download managers need absolute links:
`POST /api/download/:jobId/link` and the MM81 mp3 ready response add
`absoluteUrl` (`PUBLIC_API_BASE_URL` + `url`) beside the unchanged relative `url`;
account history rows with a local result add `downloadAbsoluteUrl`
(`PUBLIC_API_BASE_URL` + `/api` + `downloadPath`); presigned `downloadUrl` rows are
already absolute and unchanged.

**Per-user rate buckets (MA08).** The per-route hourly buckets used to key on hashed
IP and session only; behind carrier-grade NAT one busy network exhausted `upload`
60/h/IP for everyone. A signed-in caller with a synced `mm_users` row now gets ONE
bucket `...:user:<hash(user id)>:<route>:hour` with the route's session limit, and
429 bodies / `server_rate_limited.scope` say `user`; anonymous and unsynced callers
keep IP + session. `RATE_LIMIT_PER_IP_BURST_AUTHED` raises the global burst for a
verified principal (still keyed per IP). Ordering finding: `OptionalFirebaseAuth`
and `TierContext` used to be installed on the `/api` group, AFTER the engine-level
`GlobalIPRPS` and `routeLimitDispatcher`, so `ResolveTier` returned "no resolver"
inside the limiter and the operator `RouteExempt` was dead code (operators were
rate-limited like everyone). Both now run at engine level (for `/api/` paths only)
before the limiters; the operator exemption works as designed since this change.

**Signed download links (MM80).** Large results (an 87-minute vocal-removal WAV
is ~880 MB) cannot go through the UI's old `fetch` + `blob()` path: nothing
reaches the browser's download manager until every byte sits in page memory, and
tab memory limits kill it silently. The UI now calls `POST
/api/download/:jobId/link` with its identity headers and navigates to the
returned `url`, so the browser downloads natively (progress, pause/resume via
Range). The token is AES-256-GCM sealed (`internal/dllink`) with the job id as
authenticated data: it names one job, expires after `DOWNLOAD_LINK_TTL_SECONDS`,
cannot be edited, and keeps the session/visitor ids it carries (for
`server_download_served` attribution) unreadable. No Firebase token ever enters a
URL. The header path (`X-MM-Session-ID` / `Authorization`) is unchanged, so an old
UI keeps working.

**Vocal stem format (MM81).** `isolate_vocals` / `remove_vocals` with no format or
`"auto"` follow the input: lossy (mp3, m4a/aac, ogg, opus, ac3) stays in its format,
lossless (wav, flac, aiff, alac) becomes FLAC, video input becomes MP3. `/upload`
rewrites `auto` to the concrete format before the job exists (ffprobe only for
ambiguous containers such as `.m4a`, which may be ALAC), so history, the download
name and `server_download_served.output_format` all show the real format. Stems
are encoded at 320k for MP3/AAC; WAV stays `pcm_s16le`, FLAC `flac`. An explicit
`format: "wav"` (old UIs) is unchanged. A stem job on a video now runs the audio
path and returns an audio stem.

**Download as MP3 (MM81).** For an existing WAV result, `POST
/api/download/:jobId/mp3` encodes the finished file once to
`OUTPUT_DIR/<jobId>/derived.mp3` (written as `derived.mp3.part`, then renamed) and
answers with a signed link for it; repeat clicks reuse the cache. The encode state
is in memory: a restart mid-encode forgets it and the next click starts again
(the temp file is overwritten). The cached file is ledgered as kind
`derived_file` (locator `<jobId>/derived.mp3`, parent = the job id, created on
the job's own clock so it expires with the result); the output_dir sweep and a
job delete remove it with the directory. **Migration** `20261028002_derived_file_kind`
widens the `mm_retained_objects` kind CHECK; run it before this build serves
traffic or the ledger write fails (logged `retention_register_failed`, the MP3 is
still served and is removed with its directory).

**Failure modes:**

| Symptom | Cause | Recovery |
| --- | --- | --- |
| `Converted file not found` (404) | The file was deleted from `OUTPUT_DIR` before download. | Cron retention; rerun the job. |
| "Download as MP3" answers `{status:"failed"}` | ffmpeg could not read the WAV (log line `download mp3: job <id>: ...`). | Check the API log; the visitor can click again (each POST retries). |
| `retention_register_failed kind=derived_file` | Migration `20261028002_derived_file_kind` not applied. | Run `go run ./internal/migrations up`. |
| A signed link answers 404 `Job not found` | Token expired (> `DOWNLOAD_LINK_TTL_SECONDS` between click and request), the API restarted with `DOWNLOAD_LINK_SECRET` unset, or the link was used for another job. | Click Download again (mints a fresh link); set `DOWNLOAD_LINK_SECRET` to survive restarts. |
| Large download stalls at a few MB | A proxy buffering the response (nginx `proxy_buffering`, `proxy_max_temp_file_size`). | Signed-link responses send `X-Accel-Buffering: no`; check nginx honors it and `proxy_read_timeout` is not tiny. |
| Presigned URL returns 403 SignatureDoesNotMatch | Clock skew on the API host vs S3. | `timedatectl status`; sync NTP. |
| Presigned URL returns 403 AccessDenied | IAM role lacks `s3:GetObject` on `results/*`. | Add the policy. |
| Presigned URL returns 404 NoSuchKey | The tarball never made it to S3 (PutObject failed earlier). | Check the job's `stages[].message` for `uploading_result`. |

---

### 7.12 Motion / vector (MM43)

"Motion" is the brand; everything here is `vector` (ADR-0012, design
`docs/design/MOTION_SVG_ANIMATOR.md`). Editing happens in the browser; the API
stores signed-in users' projects and counts exports. **Deploy:** run migration
`20261025002_vector_projects` on the server (`go run ./internal/migrations up`)
before this build serves traffic: until then every `/api/vector/*` write fails
(project routes 503, the export counter fails closed with 503), and the sweeper
leaves `vector_project` ledger rows it cannot write.

- **Tables.** `vector_projects` (sanitized `document` jsonb up to
  `VECTOR_MAX_DOC_BYTES`, `revision`, `thumbnail_key`; `owner_uid` = `mm_users.id`;
  `anon_owner` reserved, never written in v1) and `vector_exports` (one row per
  counted export: `owner` = `<user|session|ip>:<key>`, `tier`, `format`, `height`,
  `fps`, `duration_ms`, optional `project_id`; no FK, so deleting a project keeps
  its export history; account deletion rewrites `owner` to `deleted`).
- **Counter.** `POST /api/vector/exports` runs the pure `vector.CheckExport`
  (format lock, then caps), then increments `mm_usage_counters` metric
  `vector_export` and inserts the `vector_exports` row **in one transaction**; a
  call over the limit rolls back, so a refused call writes no row and does not
  count. Day = UTC date; it resets at UTC midnight (`resetsAt`). The browser runs
  the exporter only after a 200, so **a cancelled or failed export still consumed
  its unit** (no refunds). The counter fails closed (503) when the DB is down.
  Operator is never counted (a row is still written, `tier = 'operator'`).
- **Inspect usage.**
  ```sql
  -- today's counts per subject
  SELECT subject_kind, subject_key, count FROM mm_usage_counters
   WHERE metric = 'vector_export' AND day = (now() AT TIME ZONE 'UTC')::date ORDER BY count DESC LIMIT 50;
  -- one user's exports (owner is "user:<mm_users.id>")
  SELECT created_at, format, tier, height, fps, duration_ms, project_id FROM vector_exports
   WHERE owner = 'user:' || $1 ORDER BY created_at DESC LIMIT 50;
  -- format mix, last 7 days
  SELECT format, tier, count(*) FROM vector_exports WHERE created_at > now() - interval '7 days'
   GROUP BY 1, 2 ORDER BY 3 DESC;
  ```
  Grant a user extra exports today (support): `UPDATE mm_usage_counters SET count = 0
  WHERE metric = 'vector_export' AND subject_kind = 'user' AND subject_key = $1 AND
  day = (now() AT TIME ZONE 'UTC')::date;`
- **What a 429 `vector_export_limit` means (MM49).** The caller spent today's
  `TIER_<T>_VECTOR_EXPORTS_PER_DAY` (2 / 5 / 30 / 150 by default). The body says
  `tier`, `limit`, `used`, `resetsAt` (next UTC midnight) and `upgradePath`
  (`signup` for anonymous, `premium` for free, `pro` for Premium, `""` for Pro and
  operator). Nothing was written for the refused call. The editor shows "Upgrade
  to Pro" for Premium, "Upgrade to Premium" below, and nothing for Pro. A 403
  `vector_format_locked` names the lowest public tier with the format in
  `upgradePath` (MP4/WebM/PNG sequence: `pro`). Read `vector_exports` (queries
  above) for the caller's history: `tier` is the tier at count time, so a user who
  upgraded mid-day shows both.
- **Analytics (MM49).** Every 200 emits `server_vector_export_counted {format,
  tier}` through `internal/analyticsemit` (needs `ANALYTICS_INGEST_URL` +
  `ANALYTICS_SERVER_KEY`, and the caller's `X-MM-Visitor-ID` + `X-MM-Session-ID`;
  the editor sends the visitor id only with analytics consent, so consent-less
  exports are counted in `vector_exports` and skipped by the emitter as
  `skipped_no_identity`). `vector_exports` is the ground truth; the admin
  `/motion` page compares it with the client's `vector_export_completed`.
- **Sanitizer (MM49).** `PUT /api/vector/projects/:id` also checks `loop`
  (boolean), `motionPath` extras (`pathId` id pattern, `d` path-data characters,
  `autoOrient` boolean) and keyframe value kinds per property (`d` path data;
  `motionPath`, `strokeDashoffset`, `filter.blur`, `gradientStop[i].offset`
  numbers; stop colours the colour grammar). A 422 `vector_doc_invalid` with
  `path` names the field.
- **Thumbnails.** S3 key `vector/<ownerUid>/<projectId>/thumb.png` (prefix
  `vector/`, in every sweeper's allowed prefixes), presigned PUT pinned to the
  declared size (max 512 KB) and `image/png`. The key is server-built from ids,
  and a save only accepts that exact key, so one user can never point a project at
  (or overwrite) another user's object. Add `vector/` to the S3 lifecycle backstop
  rules next to `studio/` (Mitch, one-time).
- **Retention.** Each project is a ledger row of kind `vector_project`
  (`mm_retained_objects`), its thumbnail an `s3_object` row with the same
  `project_id`. The sweeper, `DELETE /api/vector/projects/:id`, delete-all,
  account deletion (projects step) and the account export (`projects.json`
  `kind: "vector"`, `files.json`) all cover them.
- **A user reports a 409 loop** ("This project changed in another tab or
  device" keeps coming back). Each save must send `If-Match` = the `revision` from
  the last 200 (or the `currentRevision` from the 409 to take over). A loop means
  a second open tab/device keeps saving: ask them to close the others. Check the
  row: `SELECT revision, updated_at FROM vector_projects WHERE id = $1;` — if
  `updated_at` keeps moving while they are idle, another client is autosaving.
  Never reset `revision` by hand (it would make the other client's stale save
  win). There is no server version history in v1; the browser keeps an
  IndexedDB draft until a save succeeds.
- **MM96 render, masks and heal.** Code: `scripts/server/photo_render.py` (renderer + `--selftest`), `internal/services/photo_render.go` (decode -> script -> encode -> exiftool), `internal/services/photo_ai.go` (rembg + LaMa through the GPU scheduler), `internal/handlers/photo_render.go` (routes). The export worker: `convert <src>[0] -auto-orient -colorspace sRGB -depth 16 PNG48|PNG64:base.png` (PNG64 only when the source has alpha) -> `python photo_render.py --input base.png --doc doc.json --masks <projectDir>/masks --out rendered.png [--max-megapixels N] --progress` under `cmdaudit` (`progress 0.35` lines feed the job progress) -> `convert rendered.png ... <name> (retouched).<ext>` (jpg flattens on white; webp/avif `-quality`; tiff 8-bit zip; png keeps alpha) -> `exiftool` (`keep`: copy the original's tags and reset Orientation to 1; `strip`: `-all=`). The project render base is the last `heals[]` entry whose `baseRef` is a server `bases/<hash>.png` that exists, else `original.<ext>` (`local:` refs are a guest's browser-local base and are skipped). Doc shape additions: `heals[]` = `{id, maskRef?, baseRef?}` (at least one), top-level `masks` = `{<id>: Mask}` (<= 64, empty = absent), `layer.mask` = `null | Mask | {ref}`.
- **MM96 failure rows.** *python not found / `photo_render_unavailable`*: `PHOTO_PYTHON`/`PHOTO_RENDER_SCRIPT` missing, `capabilities.render` false (restart after installing: the flags are cached). *selftest FAIL*: goldens drifted from the script; rerun the UI's `npm run photo:goldens`, copy the folders, or fix the math (never loosen a tolerance silently: design §3.3). *LaMa mask size mismatch*: 400 `photo_mask_size`; the client painted on a different base than it named. *rembg OOM / CUDA out of memory*: subject mask 502; see section 8 (the slot is `rembg[photo]`, VRAM from `AI_VRAM_MIB_REMOVE_BACKGROUND`). *Heal job failed*: `Heal failed: ...` in the job error, `ai_ops` refunded, no row and no file; LaMa runs with `AI_LAMA_PYTHON` + `AI_REMOVE_OBJECT_SCRIPT` under the `lama[photo]` slot (`AI_VRAM_MIB_REMOVE_OBJECT`). *Export failed*: `Export failed: photo_render.py exit N: <stderr tail>` (500 chars, path-redacted), `ops` refunded.
- **Sanitizer refusals.** 422 `vector_doc_invalid` carries `code` and `path`
  (e.g. `unsafe_content` at `layers[3].markup`). The Go sanitizer
  (`internal/vector`) mirrors the UI's Zod model; both are pinned by the shared
  fixtures in `internal/vector/testdata/` (byte-identical copies of
  `media-manipulator-ui/lib/vector/fixtures/`). A refusal of a document the
  editor produced means the two sides drifted: compare against the fixtures.
- **Vectorize.** Same potrace path as the image-format tool; missing `potrace`
  surfaces as the job error "vectorization is unavailable on this server".

### 7.13 Darkroom preview proxies (MM70)

- **Encode.** Every video preview proxy (`<assetId>_proxy.mp4`, ingest) and reversed proxy (`<assetId>_proxy_reversed.mp4`) is H.264 at `CONTENT_STUDIO_PROXY_HEIGHT` (default 720), 2 Mb/s, with a **fixed 1 s keyframe cadence** (`-force_key_frames expr:gte(t,n_forced*1) -g 60`, plus `-forced-idr 1` on nvenc; `videoProxyEncodeArgs` in `internal/services/studio_ingest.go`). Before MM70 the GOP was the encoder default (~8-10 s), so every preview seek fetched and decoded seconds of video. The export encode is unchanged.
- **Existing assets** keep their old long-GOP proxies until they are rebuilt (MM71, below). The preview fix in the UI (MM70) works with both.
- **Serving.** `GET /api/studio/assets/:id/proxy|proxy-reversed|sprite` now answer `Cache-Control: private, max-age=604800` with S3's `ETag` / `Last-Modified`, so the browser can reuse proxy ranges it already fetched. These keys are write-once: a rebuild writes a new key, never overwrites one in place. Originals (`/file`) keep `max-age=3600`.
- **Proxy generations (MM71).** A video proxy key carries its generation: `<assetId>_proxy.mp4` is generation 0 (written before MM71, keyframe cadence unknown); `<assetId>_proxy_g<N>.mp4` is generation N >= 1 with the 1 s cadence (new imports are `_g1`, each rebuild is N+1). A reversed proxy follows its source: `<assetId>_proxy_g<N>_reversed.mp4` (generation 0 keeps `<assetId>_proxy_reversed.mp4`). Video assets in every asset response carry a derived `proxyGeneration` (no column, no migration). The editor fetches `/proxy?v=g<N>` (the server ignores `v`), so each generation is its own browser cache entry.
- **Rebuild endpoint (MM71).** `POST /api/studio/assets/:id/rebuild-proxy`, empty body. Owner-scoped with the MM24 strict rule (as `DELETE /assets/:id`): 401 with no account and no session header, 404 for a stranger or a missing asset. 400 for a non-video asset, 409 while the asset has no proxy yet, 503 without database or S3. 200 `{asset, jobId, proxyGeneration}`: `asset` is the row as it is now, `proxyGeneration` is what it will have when the job completes. Idempotent per asset: while a rebuild runs, a repeat answers 200 with the SAME `jobId` (process-local registry; the compare-and-set below is the cross-restart guard). Watch the job on `/api/job/:jobId`; its result URL is `/api/studio/assets/:id/proxy?v=g<N>`. Job mode/tool `studio_proxy_rebuild` (`server_job_*` carry it). Rate limit: route key `studio_asset_rebuild_proxy`, the transcode bucket (`RATE_LIMIT_TRANSCODES_PER_SESSION_PER_HOUR` default 10, `..._PER_IP_PER_HOUR` 20), like `reverse-proxy`; the operator tier is exempt. At most 2 rebuild encodes run at once per API process (`studioProxyRebuildConcurrency`); the rest wait in `pending`.
- **What a rebuild does.** Downloads the ORIGINAL to `uploads/<jobId>/rebuild/`, re-encodes with the ingest proxy argv (`buildVideoProxyArgs`, MM70's `videoProxyEncodeArgs`; the export encode is untouched), uploads to the next generation key and registers it in the retention ledger with the original as parent (so it expires and is deleted with the asset, like every proxy). Then ONE statement swaps the row: `s3_key_proxy` moves to the new key only if it still holds the key the rebuild started from, and `s3_key_proxy_reversed` is cleared (it was built from the old proxy; the editor requests a new one for clips that use reverse). The sprite is untouched. Only after that swap are the old proxy and the old reversed proxy retired: each one's `s3_object` ledger row is expired and swept inline (`ExpireNow` with the new `LedgerFilter.S3Key`), and a pre-ledger key is deleted directly (only under `CONTENT_STUDIO_S3_PREFIX`). If the encode fails, or the swap finds the row changed or gone, the NEW key is retired instead and the asset keeps its old proxy. A failed retire is logged (`studio rebuild: ...`) and left to the sweeper / S3 lifecycle rule; it never fails the job.
- **Deploy (MM71).** No migration, no new env var. The UI action needs this API: the media bin offers it only for video assets whose `proxyGeneration` is 0, so an older API (no `proxyGeneration`) hides it, and a missing route answers "not available on this server" without touching the asset. Deploying the API alone changes nothing for the current UI (new imports are named `_g1`, which an old UI fetches by asset id as before).
- **Rate limit.** Every preview seek is a Range request. `RATE_LIMIT_PER_IP_BURST` (default 20/s per IP, all routes) is enough for the fixed preview (at most about 2 seeks per second per element), but a 429 on `/proxy` in the access log during playback means the burst is too low for that user.

### 7.14 Video summary (MM74)

Design `docs/design/VIDEO_SUMMARY.md`, ADR-0014. Code: `internal/services/video_summary.go` (pipeline), `video_summary_plan.go` (frame plan, windows, input budget), `vlm.go` (frame + Ollama helpers shared with the analysis queue), `internal/handlers/video_summary.go` (routes).

- **Job.** `mm_conversion_jobs.tool = video_summary`, mode `summarize`, `server_job_*` with tool `video_summary` (no new event, no new table). Stages on `/api/job/:id` (`stages[]`, `currentStage`): `probe`, `audio`, `frames`, `vision`, `synthesis`, `render`. A queued job's `probe` stage message says how many summaries are ahead. `audio` and `frames` run in parallel; `vision` needs both; `synthesis` starts strictly after them so the text model never shares VRAM with Whisper or the VLM.
- **Stages.** `probe`: `ProbeVideoReport` (cover art and still-image codecs are not video, MM73). `audio`: 16 kHz mono WAV, `whisper-ctranslate2` through the shared GPU scheduler (`WHISPER_CT2_*`, `WHISPER_CT2_DEVICE_INDEX=0`) under a `TaskWhisper` lease; writes `transcript.json`. `frames`: one ffmpeg pass `select='gt(scene,0.30)',showinfo` for the cuts, then Go plans the frames (floor `max(2 s, duration / budget)`, gaps filled, evenly spaced subset over budget, even interval with no cuts) and extracts each at 768 px as `frames/frame_<seconds>.jpg`. `vision`: batches of 4 frames to `OLLAMA_VLM_MODEL` with only that window's transcript lines, `format: json`, one repair retry, `TaskVLM` lease; a batch still invalid is skipped with a caveat; writes `vision_notes.json`. `synthesis`: one call to `OLLAMA_SUMMARY_MODEL` (or the deep model), schema-validated, exactly one repair retry, `keep_alive 0`. `render`: `summary.json` + `summary.md`; `resultUrl` `/api/summarize/<id>/result?format=md`, `resultFileName` `summary.md`, `resultMime` `text/markdown`.
- **Input paths.** Audio only (incl. MP3 with cover art): `frames`/`vision` skipped, caveat "Audio only". Video without an audio track: `audio` skipped. Audio with no speech: frames only, caveat "No speech detected". Neither audio nor a usable picture: 422 `no_audio_or_video` before the job exists (refunded).
- **Failures** set a user-safe `error` on the job (e.g. "The summary model returned an invalid summary twice", "The vision model is not available right now", "Transcribing the speech took too long") and refund the `ai_ops` unit (MM73). Raw causes are logged as `video-summary job <id>: ...`.
- **Download.** `/api/download/:jobId` (the link account History lists, also after an API restart) serves `summary.md` as `<name>_summary.md`; `summary.json` only via `/api/summarize/:jobId/result?format=json`.
- **Files** (all in `outputs/<jobId>/`, the job's existing retention unit): `summary.md`, `summary.json`, `transcript.json`, `vision_notes.json`, `frames/`. The upload dir is removed when the job ends.
- **Host facts (verified over SSH 2026-10-28).** Two RTX 5080 16 GB. Both existing Ollama daemons are pinned to **GPU 1**: `ollama.service` (:11434, `OLLAMA_URL`, pinned by UUID) and `ollama-mm-doc.service` (:11435, `DOCUMENT_SCAN_OLLAMA_URL`, pinned by index), both `OLLAMA_KEEP_ALIVE=0`. Whisper runs on **GPU 0** (`WHISPER_CT2_DEVICE_INDEX=0`). `qwen3-vl:8b-instruct-q8_0` (9.8 GB) and `qwen3.5:9b-q8_0` both load on GPU 1, one after the other. `qwen3.8:27b` (17 GB, about 20 GB with KV cache) cannot split across the two cards from a pinned daemon and spills to RAM; it needs the third, unpinned daemon below and is used only for `deep` synthesis.
- **Turn it on (9B, works today).** API `.env`: `SUMMARY_ENABLED=true`, `OLLAMA_SUMMARY_MODEL=qwen3.5:9b-q8_0`; restart the API; `ollama list` must show `qwen3.5:9b-q8_0` and `qwen3-vl:8b-instruct-q8_0`. Check `curl -s localhost:59997/api/summarize/capabilities` says `"enabled":true`.
- **Third daemon for the 27B (optional, Mitch).** `/etc/systemd/system/ollama-mm-summary.service`, the shape of `ollama-mm-doc.service` but with NO `CUDA_VISIBLE_DEVICES`:

  ```ini
  [Unit]
  Description=Ollama (Media Manipulator summary, sharded across both GPUs)
  After=network-online.target

  [Service]
  User=ollama
  Group=ollama
  ExecStart=/usr/local/bin/ollama serve
  Environment="OLLAMA_HOST=127.0.0.1:11436"
  Environment="OLLAMA_KEEP_ALIVE=0"
  Environment="OLLAMA_MODELS=/usr/share/ollama/.ollama/models"
  Restart=always
  RestartSec=3

  [Install]
  WantedBy=multi-user.target
  ```

  Copy `ExecStart` from the existing unit if the binary lives elsewhere. `sudo systemctl daemon-reload && sudo systemctl enable --now ollama-mm-summary`.
- **27B benchmark (gate for deep).** With :11434 and :11435 idle (`ollama ps` empty on both) and no Whisper job: `OLLAMA_HOST=127.0.0.1:11436 ollama run qwen3.8:27b --verbose "Summarise the following transcript in 150 words, then list 5 chapters with timestamps:" < sample-6k-tokens.txt`, then `OLLAMA_HOST=127.0.0.1:11436 ollama ps`. Pass: eval rate **>= 12 tokens/s** and `100% GPU` split over both cards. Then load `qwen3-vl:8b-instruct-q8_0` on :11434 and re-run to see the contended number. Only on a pass: `.env` `OLLAMA_SUMMARY_DEEP_MODEL=qwen3.8:27b`, `OLLAMA_SUMMARY_DEEP_URL=http://127.0.0.1:11436`, restart; capabilities then report `"deep":true`. Under 12 t/s leave both unset: `deep` stays off and runs as `standard`.
- **Model swaps.** The VLM and the 9B share the GPU-1 daemon with `KEEP_ALIVE=0`, so a job pays two loads (the pipeline keeps the VLM loaded across its own batches with `keep_alive 2m` and releases it on the last batch). Record load times when measuring.

### 7.15 Aperture projects (MM95)

Design `docs/design/PHOTO_EDITOR.md` §6, ADR-0017. "Aperture" is the brand; every identifier is `photo`. Code: `internal/photo` (PhotoDoc sanitizer + fixtures), `internal/handlers/photo.go`, `internal/telemetry/photo_store.go`, `internal/services/photo_ingest.go` + `image_derivatives.go`, `internal/retention` (`photo_project`). Run migration `20261103001_photo_projects` before this build serves traffic (until then every create fails 503 and the `photo_project` ledger rows it cannot write are skipped).

- **Tables.** `photo_projects` (sanitized `doc` jsonb up to `PHOTO_MAX_DOC_BYTES`, `revision`, the original's `original_ext/width/height/bytes`, `has_alpha`, `status ingesting|ready|failed`, `error`, `deleted_at`) and `photo_derivatives` (MM96's cached masks and heal bases, unique `(project_id, kind, params_hash)`, cascade). `owner_user_id` is the `mm_users` uuid with `ON DELETE CASCADE`.
- **Ingest.** `POST /api/photo/projects` creates the row (`ingesting`), writes the ledger row, saves `original.<ext>` exactly as uploaded, then `PhotoIngest`: `identify -format "%w %h %[EXIF:Orientation]"` for the oriented size (orientations 5-8 swap), the megapixel ceiling, `convert ... -auto-orient -colorspace sRGB -resize 1920x1920> -strip` for `proxy` and 320 px for `thumb` (the same argument lists as Darkroom, `image_derivatives.go`; ImageMagick 6 `convert`/`identify` are used when `magick` is not on PATH). Alpha sources get PNG derivatives, others JPEG. A megapixel refusal discards the project completely (soft delete, ledger expire, directory removed); any other failure keeps the row as `failed` with the reason in `error`.
- **Expected bytes per project.** `original` as uploaded (a 24 MP JPEG is 8-15 MB, a 120 MP TIFF can be 700 MB) + a proxy of 0.3-1.5 MB + a thumbnail of 10-30 KB, plus MM96's masks (one 8-bit PNG per AI mask) and heal bases (a PNG at base resolution, tens of MB at 120 MP). Plan disk for the Premium 50-project cap and Pro's unlimited; the ledger and retention setting bound it.
- **Retention.** One ledger row per project, kind `photo_project`, locator = project id (the directory name), `project_id` = the id. The sweeper removes `<PHOTO_DIR>/<id>` (the locator must be exactly one safe segment; anything else fails the row, nothing is deleted), then the project row (derivatives cascade). `DELETE`, delete-all and account deletion go through the same path; `deleteUserPhotoProjects` is the backstop and the `mm_users` foreign key the last. The orphan walker reaps a `PHOTO_DIR/<id>` with no live `photo_project` row after the upload window (24 h); it skips the photo root entirely when the ledger is unavailable. Account export `projects.json` lists `kind: "photo"`.
- **Failure rows.** `status = 'failed'` with `error` = a project whose ingest died (a corrupt file, a missing ImageMagick delegate for HEIC/AVIF, a timeout). The directory stays for inspection until retention sweeps it; the owner can delete it. `SELECT id, owner_user_id, error, created_at FROM photo_projects WHERE status = 'failed' ORDER BY created_at DESC LIMIT 20;`. A `ingesting` row older than ~2 min is a crashed ingest (the process died mid-request): delete it.
- **Claim.** There is no anonymous-to-account claim in MM95: anonymous visitors have one browser-local project (IndexedDB) and MM96's stateless routes; on sign-in the client uploads the local photo with `POST /api/photo/projects` (a normal create, subject to the cap).
- **Sanitizer refusals.** 422 `photo_doc_invalid` carries `code` and `path`. `internal/photo` mirrors the UI's Zod model; both are pinned by the fixtures in `internal/photo/testdata/` (byte-identical copies of `media-manipulator-ui/lib/photo/fixtures/`, README = the field-by-field spec). Out-of-range numbers are clamped, not refused; unknown `version`, layer `type`, mask `kind`, bad ids, bad curves and oversize brushes are refused.
- **Smoke test.** See section 12.10.

**Aperture presets (MM103).** Table `photo_presets` (migration `20261103002_photo_presets`: also widens the ledger kind CHECK with `photo_preset`; written, not run). Code: `internal/photo/layers.go` (`SanitizeLayers`, `PresetLimits`), `internal/handlers/photo_presets.go`, `internal/telemetry/photo_preset_store.go`.
- **Deploy order:** migration, then API, then UI. The UI's presets panel falls back to the browser store when the routes answer 404/503, but run the migration first: without it every preset route is a 500/503.
- **Retention.** One ledger row per preset, kind `photo_preset`, locator = `project_id` = the preset id, written with `keep_with_account` (`expires_at` = the 9999 sentinel): presets are settings and never expire by time; they are excluded from window re-stamps and the shrink preview. The sweeper removes `<PHOTO_DIR>/presets/<ownerUserId>/<id>.png` (both segments must be safe) then the row. `DELETE`, account delete (`DeleteUserProjects` → `deleteUserPhotoPresets`, the `mm_users` cascade as backstop) and the account export (`presets.json`, with layers, no thumbnails) all use the same rows. The orphan walker skips `PHOTO_DIR/presets`.
- **Playbook.** Cap questions: count with `SELECT owner_user_id, count(*) FROM photo_presets WHERE deleted_at IS NULL GROUP BY 1 ORDER BY 2 DESC LIMIT 20;` and change `TIER_<T>_PHOTO_PRESETS`; lowering a cap never deletes presets, it only blocks new ones. A thumbnail that is missing on disk is a 404 on the GET and nothing else. To drop everything of one user by hand, delete the user's presets rows and `rm -r <PHOTO_DIR>/presets/<userId>`.
- **Smoke curls** (signed in, `$T` = Firebase ID token): `curl -s -H "Authorization: Bearer $T" $API/api/photo/presets`; `curl -s -X POST -H "Authorization: Bearer $T" -H 'Content-Type: application/json' -d '{"name":"Smoke","layers":[{"id":"a","type":"exposure","params":{"ev":0.5}}]}' $API/api/photo/presets` (201, note `id`); `curl -s -X PUT -H "Authorization: Bearer $T" -H 'If-Match: 1' -d '{"name":"Smoke 2"}' $API/api/photo/presets/$ID` (200, revision 2); `curl -s -X DELETE -H "Authorization: Bearer $T" $API/api/photo/presets/$ID`; anonymous `curl -s -o /dev/null -w '%{http_code}' $API/api/photo/presets` must print 401.

### 7.16 Medi assistant (MM104)

Wire format (SSE over POST, `data: {json}\n\n`, `: ping` every 15 s): `meta {conversationId|null, turnId, model}` → `delta {text}` / `tool {name, status}` → `edits {callId, summary, ops}` / `action {callId, kind, label, params}` / `ask {callId, question, choices}` → `usage {inputTokens, outputTokens, cachedTokens, costUsd}` → `done {awaiting?:"edit_result", messageId?}`; any failure after `meta` ends with `error {code, message}`.

| Symptom | Check | Fix |
|---|---|---|
| Capabilities say `enabled:false` | `journalctl -u media-manipulator-api.service \| grep assistant` for "ASSISTANT_OPENROUTER_API_KEY is not" | Set `ASSISTANT_ENABLED=true` **and** the key; with `ASSISTANT_OPERATOR_ONLY=true` only the operator sees it. |
| Every chat is `error {code:"upstream"}` | Log line `assistant: upstream failed` (the HTTP status and OpenRouter's message are there; never shown to users) | 401: key wrong/revoked. 402: the key's credit limit is spent. 404 "No endpoints found": `provider.order` + `data_collection:"deny"` left no provider for the model; check the model on openrouter.ai and `ASSISTANT_PROVIDER_ORDER`. Units were refunded. |
| Copilot `503 assistant_paused`, guide gives "short break" answers | `SELECT sum(cost_usd) FROM assistant_usage_events WHERE created_at >= date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC';` | Expected at the cap (default $10/day); resets 00:00 UTC. Raise `ASSISTANT_DAILY_SPEND_CAP_USD` only deliberately. |
| `error {code:"invalid_ops"}` | The model's ops failed the surface's op schema twice | A prompt/recipe gap (MM106 evals); nothing reached the document, the unit was refunded. |
| `error {code:"tool_limit"}` | The model kept calling `search_help` | Usually a knowledge gap (MM105); `ASSISTANT_TOOL_MAX_ROUNDS` bounds it. |
| Low cache hit (`cached_tokens` ≈ 0) | `SELECT surface, sum(cached_tokens)::float / nullif(sum(input_tokens),0) FROM assistant_usage_events WHERE created_at > now() - interval '1 day' GROUP BY 1;` | Block 1 (persona + capsule) must stay byte-stable; it is only cached above Anthropic's minimum prompt length. Since MM105 every capsule is well above it (guide ≈ 6.2k tokens, photo ≈ 4.5k, studio ≈ 2.4k, vector ≈ 1.1k on top of the persona). |
| `409 stale_edit_result` | The client sent an `editResult` for an old or answered call | Client bug (MM107/MM108); the turn is already closed. |
| Guide answers "I'm Medi, the Media Manipulator guide, so I stick to the site…" to a real question | The scope gate (`EmbeddedKnowledge.InScope`, `internal/assistant/knowledge.go`) found no site, media-craft or language term | Add the missing word to a doc's keywords in the UI registry (or `siteVocabulary` / the alias table for a language gap), re-export (below). No model call was made, nothing was charged. |
| Boot log `assistant: knowledge corpus failed to load` | The embedded export is malformed | Re-run the export from a clean UI `main` and redeploy; Medi keeps working on the stub (no docs, everything in scope) meanwhile. `assistant: knowledge loaded docs=N` is the healthy line. |

#### Regenerate Medi's knowledge (MM105)

Medi's knowledge (`internal/assistant/knowledge/`, embedded with `go:embed`) is **generated** from the web app's registries: tool pages, routes, the Darkroom effect registry, Motion's animators and track properties, Aperture's `LAYER_PARAMS`, masks, looks and shortcuts, the 18 locales' tool and page names. Never edit it by hand; fix the exporter (`media-manipulator-ui/lib/assistant/knowledgeExport.ts`). After any tool page, editor parameter or locale change ships in the UI:

```bash
cd media-manipulator-ui && npm run export:medi          # writes ../media_manipulator_api/internal/assistant/knowledge/
cd ../media_manipulator_api && go test ./internal/assistant && git add internal/assistant/knowledge && git commit -m "Medi: refresh knowledge"
```

`npm run export:medi -- --check` exits 1 when the API copy is stale; the UI test `lib/assistant/knowledgeExport.test.ts` fails the same way when both repos are checked out side by side. Plan numbers are never exported (the API injects the live `/api/tiers` values per request), and a sentence stating a price or a per-plan limit is replaced by a pointer to the live block. Deploy the API to ship new knowledge.

#### Op schemas and the Aperture copilot (MM108)

`internal/assistant/ops/schema/photo.json` is the JSON Schema of the Aperture copilot's op list, generated in the web app from `lib/assistant/ops/photo.ts`. Never edit it by hand. After an op change in the UI:

```bash
cd media-manipulator-ui && npm run export:ops            # writes the UI copy and ../media_manipulator_api/internal/assistant/ops/schema/photo.json
cd ../media_manipulator_api && go test ./internal/assistant && git add internal/assistant/ops/schema && git commit -m "Medi: photo op schema"
```

Both repos fail a test when the copies differ. To switch the Aperture copilot on after its eval passes: `ASSISTANT_COPILOT_SURFACES=photo`, restart the API (`capabilities.copilot.surfaces` and `editSurfaces` then list `photo`, and the Aperture toolbar shows the Medi button). Troubleshooting: the button is missing → capabilities do not list `photo` (env, or the API build predates MM108); every edit ends in `invalid_ops` → the API's schema is older than the UI's (`npm run export:ops -- --check`), redeploy the API.

#### The Darkroom copilot (MM109)

`internal/assistant/ops/schema/studio.json` is the Darkroom op list's schema (18 ops), exported the same way (`npm run export:ops` writes both copies). Darkroom edits land as one undo step through the editor store's `applyAssistantOps`, and `TestSanitizeTracks_MediStudioOutputUnchanged` (`internal/models`) proves that what Medi writes survives `SanitizeTracks` unchanged. The copilot never appears inside the CreaTV embed. To switch it on after its eval passes: add `studio` to `ASSISTANT_COPILOT_SURFACES` (e.g. `photo,studio`) and restart the API; the Darkroom toolbar then shows the Medi button (Cmd/Ctrl+J). Troubleshooting: the button is missing → capabilities do not list `studio`; edits refused with "track V1 is locked" → the user locked that track (by design).

#### The Motion copilot and templates (MM110)

`internal/assistant/ops/schema/vector.json` is the Motion op list's schema (UI `lib/assistant/ops/vector.ts`), regenerated by the same `npm run export:ops` (`TestVectorOpsSchemaMatchesUI` fails when the copies differ). `internal/vector/testdata/templates/*.json` are byte copies of the UI's Templates goldens (`lib/vector/fixtures/templates/`); `TestTemplateGoldens` proves the sanitizer keeps every template document unchanged, and `TestTemplateGoldensMatchUI` that the copies match. After a template change in the UI: `UPDATE_VECTOR_FIXTURES=1 npx vitest run lib/vector/templates.test.ts`, then copy the six files here.

To switch the Motion copilot on after its eval passes: add `vector` to `ASSISTANT_COPILOT_SURFACES` (e.g. `photo,vector`), restart the API; the Motion top bar then shows the Medi button (Ctrl/Cmd+J). The **Templates** menu needs nothing: it is part of the editor for every user. Troubleshooting: Medi button missing → capabilities do not list `vector`; edits end in `invalid_ops` → the API's `vector.json` is older than the UI's, redeploy the API; "after the end (N ms); add set_duration first" in the model's retry is the client refusing a keyframe past the composition length (expected; the model retries with `set_duration`).

#### Recipes and evals (MM106)

**Recipes** are hand-written in the UI (`media-manipulator-ui/content/medi/recipes/<photo|studio|vector|workflow>/<id>.md`) and exported with the rest of the knowledge (`npm run export:medi` → `knowledge/recipes/`). A UI test checks every op, parameter name and range against the editor registries; after a recipe change, regenerate as above.

**Evals** (`cmd/assistant-eval`, cases in `internal/assistant/evals/cases/*.yaml`) call the real models and cost money. They run only when Mitch says yes after reading the estimate. Copilot cases tagged `requires: <surface>` are skipped until that surface's op schema is merged (MM108 photo, MM109 studio, MM110 vector: all three run now). Every photo and vector case has a schema-valid reference answer that passes its grader (`TestPhotoCasesPassableWithRealOps`, `TestVectorCasesPassableWithRealOps`; studio: `studio_cases_test.go`). The run is a guest with no store: nothing is persisted, no allowance is spent, and the shared daily cap is not touched; `--max-usd` (default 2) bounds the run and the key's credit limit backs it.

Run on the API host (the key is only there; `--env-file` loads the service's env into the process and prints nothing):

```bash
ssh mwintrow@100.74.11.69
cd ~/media-manipulator/api && git pull --ff-only     # needs the MM106 merge
/usr/local/go/bin/go run ./cmd/assistant-eval --env-file .env --estimate
/usr/local/go/bin/go run ./cmd/assistant-eval --env-file .env --surface guide --max-usd 1 \
  --i-know-this-costs-money --out /tmp/medi-eval-$(date -u +%F).md
```

**Tool options, dropped files and the routing/options suites (MM116a).** Each tool doc in `internal/assistant/knowledge/tools/` has a sibling `<slug>.options.json` (the form's JSON Schema, or an explicit `none`), generated by `npm run export:medi` in the UI; the API only embeds it. `open_tool` validates `options` against it (bad calls go back to the model once, then `invalid_ops`). `POST /api/assistant/files` (multipart `file`) is the guide's attach route: free, guide-only (404 when Medi or the guide is off), the uploads rate bucket (`RATE_LIMIT_UPLOADS_*`), stored in `UPLOAD_DIR/<uuid>/` with an `upload_dir` ledger row under the caller's retention window, so a dropped file is deleted by the same sweeper and shows in the data export like any upload. Nothing new for ops to configure. Evals: `go run ./cmd/assistant-eval --suite routing --estimate` (130 which-tool cases, 3+ in each of the 18 locales) and `--suite options --estimate` (49 cases grading the form values on `open_tool`); both are guide-only, about $0.0025 a case, and never counted in the default per-surface pass rates (`--record`/`--gate` refuse a named suite).

**Single-tool jobs (MM116b).** `submit_job` is a guide-only client tool that always ends in a confirmation card (`action` kind `confirm_job`); the chat route never creates a job, charges `ops`/`ai_ops` or touches the upload routes (test `TestAssistantChatNeverCreatesAJob`). Nothing to configure: the estimator (`handlers.AssistantJobs`) reads the tier registry, today's counters and `GPUScheduler.Snapshot()`. If the scheduler is disabled (no GPU) GPU tools show queue `unknown`, never a number. Eval: `go run ./cmd/assistant-eval --suite jobs --estimate` (14 cases, about $0.04); `--record`/`--gate` refuse it like the other named suites. New events (analytics service first): `assistant_job_proposed`, `assistant_job_confirmed`.

**Eyes and the adjust suite (MM115).** Editors send `context.metrics` (with the user's message) and `editResult.metricsBefore/After` (with the verify round) while "Let Medi see the preview" is on; both are `{name: number}` maps, <= 4 KB, copilot surfaces only (`invalid_metrics` / `metrics_too_large` otherwise). `analyze_compare` is a server tool (no arguments) that diffs the two readings; `analyze_image|audio|video {fileRef}` are offered when the turn has a dropped file (MM116a sets `Turn.FileRef` and `Engine.Files` from the chat body's `fileRef`). `internal/assistant/analyze` shells out to `ffmpeg`/`ffprobe` (already on the host) with 15 s / 90 s timeouts; its tests generate their fixtures and `t.Skip` when ffmpeg is missing. Run the suite with `go run ./cmd/assistant-eval --suite adjust --estimate` then `--suite adjust --max-usd 3 --i-know-this-costs-money`: 16 multi-round cases, about $0.03 each in practice. `--record` and `--gate` are refused with `--suite` (they compare per-surface single-turn pass rates).

**Weekly flywheel (MM117).** `cmd/assistant-flywheel` turns the week's bad Medi turns into reviewable proposals. It is read-only (a `READ ONLY` transaction, SELECTs only; a test pins both), signed-in conversations only, and conversation text never leaves the host: the report quotes at most 200 scrubbed characters per example (no emails, file names or paths, URLs other than `https://media-manipulator.com`, phone numbers or long digit strings). Signals: thumbs-down, `invalid_ops`, an out-of-scope decline the visitor rephrased within 10 minutes, and (server-side stand-in for "no click") a guide answer with no button or site link that was followed by another message within 10 minutes. **Undo within 60 s and "guide answer, no click" are client events** with no turn or message id in analytics today, so they join only through `--analytics-export <file.jsonl>` (lines `{"signal":"undo_within_60s"|"guide_no_click","turn_id":"..."}` or `"message_id"`); without the file the report says those two signals had no source. Clusters are surface plus the top two retrieved doc ids for the user's message (current corpus). `--label` adds a Haiku (title model) label per cluster: it costs money, so it needs `--i-know-this-costs-money`, `--estimate` prints the cost first, and `--max-usd` (default $0.25) caps it. `--export-routing <file>` writes graded guide routing pairs (open_tool/navigate turns: good = thumbs-up, bad = thumbs-down, error or rephrase) to a local JSONL for a later distillation; it never leaves the host (do not `scp` it).

Run it weekly (Monday, after the ISO week closes), on a scratch copy so the server checkout is untouched:

```bash
# from the workspace root
rsync -a --delete --exclude .git --exclude graphify-out --exclude '.env*' media_manipulator_api/ mwintrow@100.74.11.69:~/medi-flywheel-scratch/
ssh mwintrow@100.74.11.69 'cd ~/medi-flywheel-scratch && /usr/local/go/bin/go run ./cmd/assistant-flywheel --env-file ~/media-manipulator/api/.env --estimate'
ssh mwintrow@100.74.11.69 'cd ~/medi-flywheel-scratch && /usr/local/go/bin/go run ./cmd/assistant-flywheel --env-file ~/media-manipulator/api/.env --week 2026-W46 --out /tmp/medi-flywheel-2026-W46.md'
scp mwintrow@100.74.11.69:/tmp/medi-flywheel-2026-W46.md docs/evidence/
ssh mwintrow@100.74.11.69 'rm -rf ~/medi-flywheel-scratch /tmp/medi-flywheel-*'
```

Add `--label --i-know-this-costs-money` only after reading the `--estimate` line. Then read the report: each cluster has a proposal (new recipe stub, `whenToUse` sidecar fix, or an eval case YAML to paste into `internal/assistant/evals/cases/<surface>.yaml`). Every change is a normal reviewed commit (recipes and sidecars live in `media-manipulator-ui/content/medi/`, then `npm run export:medi`); the flywheel never edits a prompt, recipe or case itself.

**Prompt version and recorded runs (MM113).** `assistant.PromptVersion()` is the first 12 hex of a SHA-256 over the persona, every surface intro, the four capsules, `knowledge/index.json` and every `ops/schema/*.json`, computed once at startup. It is logged at boot (`assistant: knowledge loaded … promptVersion=`), returned by `GET /api/assistant/capabilities` (`promptVersion`) and the `meta` SSE event, stored in `assistant_messages.prompt_version` and `assistant_usage_events.prompt_version`, and printed by every eval run. Any edit to those inputs changes it; rows from before migration `20261105001_assistant_versions` have NULL. `assistant-eval --record` writes one `assistant_eval_runs` row per surface (needs `DATABASE_URL` in the env file; never run it against a shared DB from tests); `--gate` compares each surface's pass rate with the latest recorded row of that surface, prints that row's prompt version and exits 1 when lower (gate first, then record: `--gate --record`). Without either flag the CLI never opens a database. Support lookup: `SELECT prompt_version, count(*) FROM assistant_messages GROUP BY 1;` pins an answer to a build. Long conversations: past 12 messages the title model appends one paragraph to `assistant_conversations.summary` (usage kind `summary`), refreshed every 8 further messages.

Then copy the evidence file to the workspace (`scp mwintrow@100.74.11.69:/tmp/medi-eval-*.md docs/evidence/`) and triage failures. `--case <id>` and `--repeat N` re-run single cases. The harness refuses without `--i-know-this-costs-money` (exit 2).

### 7.x Retention ledger and user retention setting (MM22)

Retention is chosen by the user, not by tier: every signed-in account sets 24 h to 2 years (default 4320 h = 6 months) in `mm_user_settings`; guests are fixed at 24 h. `TIER_*_RETENTION_HOURS` no longer caps anything. Every producer of durable data (job `uploads/<jobId>/` and `outputs/<jobId>/` directories, S3 objects, Darkroom projects/assets) writes an `mm_retained_objects` row (`expires_at = created_at + window`) through `internal/retention.Register`; a failed write is logged as `retention_register_failed` and counted in `mm_retention_register_failed_total` and never fails the request. Routes: `GET/PATCH /api/account/settings` (`?dryRun=1`) and `GET /api/account/settings/preview?retentionHours=N`; changing the window re-stamps the caller's live rows with a floor of `now + 1h`. The ledger-driven sweeper (MM23, section 4.2.1) acts on `expires_at`; it ships in dry-run mode (`RETENTION_SWEEP_DRY_RUN=true`) until you turn enforcement on. **Deploy:** run migration `20261023004_add_user_settings_and_retained_objects` on the server before this build serves traffic (until then ledger writes fail, are metered, and settings routes answer 500).

## 8. GPU scheduling

The `GPUScheduler` is a process-wide singleton (created on first call to
`SharedGPUScheduler()` from `internal/services/gpu_scheduler.go`). Since MM94
it is the ONE queue every GPU consumer in the API takes a **GPU slot** from
before it touches a card, and releases when its subprocess exits or its Ollama
call returns: Whisper, video/image restoration, document scan, voices, the
upload AI tools (section 7.2.1) and every Ollama call (analysis, caption
translation, document scan, video summary). `gpu.Manager` leases (video summary,
restoration, document scan, voices) stay as audit/metrics only; they never
block. Folding the two together is out of scope.

**Ollama.** Ollama places and keeps its own models, so an Ollama slot is pinned
(`ForceIndex`) to the card the daemon is pinned to (`OLLAMA_GPU_INDEX_BY_URL`;
the unpinned deep daemon gets an unpinned slot), asks for the model's VRAM
(`OLLAMA_VRAM_MIB[_BY_MODEL]`), and every scheduled request sends
`keep_alive: "0s"` (or `"2m"` between calls of one batch, with the last call or
an explicit `/api/generate {"keep_alive":0}` unloading it) so the VRAM is free
when the slot is released. A batch holds ONE slot: analysis frame batches,
caption translation (all batches and languages of a job), video-summary
vision. Video summary takes its slots strictly in order (Whisper, then vision,
then synthesis) and never holds two at once, so it cannot deadlock.

**Inventory (MM94 S1).** Scheduled: everything above. Deliberately unscheduled:
Darkroom NVENC ffmpeg (`studio_ffmpeg.go`, a dedicated encoder block with a few
hundred MiB, not a compute workload) and the resident `mm-voices` service's own
models (the voices job takes a slot per request; the resident process holds its
memory permanently on GPU 0 and is part of every probe's `used`). Full table in
`docs/tickets/MM94-gpu-coordination-ai-tools-and-ollama.md`.

**Priorities.** `GPUPriorityPremium` (10) > `GPUPriorityStandard` (0) >
`GPUPriorityBackground` (-10). User jobs get Standard or Premium from the tier
(`PriorityGPU`); the upload analysis is Background: it stands aside for every
queued user job on one of its cards, never ages, and gives up after
`ANALYSIS_GPU_MAX_WAIT_SECONDS`. A plain conversion's analysis is enqueued at
upload; an AI-tool job's only after the job completed. A parked waiter
re-probes every 2 s, so VRAM freed without a release (Ollama unloading) is
picked up.

**Logs.** `gpu-scheduler: <kind> queued`, `... acquired GPU n (...) free=... required=...`,
`... waited Ns in queue`, `gpu-scheduler: slot kind=<kind> card=<n> waited=<d> job=<id>`,
`... released GPU n`, `... dropped after waiting ... (max wait)`. `queueWaitMs`
on the job (MM33) sums every queued wait.

### 8.1 Decision flow per Acquire call

```mermaid
flowchart TD
    A([Acquire request:<br/>VRAMRequiredMiB,<br/>PreferredOrder,<br/>ForceIndex]) --> B[Probe nvidia-smi<br/>memory.free per GPU]
    B --> C{ForceIndex set?}
    C -->|yes| D[Candidates = ForceIndex only]
    C -->|no| E[Candidates = PreferredOrder<br/>+ remaining GPUs<br/>sorted by ascending TotalMiB]
    D --> F{For each candidate}
    E --> F
    F --> G{inUse < MAX_JOBS_PER_GPU<br/>AND free >= required + safety?}
    G -->|yes| H[Reserve, return idx +<br/>release function]
    G -->|no| I[Try next candidate]
    I --> F
    F -->|no candidate fits| J{ForceIndex?}
    J -->|yes| K[Park on cond.Wait,<br/>re-probe on release]
    J -->|no| K
```

### 8.2 VRAM estimates per model

From `EstimateWhisperVRAMMiB`:

| Model | float16 | float32 | int8 | int8_float16 |
| --- | ---: | ---: | ---: | ---: |
| tiny | 900 | 1800 | 450 | 540 |
| base | 1200 | 2400 | 600 | 720 |
| small | 2200 | 4400 | 1100 | 1320 |
| medium | 3500 | 7000 | 1750 | 2100 |
| large-v* | 5500 | 11000 | 2750 | 3300 |
| unknown | 3500 | 7000 | 1750 | 2100 |

Plus a **safety margin** of `GPU_SCHED_SAFETY_MARGIN_MIB` (default 512) is
added on top before deciding a card "fits".

### 8.3 Operator knobs

| Knob | Effect |
| --- | --- |
| `WHISPER_CT2_DEVICE_INDEX=0` | "Try 5060 Ti first, fall back to 5080 if it can't fit." |
| `WHISPER_CT2_DEVICE_INDEX=0,1` | "Try 5060 Ti first, then explicitly 5080." Equivalent on this host. |
| `WHISPER_CT2_DEVICE_INDEX=1` | "Always start with the 5080." |
| `WHISPER_CT2_FORCE_DEVICE_INDEX=0` | "Wait for the 5060 Ti specifically; never use the 5080 even if free." Debug-only. |
| `GPU_SCHED_MAX_JOBS_PER_GPU=2` | Allow 2 concurrent whisper jobs per card (only safe if both fit in VRAM). |
| `GPU_SCHED_SAFETY_MARGIN_MIB=1024` | More conservative padding above the estimate. |
| `WHISPER_GPU_CONCURRENCY=2` | Process-wide cap on simultaneous whisper invocations (separate from per-GPU cap). |

### 8.4 Failure modes

| Symptom | Cause | Recovery |
| --- | --- | --- |
| `gpu-scheduler: disabled — nvidia-smi unavailable` at startup | Driver missing or `nvidia-smi` not on PATH. | Install `nvidia-utils` / load `nvidia` kernel module. CPU-only fallback (no scheduler). |
| Job is stuck in `transcoding_*` for ages | Scheduler is parked waiting for a GPU that never frees. | Check for orphaned whisper / Ollama processes hogging VRAM. `nvidia-smi`. |
| Job lands on the "wrong" GPU | `CUDA_DEVICE_ORDER` wasn't `PCI_BUS_ID`. | The scheduler forces this on the subprocess env; if you ran whisper manually outside the API, set it yourself. |
| `out of memory` from whisper-ct2 despite scheduler approval | Another non-API process allocated VRAM between the probe and the launch. | Reduce concurrency or set `GPU_SCHED_SAFETY_MARGIN_MIB` higher. |
| An AI tool OOMs although its slot was granted | Its `AI_VRAM_MIB_<TOOL>` is below its real peak, or an un-scheduled consumer was on the card. | Section 7.2 troubleshooting row; measure with the section 7.2.1 recorder. |
| Analysis never appears for uploads (no `analysis.json`) while the box is busy | Background analysis dropped after `ANALYSIS_GPU_MAX_WAIT_SECONDS` (log `dropped after waiting`). By design: user jobs always go first. | Raise `ANALYSIS_GPU_MAX_WAIT_SECONDS` if analyses matter more than that. |
| Ollama slot released but `nvidia-smi --query-compute-apps` still shows `ollama`/`llama-server` holding GBs on that card | The daemon ignored `keep_alive: 0`. | See 8.5. |
| `ollama daemon ... → not configured` at startup | `OLLAMA_GPU_INDEX_BY_URL` is not set; Ollama slots are not pinned to a card and do not protect the daemon's card. | Set it (section 4.4). |

### 8.5 Verifying Ollama really frees the card

After a scheduled Ollama call (`gpu-scheduler: ollama[...] released GPU n`), the
recorder (section 7.2.1) must stop showing the Ollama process on card n within a
second or two. If it does not: check `ollama --version` (keep_alive per request
has been honoured since 0.1.x), check the unit's `OLLAMA_KEEP_ALIVE`, and `curl
-s 127.0.0.1:11434/api/ps`. The API already sends an explicit unload
(`/api/generate {"model":..,"keep_alive":0}`) when a batch stops after a warm
call; a daemon that ignores even that needs restarting with
`OLLAMA_KEEP_ALIVE=0`.

### 8.6 Burst offers (MM127)

Off unless `BURST_ENABLED=true` and burst is fully configured (section 4.19), and
inert for every call site that carries no `Burst` descriptor (none do until the
wave-1 tools are converted, MM127b). With no offerer the scheduler is exactly
sections 8.1 to 8.4.

**Decision flow.** Each time a parked waiter with a `Burst` descriptor fails to
get a local slot, the scheduler hands the planner a value copy of it
(`Consider`, under the scheduler mutex, never blocking). The planner checks, in
order: enabled; configured; the Kind has a burst profile that is not `Never`;
its workload is in `BURST_WORKLOADS`; scope (`all`, or `operator` with an
operator owner); priority at least standard; every candidate card full (in use
at `GPU_SCHED_MAX_JOBS_PER_GPU`, or not enough free VRAM at the last probe);
at least one other queued waiter sharing a card ranks at or above it; the
condition has held `BURST_TRIGGER_DEBOUNCE_SECONDS`; the predicted local wait is
at least `BURST_MIN_PREDICTED_WAIT_SECONDS`; an AMI exists for the profile's
family; live plus launching instances are under `BURST_MAX_INSTANCES`; and no
better-ranked contender needs the last instance slot. Only then does it launch
(asynchronously; `Reserve` inside `Launch` enforces the spend caps).

**The race.** The waiter stays parked after an accepted offer. Local first: it
takes the slot as today and the booting run is handed to the best other eligible
waiter of the same family whose GPU memory fits (`adopted`), else terminated
(`lost_race`). Remote first: the waiter leaves the queue with a remote target
(`AcquireTarget`) and `queueWaitMs` is enqueue to remote ready. If the caller
cancels or `MaxWait` passes, the pending run is terminated. A launch or boot
failure puts the waiter back invisibly, with a 60 s per-waiter cooldown before it
is offered again. A failure after the run started is the helper's job
(`PlanBurstFallback`: one local re-acquire at the original enqueue time with
`Burst` cleared, so it cannot burst twice).

**Log lines** (grep the journal for `burst:`):

| Line | Meaning |
| --- | --- |
| `burst: offer accepted kind=... predicted=... ahead=N rank=R` | a launch started |
| `burst: offer declined kind=... reason=R predicted=...` | declined; at most one line per waiter per reason per 30 s |
| `burst: remote ready run=...` | the worker answered; the waiter will take it |
| `burst: lost race run=... reason=local_slot\|gave_up: terminating` | the loser was terminated |
| `burst: adopted run=... by job=...` | the booting instance moved to another waiter |
| `burst: offer failed ... reason=launch_failed\|boot_failed\|cap_refused` | waiter put back; nothing left running |
| `gpu-scheduler: ... took remote burst run ...` | the remote won |

**Decline reasons.** `disabled`, `not_configured` (a `BURST_*`/Tailscale value is
missing; the startup line names it), `no_profile`, `never_burst`, `workload_off`
(add the key to `BURST_WORKLOADS`), `scope`, `background`, `cards_not_full`,
`head_of_line` (it gets the next local slot), `debounce`, `below_min_wait` (the
predicted wait is under `BURST_MIN_PREDICTED_WAIT_SECONDS`; set it to 0 for the
literal "always burst the second job" rule), `max_instances`, `slot_contested`,
`no_ami`, `cooldown`, `cap_refused`, `launch_failed`, `boot_failed`.

---

## 9. External dependencies

### 9.1 Binaries on PATH (or env-configured)

| Binary | Where it's invoked | Required for | If missing |
| --- | --- | --- | --- |
| `ffmpeg` | `converter.go`, `transcribe.go`, `transcode_*.go`, `analysis_queue.go` | All video/audio conversion, transcoding, captions, storyboards, audio extraction for whisper. | Most features fail at job start. |
| `ffprobe` | `internal/metadata`, `validation`, `transcode_probe.go`, `transcribe.go` | Video/audio metadata, upload duration/resolution caps, transcode probe, transcription duration probe. | Inspector warns; probe/transcribe fail at job start; caps are skipped. |
| `magick` **or** `convert`/`identify` | `converter.go` | Image conversion. The API prefers `magick` (ImageMagick 7) and falls back to `convert`/`identify` (ImageMagick 6, e.g. Ubuntu 24.04). | Image features fail only if neither is on PATH. |
| `exiftool` | `internal/metadata`, `converter.go` | Metadata inspector (all kinds) and strip/keep/custom metadata modes. | Inspector returns 200 with a warning and no entries; strip/custom jobs fail. |
| `gifsicle` | `converter.go` | GIF compression after ffmpeg. | GIF jobs fail. |
| `file` | - | No longer used by the inspector. | - |
| `pdftoppm` (poppler-utils) | `pdf_tools.go` | PDF → JPG/PNG rendering. | PDF→image jobs fail with "PDF conversion is unavailable". Install `poppler-utils`. |
| `pdfinfo` (poppler-utils) | `pdf_tools.go` | PDF page-count probe (page-cap enforcement). | PDF→image refuses to run (cannot enforce page cap). |
| ImageMagick with HEIC/AVIF delegates | `converter.go` | HEIC/HEIF + AVIF decode (heic→jpg, avif→jpg/png). | Those conversions fail with a decode-delegate error. Verify with `convert -list format \| grep -E 'HEIC\|AVIF'` (IM6) or `magick -list format \| ...` (IM7). |
| `rsvg-convert` (librsvg2-bin) | `image_format_tools.go` | Preferred safe SVG → PNG rasterizer. | Falls back to hardened ImageMagick at 150 DPI. |
| ImageMagick (libheif) + `rsvg-convert` + `exiftool` for Darkroom stills | `studio_ingest_image.go`, `media_tools.go` | `image` asset kind: 1920px proxy + 320px thumbnail (`magick` on ImageMagick 7, else `convert`/`identify` on ImageMagick 6: `... -auto-orient -colorspace sRGB -resize 1920x1920> -strip`); SVG via `rsvg-convert` first; EXIF orientation via exiftool. | Image import returns 400 "could not be read" or the ingest job fails with a delegate error. Migration `20261023002_studio_asset_image_kind` must be applied (`go run ./internal/migrations up`) or `image` inserts violate the CHECK. |
| `potrace` | `image_format_tools.go` | PNG/raster → SVG vectorization. | PNG→SVG fails with "vectorization is unavailable". Install `potrace`. |
| `nvidia-smi` | `gpu_scheduler.go` | GPU pre-flight and queueing. | Scheduler disabled; whisper still works but without VRAM-aware selection. |
| `whisper-ctranslate2` | `transcribe.go`, `analysis_queue.go` | Transcription + caption ASR. | Transcribe / captions jobs fail. |
| `python` (multiple venvs) | `ai_tools.go` | AI image and audio ops. | Specific AI op fails; rest of the converter continues. |
| `realesrgan-ncnn-vulkan` | `ai_tools.go` | AI upscale. | Upscale op fails. |
| `rembg` | `ai_tools.go` | Background removal. | bg-remove op fails. |
| `demucs` | `ai_tools.go` | Vocals isolate/remove. | Audio AI op fails. |
| `deepFilter` | `ai_tools.go` | Audio denoise. | Noise-removal op fails. |

### 9.2 Network services

| Service | URL/endpoint | Used by | Failure mode |
| --- | --- | --- | --- |
| AWS S3 | `s3.<region>.amazonaws.com` | All video upload + transcode result upload | `s3 upload: ...` / `presign: ...` errors in job. |
| Ollama HTTP | `$OLLAMA_URL` (default `http://localhost:11434`) | Transcript analysis, caption translation | Translation skipped per-language with warning; analysis JSON not produced. |
| HuggingFace Hub | implicit via `huggingface_hub` Python lib in whisper | Whisper model download (one-time, then cached) | Locked down via `HF_HUB_OFFLINE=1`; failure means the model isn't in `$HF_HOME/hub`. |

### 9.3 Filesystem layout

```
/opt/creatv/whisper-ct2/bin/whisper-ctranslate2       ← default WHISPER_CT2_BIN
/var/lib/creatv/hf/                                    ← canonical HF_HOME
  └── hub/
      ├── models--Systran--faster-whisper-medium/
      ├── models--Systran--faster-whisper-large-v3/
      └── ...
/opt/media-manipulator-ai/                             ← AI_ROOT_DIR
  ├── bin/realesrgan-ncnn-vulkan/...
  ├── env/{onnxruntime-cuda-bg-remove,vulkan-nvidia}.sh
  ├── models/rembg/...
  ├── scripts/{face_privacy,redact_text_pii,remove_object_lama}.py
  └── venvs/
      ├── audio-clean/     ← deepfilter
      ├── audio-separate/  ← demucs
      ├── bg-remove/       ← rembg
      ├── inpaint/         ← simple_lama_inpainting
      └── vision-privacy/  ← face_privacy + redact_text_pii Python deps
/opt/media-manipulator-ai/{repos,models/restore,models/yunet,vulkan,tmp}   ← also part of the layout (restore + vision + Vulkan ICD)
<PHOTO_DIR>/                                           ← default uploads/photo (MM95)
  └── <projectId>/{original.<ext>,proxy.jpg|png,thumb.jpg|png,masks/<id>.png,bases/<hash>.png}
```

> **The burst worker images mirror this layout; rebuild after changing it** (MM126). The listed paths per family are `internal/burst/manifest/families/*.paths`. After any change to a venv, model, repo, wrapper script or Vulkan/env file named there, `burst-ctl status` shows the family `stale: true`; rebuild with `docs/INSTALL_BURST_IMAGES.md`. A path that is not in a `.paths` list is not on the image and a remote run of a tool that needs it will fail.

---

## 10. Common incidents and recovery

Every entry here corresponds to a real failure mode the service has hit
during development. Order is rough frequency of "I'd expect to see this
again".

### 10.1 Whisper says "binary not found" at a path that isn't even in the code

**Error:** `whisper-ctranslate2 binary not found (/usr/local/bin/whisper-ctranslate2): exec: ...: no such file or directory`

**Cause:** `WHISPER_CT2_BIN` is set in the service's environment to a stale
path from a previous deployment.

**Fix:**
```bash
# What the running API actually sees:
sudo cat /proc/$(pgrep -f media_manipulator_api)/environ | tr '\0' '\n' | grep WHISPER
# Where it's set:
grep -rn WHISPER_CT2_BIN /etc/environment /etc/profile.d/ /etc/systemd/system ~/.bashrc ~/.zshrc ~/.profile 2>/dev/null
systemctl show <your-api>.service | grep -i Environment
```
Then either unset `WHISPER_CT2_BIN` (the default `/opt/creatv/whisper-ct2/bin/whisper-ctranslate2` will be used) or correct the path. The
resolver added in `transcribe.go:ResolveWhisperCT2Bin` already falls back to
the default if the env-var path doesn't exist — you'll see a warning at
startup like:
```
whisper-ct2: WHISPER_CT2_BIN="/usr/local/bin/whisper-ctranslate2" is not an executable file; falling back to "/opt/creatv/whisper-ct2/bin/whisper-ctranslate2". Fix or unset the env var to silence this warning.
```

### 10.2 Whisper says "HF_TOKEN not set" and exits with 100

**Error:**
```
whisper-ctranslate2 failed: exit status 100
HF_HOME(resolved)="" model="medium" device=cuda device_index=...
stderr_tail: Warning: You are sending unauthenticated requests to the HF Hub...
stdout_tail: ...
```

**Cause:** The API process can't see your `HF_HOME`. Faster-whisper falls
back to `~/.cache/huggingface`, doesn't find the model, tries to download
it from HF Hub, hits a rate limit unauthenticated, and dies.

**Fix:** Set `HF_HOME` (or `WHISPER_HF_CACHE_DIR`) in the API process's
environment. For systemd:
```ini
[Service]
Environment=HF_HOME=/var/lib/creatv/hf
```
Or use the API-only knob:
```ini
[Service]
Environment=WHISPER_HF_CACHE_DIR=/var/lib/creatv/hf
```
Restart and confirm via the startup log:
```
whisper-ct2: model cache HF_HOME="/var/lib/creatv/hf"
```
After this fix, whisper uses the local cache only (`HF_HUB_OFFLINE=1` is
forced on the subprocess). If you ever need to download a new model on a
fresh host, set `WHISPER_ALLOW_HF_NETWORK=1` temporarily.

### 10.3 Whisper picks the wrong GPU and OOMs

**Error:**
```
whisper-ctranslate2 failed: exit status 100
HF_HOME(resolved)="/var/lib/creatv/hf" model="large-v3" device=cuda device_index=0
stdout_tail: ... error: CUDA failed with error out of memory
```

**Cause:** Either no `--device_index` was passed (so CUDA picked device 0
under FASTEST_FIRST ordering), or the preferred device doesn't have enough
free VRAM for the model.

**Fix:** This is now handled by the scheduler. Confirm via startup log:
```
gpu-scheduler: enabled with 2 GPUs [0=NVIDIA GeForce RTX 5060 Ti(8151MiB total), 1=NVIDIA GeForce RTX 5080(16303MiB total)]
```
And per-job log:
```
gpu-scheduler: whisper-ct2 acquired GPU 1 (NVIDIA GeForce RTX 5080) — free=15500MiB used=803MiB total=16303MiB required=5500MiB+safety=512MiB
```
If you still see OOMs, raise `GPU_SCHED_SAFETY_MARGIN_MIB` (default 512).

### 10.4 Caption translation skipped silently

**Symptom:** Job completes successfully but the additional language tracks
aren't in the package; `report.json.warnings` shows `translation backend
(Ollama) is not reachable; additional caption languages were skipped` or
`translation to <lang> failed`.

**Cause:** Ollama is down, or the requested translation model isn't pulled.

**Fix:**
```bash
curl -sS $OLLAMA_URL/api/tags | jq '.models[].name'
# Should include mm-captions-translategemma-12b. If not:
ollama create mm-captions-translategemma-12b -f internal/ai/Modelfile.mm-captions-translategemma-12b
```

### 10.5 SSE stream never delivers progress

**Symptom:** UI shows "connecting…" forever or only the first event lands.

**Cause:** Reverse proxy is buffering `text/event-stream`. The handler
already sets `X-Accel-Buffering: no` and `Cache-Control: no-cache`, but
the proxy has to honor it.

**Fix (nginx):**
```nginx
location /api/job/ {
    proxy_pass http://upstream;
    proxy_http_version 1.1;
    proxy_buffering off;
    proxy_cache off;
    proxy_read_timeout 1h;
    proxy_set_header Connection "";
}
```

### 10.6 S3 presign returns 403 on download

**Symptom:** Presigned URL works briefly then 403s, or 403s immediately.

**Causes (in order of likelihood):**
1. **System clock skew** — AWS rejects pre-signed requests with timestamps
   too far in the future or past. Run `timedatectl status` and sync NTP.
2. **TTL elapsed** — default is 30 min (`S3_RESULT_PRESIGN_TTL_SECONDS`).
   The UI must hit the URL within that window. Re-fetch the job for a
   fresh URL.
3. **IAM** — missing `s3:GetObject` on `results/*`.

### 10.7 Transcode job stuck at `validating_options`

**Cause:** Source video doesn't fit any selected rung. The validator throws
errors like `source video is too small for 720p`.

**Fix:** Always render the rung selector from the probe response's
`selectableRungs`. Don't let users submit rungs that aren't in that list.

### 10.8 `Unsupported video file extension`

**Cause:** User uploaded `.m2ts`, `.ts`, or a video container we don't
allow-list.

**Fix:** Either add the extension to `isSupportedVideoExtension`
(`video_upload.go`) AND `detectTypeByExtension` (`media_tools.go`), or
ask the user to remux to mp4/mkv first.

### 10.9 `Job not found` after a deploy

**Cause:** `JobManager` is in-memory only. Restarts wipe everything.

**Fix:** Nothing to recover; the user has to re-run. Since MM237 a job cut off
by the restart is failed and refunded (section 4.11, "Restart refunds"), and its
status poll answers `failed` with `errorCode: interrupted_by_restart`, so the
user sees why and has not paid for it.

### 10.10 ImageMagick rejects PDF / SVG conversion

**Cause:** Default ImageMagick policy on Ubuntu/Debian blocks PDF/SVG/MVG.

**Fix:** Edit `/etc/ImageMagick-7/policy.xml` and loosen the policies for
the formats you want to allow. Default install:
```xml
<policy domain="coder" rights="none" pattern="PDF" />
```
→
```xml
<policy domain="coder" rights="read|write" pattern="PDF" />
```

---

## 11. Logging conventions

All logs go to stderr via `log.Printf`. There's no structured logger today
— greppable prefixes are the convention. Prefixes you'll see:

| Prefix | Source | What it tells you |
| --- | --- | --- |
| `media-manipulator-api listening on :…` | `cmd/api/main.go` | Server started. |
| `metadata probe failed for job <id>: …` | `conversion.go` | ffprobe/ImageMagick fall-through on `/api/upload`. Non-fatal. |
| `conversion failed for job <id>: …` | `conversion.go` | Top-level conversion error; job marked failed. |
| `transcription failed for job <id>: …` | `conversion.go` | Top-level transcription error. |
| `gpu-scheduler: …` | `gpu_scheduler.go` | GPU acquisition, queueing, release. |
| `whisper-ct2: …` | `transcribe.go` | Binary resolution, HF cache, subprocess env decisions. |
| `face detect …` | `conversion.go` | AI face detection diagnostics. |

For per-subprocess output (ffmpeg, magick, etc.), stderr is captured into
the job's error string. The full stderr is **not** logged to the API log
unless the subprocess fails — by design, so success cases stay quiet.

### Log searching

```bash
# Job-id-correlated log lines (when the message includes the job ID):
journalctl -u media_manipulator_api.service --since "10 min ago" | grep <jobID>

# All scheduler activity:
journalctl -u media_manipulator_api.service --since today | grep "gpu-scheduler:"

# All whisper-related diagnostics:
journalctl -u media_manipulator_api.service --since today | grep -E "whisper-ct2:|whisper:"
```

---

## 12. Command appendix

### 12.1 Service control (assumed systemd; adjust if different)

```bash
sudo systemctl status media_manipulator_api.service
sudo systemctl restart media_manipulator_api.service
sudo systemctl reload media_manipulator_api.service        # if you wire SIGHUP later
sudo journalctl -u media_manipulator_api.service -f -n 100 # tail
```

### 12.2 GPU diagnostics

```bash
# Inventory
nvidia-smi -L

# Live VRAM with PCI bus order (matches what the API uses)
CUDA_DEVICE_ORDER=PCI_BUS_ID nvidia-smi --query-gpu=index,name,memory.total,memory.used,memory.free \
    --format=csv

# Who's holding what
nvidia-smi --query-compute-apps=pid,process_name,used_memory --format=csv

# Test that the API's resolved binary actually runs
sudo -u <api-user> /opt/creatv/whisper-ct2/bin/whisper-ctranslate2 --help | head
```

### 12.3 S3 sanity

The S3 lifecycle backstop (a manual console step) and the retention sweeper's knobs live in section 4.2.1. Check the rules with `aws s3api get-bucket-lifecycle-configuration --bucket "$S3_BUCKET"`.

```bash
aws s3 ls s3://$S3_BUCKET/videos/ --recursive --human-readable | tail
aws s3 ls s3://$S3_BUCKET/results/ --recursive --human-readable | tail

# Try the presign flow end-to-end from a host with API creds:
curl -sS -X POST -H 'Content-Type: application/json' \
  -d '{"fileName":"t.mp4","contentType":"video/mp4","fileSizeBytes":1}' \
  http://localhost:59997/api/video-upload/presign | jq
```

### 12.4 Ollama sanity

```bash
curl -sS $OLLAMA_URL/api/tags | jq '.models[].name'
curl -sS -X POST $OLLAMA_URL/api/chat \
  -d '{"model":"mm-captions-translategemma-12b","stream":false,"format":"json","messages":[{"role":"user","content":"Target language: es\nTarget language name: Spanish\nSource language: en\nFormat: json\nInstructions: Translate.\n\nCaption content:\n{\"segments\":[{\"id\":0,\"start\":0,\"end\":1,\"text\":\"Hello world\"}]}"}]}' \
  | jq .message.content
```

### 12.5 Caption pipeline end-to-end (one-shot test)

```bash
# Step 1: presign
curl -sS -X POST -H 'Content-Type: application/json' \
  -H 'X-MM-Session-ID: smoketest' \
  -d '{"fileName":"test.mp4","contentType":"video/mp4","fileSizeBytes":'$(stat -c%s test.mp4)'}' \
  http://localhost:59997/api/video-upload/presign

# Step 2: PUT to the returned uploadUrl
curl -X PUT --data-binary @test.mp4 -H 'Content-Type: video/mp4' '<uploadUrl>'

# Step 3: kick off transcode
curl -sS -X POST -H 'Content-Type: application/json' \
  -H 'X-MM-Session-ID: smoketest' \
  -d '{"s3Key":"<s3Key from presign>","fileName":"test.mp4","contentType":"video/mp4","fileSizeBytes":'$(stat -c%s test.mp4)',"protocol":"hls","qualityRungs":["360p","480p","720p"],"generateCaptions":true,"captionLanguages":["es","fr"],"generateStoryboards":true,"bundleFormat":"targz"}' \
  http://localhost:59997/api/video-transcode/start

# Step 4: stream the job
curl -sN http://localhost:59997/api/job/<jobId>/events
```

### 12.6 Build, test, format

```bash
cd Website/Frontend/media_manipulator/media_manipulator_api
gofmt -l internal/                  # should print nothing
go build ./...                      # should be silent
go vet ./...                        # should be silent
go test ./internal/services/ -v     # should be all PASS
```

#### 12.6.1 Metadata inspector (MM07)

`POST /api/metadata/inspect` (multipart `file`) returns the canonical `MetadataDocument` (package `internal/metadata`; the legacy identify route was removed in MM12). Binaries: `exiftool` (runs for every kind, two passes: print-converted and `-n`) and `ffprobe` (video/audio only, folded into `Format`, `Stream:<n>`, `Chapter:<n>`, `SideData` entries). Each invocation is capped at 20 s. Tool failure never yields a 5xx: the document returns 200 with a `warnings[]` entry. The API logs `metadata inspector tools exiftool=<ver|missing> ffprobe=<ver|missing>` at startup. Regenerate the classifier with `go generate ./internal/metadata` (reads `docs/design/research/METADATA_TAG_CATALOG.md`).

| `warnings[]` string | Trigger |
| --- | --- |
| `exiftool unavailable` / `ffprobe unavailable` | Binary not on PATH |
| `exiftool timed out after 20s` / `ffprobe timed out after 20s` | 20 s cap exceeded (partial document) |
| `exiftool failed: <first stderr line>` / `ffprobe failed: <first stderr line>` | Non-zero exit |
| `exiftool output could not be parsed` / `ffprobe output could not be parsed` | JSON decode error |
| `exiftool numeric pass failed: <reason>` | The `-n` pass failed; entries kept, only `rawValue` is missing |

#### 12.6.2 Job metadata routes (MM08)

All four are owner-gated by `authorizeJobAccess` (session header `X-MM-Session-ID`, owning user token, or operator; a stranger gets the same 404 as a missing job; `?sid=` is not accepted). Documents never expose server paths or temp names: `System:FileName` and `file.name` carry the job's user-facing file name.

| Route | Result |
| --- | --- |
| `GET /api/job/:jobId/metadata?side=original\|result` | `MetadataDocument`. `original` (default) reads `outputs/<job>/metadata.json`; a legacy file is migrated on read (re-inspect the stored upload, else a degraded `Legacy` document with warning `legacy metadata; re-inspect unavailable`) and rewritten atomically. `result` needs a completed job (else 409), probes lazily, caches `outputs/<job>/metadata.result.json` (keyed by result mtime+size, singleflight per job); archives return an empty document with warning `result is an archive; metadata not applicable`. Other `side` values: 400. |
| `GET /api/job/:jobId/metadata/diff` | `{removed[], added[], changed[{id,before,after}], unchanged, byCategory{cat:{removed,added,changed,unchanged}}}`. 409 `{error}` when the job is not completed, the result file is gone, or the result is an archive. |
| `GET /api/job/:jobId/metadata/binary/:entryId?side=&inline=1` | Raw bytes of one `binary: true` entry via `exiftool -b -<Group>:<Tag> -- <path>` (20 s, 8 MiB cap -> 413). `entryId` must match `Group:Tag` (letters, digits, `_ . -`, no leading `-`, no `..`); `#n` duplicates are 422. Always `nosniff`; `attachment` unless the bytes sniff as JPEG/PNG and `inline=1`. Original side needs the stored upload (404 once expired). |

Job JSON gains `metadataAvailable: {original, result}` (stat-based) and `strippedCount` (strip jobs only). Video/audio options accept `metadataMode: keep|strip` (`custom` rejected); strip adds `-map_metadata -1 -map_chapters -1` and, for mp4/mov/m4a/m4v, an `exiftool -all= -overwrite_original -- <out>` pass that needs free temp space about the size of the output (best effort, logged on failure).

### 12.7 Quick health summary one-liner

```bash
{ curl -sf http://localhost:59997/healthz >/dev/null && echo OK API \
   || echo FAIL API; \
  nvidia-smi -L >/dev/null 2>&1 && echo OK GPU \
   || echo FAIL GPU; \
  curl -sf $OLLAMA_URL/api/tags >/dev/null && echo OK Ollama \
   || echo FAIL Ollama; \
  ls $HF_HOME/hub 2>/dev/null | grep -q models-- && echo OK HF cache \
   || echo FAIL HF cache; }
```

### 12.8 mm-voices (MM77)

| Service | Unit | Bind | GPU | Python | Health |
| --- | --- | --- | --- | --- | --- |
| `mm-voices` (Chatterbox + Qwen3-TTS) | `/etc/systemd/system/mm-voices.service` (repo `deploy/mm-voices.service`) | `127.0.0.1:8791` | 0 (`GPU-8c5d035f-59ba-2501-42eb-ec4d97a71527`, beside Whisper) | `/home/mwintrow/ai/qwen3-tts/.venv/bin/python`, `HF_HOME=/var/lib/creatv/hf` | `GET http://127.0.0.1:8791/health` |

```bash
# Is it alive?
systemctl is-active mm-voices && curl -sf http://127.0.0.1:8791/health >/dev/null && echo "mm-voices OK"
curl -s http://127.0.0.1:8791/health | python3 -m json.tool      # engines.*.loaded, gpu, idleSeconds
journalctl -u mm-voices -n 50 --no-pager                         # load/unload lines only
curl -s -X POST http://127.0.0.1:8791/unload                     # free GPU 0 now
# Model acceptance check (writes three WAVs):
CUDA_VISIBLE_DEVICES=GPU-8c5d035f-59ba-2501-42eb-ec4d97a71527 HF_HOME=/var/lib/creatv/hf \
  /home/mwintrow/ai/qwen3-tts/.venv/bin/python /opt/media-manipulator-ai/scripts/voices_service.py \
  --self-test --out /opt/media-manipulator-ai/tmp/voices/selftest
# What the API sees:
curl -s http://127.0.0.1:59997/api/voices/capabilities | python3 -m json.tool
```

Redeploy the script: `sudo cp scripts/server/voices_service.py /opt/media-manipulator-ai/scripts/ && sudo systemctl restart mm-voices`.

---

## Appendix A — Where to look for what

| If you're debugging … | Open these files first |
| --- | --- |
| Anything about HTTP routing or request validation | `internal/handlers/conversion.go`, `internal/handlers/video_upload.go`, `internal/handlers/video_transcode.go` |
| File identification / metadata | `internal/services/media_tools.go` |
| Image / video / audio conversion | `internal/services/converter.go` (very large; navigate by `convertImage`, `convertVideo`, `convertAudio`) |
| Anything AI image or audio | `internal/services/ai_tools.go` |
| Transcription | `internal/services/transcribe.go` |
| Transcoding pipeline | `internal/services/transcode.go` + `transcode_*.go` |
| Captions / multi-language | `internal/services/transcode_captions.go`, `internal/services/translate_captions.go` |
| Storyboards | `internal/services/transcode_storyboards.go` |
| HLS master / I-frame playlist | `internal/services/transcode_hls.go`, `internal/services/transcode_iframes.go` |
| DASH manifest | `internal/services/transcode_dash.go` |
| Tar.gz / zip packaging | `internal/services/transcode_package.go` |
| Job state + SSE fan-out | `internal/services/job_manager.go`, `internal/handlers/job_events.go` |
| GPU pre-flight + queue | `internal/services/gpu_scheduler.go` |
| Face detection sessions | `internal/services/face_detection_store.go`, `DetectFaces` in `conversion.go` |
| Configuration / env vars | `internal/config/config.go`, plus inline reads in each service file |

## Appendix B — Glossary

- **Rung** — one quality level in the adaptive ladder (e.g. `360p`,
  `480p`, `720p`).
- **Variant** — one transcoded rendition of a video at a specific rung.
- **Master playlist (HLS)** — `master.m3u8`, top-level entry that
  references every variant + caption rendition + I-frame playlist.
- **Manifest (DASH)** — `manifest.mpd`, equivalent to the HLS master.
- **HF cache** — the `$HF_HOME/hub/` directory where
  `huggingface_hub`-managed models are stored.
- **Whisper permit** — the legacy global semaphore
  (`WHISPER_GPU_CONCURRENCY`) layered on top of the GPU scheduler.
- **GPU scheduler** — `internal/services/gpu_scheduler.go`. Process-wide
  in-memory queue for whisper-ctranslate2 subprocesses.
- **Stage** — one row in the `stages[]` array of a transcode job. Each
  stage has a key, label, status, and message.

### 12.9 Contact form smoke test (MM85)

Sends one real email to `CONTACT_TO`; expect `202 {"reference":"…"}` and the same reference in the
inbox subject. `503 contact_unavailable` means email is off (section 4.14).

```bash
curl -sS -X POST -H 'Content-Type: application/json' -H 'X-MM-Session-ID: smoketest' \
  -d '{"name":"Runbook smoke","email":"you@example.com","subject":"other","message":"Contact form smoke test."}' \
  http://localhost:59997/api/contact
```

### 12.10 Aperture projects smoke test (MM95; export and masks in 12.11)

After `go run ./internal/migrations up` (`20261103001_photo_projects`) and the deploy. `$TOKEN` is a Firebase ID token of a **free test account**; `photo.jpg` any JPEG. Replace the host as needed.

```bash
H=http://localhost:59997/api/photo
# 1. capabilities (anyone): enabled true, render/aiMasks/heal false until MM96
curl -sS $H/capabilities | python3 -m json.tool
# 2. anonymous create is refused: 401 sign_in_required
curl -sS -o /dev/null -w '%{http_code}\n' -F file=@photo.jpg $H/projects
# 3. signed-in create: 201, status ready, doc.source = the oriented pixel size
curl -sS -H "Authorization: Bearer $TOKEN" -F file=@photo.jpg -F name=Smoke $H/projects | tee /tmp/photo.json | python3 -m json.tool | head -30
ID=$(python3 -c 'import json;print(json.load(open("/tmp/photo.json"))["project"]["id"])')
# 4. files: proxy and thumb come back as images with Range and a private cache header
curl -sS -D- -o /dev/null -H "Authorization: Bearer $TOKEN" $H/projects/$ID/proxy | head -12
curl -sS -o /dev/null -w '%{http_code} %{content_type}\n' -H "Authorization: Bearer $TOKEN" $H/projects/$ID/thumb
curl -sS -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $TOKEN" $H/projects/$ID/files/../original.jpg   # 404
# 5. save: 428 without If-Match, 200 with it (revision 2), 409 when stale
curl -sS -o /dev/null -w '%{http_code}\n' -X PUT -H "Authorization: Bearer $TOKEN" -d '{"name":"Renamed"}' $H/projects/$ID
curl -sS -X PUT -H "Authorization: Bearer $TOKEN" -H 'If-Match: 1' -d '{"name":"Renamed"}' $H/projects/$ID | python3 -c 'import json,sys;print(json.load(sys.stdin)["project"]["revision"])'
curl -sS -X PUT -H "Authorization: Bearer $TOKEN" -H 'If-Match: 1' -d '{"name":"Stale"}' $H/projects/$ID   # 409 revision_conflict
# 6. list, then delete: the directory under PHOTO_DIR disappears, the row is gone
curl -sS -H "Authorization: Bearer $TOKEN" $H/projects | python3 -m json.tool | head -20
curl -sS -X DELETE -H "Authorization: Bearer $TOKEN" $H/projects/$ID
ls ${PHOTO_DIR:-uploads/photo}/$ID 2>&1 | head -2
```

---

### 12.11 Aperture render smoke test (MM96)

After the venv install (section 4.17) and the deploy. Reuses `$TOKEN` and a fresh project from 12.10 step 3 (`ID`).

```bash
H=http://localhost:59997/api
# 1. capabilities: render, aiMasks and heal all true
curl -sS $H/photo/capabilities | python3 -m json.tool
# 2. export the project (jpg), poll the job, download
JOB=$(curl -sS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"format":"jpg","quality":90}' $H/photo/projects/$ID/export | python3 -c 'import json,sys;print(json.load(sys.stdin)["jobId"])')
sleep 5; curl -sS -H "Authorization: Bearer $TOKEN" $H/job/$JOB | python3 -m json.tool | head -20   # status completed, resultFileName "... (retouched).jpg"
curl -sS -o /tmp/out.jpg -H "Authorization: Bearer $TOKEN" $H/download/$JOB && file /tmp/out.jpg
# 3. subject mask: 200 with maskRef; the second call is instant and does not run rembg
curl -sS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d '{}' $H/photo/projects/$ID/masks/subject
curl -sS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d '{}' $H/photo/projects/$ID/masks/subject
# 4. heal: a same-size white-square mask; poll the job for healResult
# make mask.png the project's pixel size (white = heal), e.g. with ImageMagick 6:
#   convert -size WxH xc:black -fill white -draw 'rectangle 100,100 300,300' mask.png
HJOB=$(curl -sS -X POST -H "Authorization: Bearer $TOKEN" -F mask=@mask.png -F base= $H/photo/projects/$ID/heal | python3 -c 'import json,sys;print(json.load(sys.stdin)["jobId"])')
sleep 20; curl -sS -H "Authorization: Bearer $TOKEN" $H/job/$HJOB | python3 -c 'import json,sys;print(json.load(sys.stdin)["healResult"])'
# 5. stateless (no token, a session id): export + subject mask + heal
curl -sS -H 'X-MM-Session-ID: smoke-1' -F file=@photo.jpg -F format=png -F 'doc={"version":1,"source":{"width":1,"height":1}}' $H/photo/export
curl -sS -H 'X-MM-Session-ID: smoke-1' -F file=@photo.jpg -o /tmp/subject.png -w '%{http_code} %{content_type}\n' $H/photo/masks/subject
```

---


## 13. DR Tasks (kanban) rollout

Operator steps for the `/dr/tasks` Jira-style board (migration
`20260715001_add_dr_tasks`, endpoints `/api/dr/tasks/*`, UI in
`double-raven-portal`). Run in order. No new environment variables, no S3
usage — the feature rides the existing pgx pool + `DR_ALLOWED_EMAILS`
allowlist + Firebase-gated `/api/dr` group.

### 13.1 Migrate

The API auto-migrates at boot (`api auto-migrate up complete` in the logs),
so a deploy+restart applies the migration by itself. To apply it explicitly
first (recommended, so a migration failure is not entangled with a restart):

```bash
cd Website/Frontend/media_manipulator/media_manipulator_api
go run ./internal/migrations up        # applies 20260715001_add_dr_tasks (and anything else pending)
go run ./internal/migrations version   # expect: 20260715001 (dirty=false)
```

Rollback (drops `dr_task_activity` + `dr_tasks` and ALL their data):

```bash
go run ./internal/migrations down      # steps back exactly ONE migration
```

`DATABASE_URL` comes from the repo `.env` (same as every other migration).

### 13.2 Deploy / restart

```bash
# systemd-style placeholder — use the host's actual unit name
sudo systemctl restart media-manipulator-api
journalctl -u media-manipulator-api -f
```

Confirm in the logs, in order:

1. `api auto-migrate up complete` — schema is current.
2. `media-manipulator-api listening` — server is up.
3. With `GIN_MODE` unset (debug), the route dump includes
   `POST /api/dr/tasks` and `POST /api/dr/tasks/:taskId/move`. In release
   mode there is no route dump — the smoke tests below are the check.

### 13.3 curl smoke tests

`$TOKEN` is a Firebase ID token for an account on `DR_ALLOWED_EMAILS`
(grab one from the portal devtools: any `/api/dr/*` request's
`Authorization` header). `$API` is the API origin, e.g.
`https://<api-host>`.

```bash
API=https://<api-host>
AUTH="Authorization: Bearer $TOKEN"
JSON="Content-Type: application/json"
```

**Create** (expect `201`, body echoes the task with `"key":"DR-<n>"`,
`"status":"todo"`, `"position":"1024.0000000000"` in an empty column):

```bash
curl -sS -X POST "$API/api/dr/tasks" -H "$AUTH" -H "$JSON" -d '{
  "title": "Smoke test task",
  "status": "todo",
  "type": "task",
  "priority": "high",
  "labels": ["smoke-test"],
  "dueDate": "2026-08-01"
}'
# → 201 {"id":"<uuid>","key":"DR-1","taskNumber":1,"title":"Smoke test task",
#        "status":"todo","type":"task","priority":"high","assigneeEmail":null,
#        "labels":["smoke-test"],"dueDate":"2026-08-01","position":"1024.0000000000",
#        "archivedAt":null,...}
TASK=<uuid from the response>
```

**List** (expect `200`, the task above in `tasks[]`):

```bash
curl -sS "$API/api/dr/tasks" -H "$AUTH"
# → 200 {"tasks":[{"id":"...","key":"DR-1",...}]}
```

**PATCH title** (expect `200`; a second `updated`-action activity row is
born):

```bash
curl -sS -X PATCH "$API/api/dr/tasks/$TASK" -H "$AUTH" -H "$JSON" \
  -d '{"title": "Smoke test task (renamed)"}'
# → 200 {...,"title":"Smoke test task (renamed)",...}
```

**Move between columns** (expect `200` with `"rebalanced":false`; the
`moved` activity row records `todo → in_progress`):

```bash
curl -sS -X POST "$API/api/dr/tasks/$TASK/move" -H "$AUTH" -H "$JSON" \
  -d '{"status": "in_progress"}'
# → 200 {"task":{...,"status":"in_progress",...},"rebalanced":false}
```

With neighbors — create a second task in `in_progress`, then drop the first
one BELOW it (`beforeTaskId` = the card that ends up above):

```bash
TASK2=$(curl -sS -X POST "$API/api/dr/tasks" -H "$AUTH" -H "$JSON" \
  -d '{"title":"Neighbor","status":"in_progress"}' | jq -r .id)
curl -sS -X POST "$API/api/dr/tasks/$TASK/move" -H "$AUTH" -H "$JSON" \
  -d "{\"status\":\"in_progress\",\"beforeTaskId\":\"$TASK2\"}"
# → 200; task's position is now neighbor's position + 1024
```

**Archive → restore** (expect `200` each; re-archiving an archived task →
`409 {"error":"Task is already archived"}`):

```bash
curl -sS -X POST "$API/api/dr/tasks/$TASK/archive" -H "$AUTH"
# → 200 {...,"archivedAt":"2026-...Z",...}
curl -sS -X POST "$API/api/dr/tasks/$TASK/restore" -H "$AUTH"
# → 200 {...,"archivedAt":null,...}  (back at the TOP of in_progress)
```

**Detail + activity** (expect `200`; activity ordered oldest→newest:
`created`, `updated`(title), `moved`, `archived`, `restored`):

```bash
curl -sS "$API/api/dr/tasks/$TASK" -H "$AUTH"
# → 200 {"task":{...},"activity":[{"action":"created",...},
#        {"action":"updated","field":"title",...},{"action":"moved",...},
#        {"action":"archived",...},{"action":"restored",...}]}
```

**Negative — assignee not on the allowlist** (expect `400`):

```bash
curl -sS -X PATCH "$API/api/dr/tasks/$TASK" -H "$AUTH" -H "$JSON" \
  -d '{"assigneeEmail": "stranger@example.com"}'
# → 400 {"error":"Assignee is not a portal user"}
```

**Conflict — stale neighbor** (the concurrent-drag signal): move a task
naming a `beforeTaskId`/`afterTaskId` that is archived, deleted, or sitting
in a DIFFERENT column than the destination. Expect
`409 {"error":"Board changed — please retry"}`. Easiest reproduction:
archive `$TASK2`, then re-run the neighbor move above — the UI reacts to
this by refetching the board and toasting "Couldn't move task — board
refreshed".

### 13.4 UI smoke checklist (Electron dev)

```bash
cd Website/Frontend/media_manipulator/double-raven-portal
npm run electron:dev
```

1. Sign in; the home grid now shows FOUR cards (2×2) — open **Tasks**.
2. Create one task in each of the five columns via each column's `+`
   (dialog opens pre-set to that column; new card lands at the TOP and
   flashes a highlight ring).
3. Drag a card up/down within a column (order sticks after the 20s poll),
   then across columns (a `moved` row appears in its activity feed; a pure
   in-column reorder adds NO activity).
4. Filter by each facet — search text, assignee avatar chips (incl.
   Unassigned), priority, type, labels — column counts animate and reflect
   the filtered set; **Clear filters** appears with the active-facet count.
5. Click a card → detail sheet; the URL gains `?task=DR-<n>`. Reload the
   app at that URL — the sheet reopens on the same task. Edit the title
   inline (Enter saves, Esc cancels), edit description, change every
   metadata field one at a time.
6. Status select in the sheet moves the card to the top of the new column.
7. Archive from the sheet (confirm dialog) — the card leaves the board;
   Restore returns it to the top of its column.
8. Confirm the Activity feed lists one row per changed field with sensible
   sentences and relative times.
9. Enable the OS reduced-motion setting (macOS: System Settings →
   Accessibility → Display → Reduce motion) and reload: cards/badges fade
   without sliding/scaling, and the drag overlay drops its tilt/scale.


**Share links (MM32).** Table `mm_share_links` (hash only). Liveness is evaluated at query time against `mm_retained_objects` (live `output_dir`/`s3_object` rows of the job): job delete (MM24) or a sweep makes the link 404 with no write. Takedown: `UPDATE mm_share_links SET revoked_at = now() WHERE job_id = '<uuid>' AND revoked_at IS NULL;` (`view_count` shows traffic). `SHARE_PUBLIC_BASE_URL` (default `BILLING_PUBLIC_BASE_URL`) prefixes the returned page URL.
