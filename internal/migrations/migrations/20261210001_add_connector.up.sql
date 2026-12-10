-- 20261210001_add_connector.up.sql
--
-- MM208 AI app connector (docs/design/DARKROOM_AGENT_MCP.md §7, ticket
-- MM208): an outside AI app (Claude, ChatGPT) signs in with OAuth 2.1 against
-- the API's own authorization server (internal/connector, library
-- github.com/luikyv/go-oidc), and the user approves it on the site's consent
-- page. Additive: four new tables and the usage metric list widened.
--
--   mm_connector_sessions  one row per sign-in in progress (the library's
--                          "authentication session"): the authorization
--                          request the app sent, waiting for the consent page.
--                          id_hash is the SHA-256 of the session id (the id
--                          travels in the consent page's address). Expires
--                          after 30 minutes; the purger deletes old rows
--                          (rule connector_sessions).
--   mm_connector_grants    one row per approval: the user, the app (client_id
--                          is the app's client metadata URL; client_name and
--                          redirect_host are copied from it for the account
--                          screen), the permissions (scopes). Secrets are
--                          stored only as SHA-256 hashes: auth_code_hash (the
--                          one-time code, 60 s) and refresh_token_hash (a new
--                          one on every use). revoked_at set = disconnected:
--                          every token of the grant stops at once. The rest of
--                          the library's grant (PKCE challenge, redirect URI,
--                          resource) is in data, never a token.
--   mm_connector_tokens    one row per access token (opaque, short-lived),
--                          keyed by its SHA-256 hash. The purger deletes rows
--                          a day after they expire (rule connector_tokens).
--   mm_connector_calls     the call record (ticket decision 8): tool, outcome
--                          and counts, never content. Kept 30 days, then
--                          deleted by the purger (rule connector_calls).
--
-- Account deletion removes all of it (the mm_users cascade; the deletion
-- worker also deletes the grants first). The data export lists the grants.
--
-- mm_usage_counters gains the metric 'connector_calls' (connectorCallsPerDay,
-- ticket decision 7), keyed on the user.

BEGIN;

CREATE TABLE IF NOT EXISTS mm_connector_sessions (
    id_hash     text PRIMARY KEY CHECK (char_length(id_hash) = 64),
    client_id   text NOT NULL CHECK (char_length(client_id) <= 512),
    data        jsonb NOT NULL,
    expires_at  timestamptz NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS mm_connector_sessions_expires_idx ON mm_connector_sessions (expires_at);

CREATE TABLE IF NOT EXISTS mm_connector_grants (
    id                  uuid PRIMARY KEY,
    user_id             uuid NOT NULL REFERENCES mm_users(id) ON DELETE CASCADE,
    client_id           text NOT NULL CHECK (char_length(client_id) <= 512),
    client_name         text NOT NULL DEFAULT '' CHECK (char_length(client_name) <= 120),
    app                 text NOT NULL CHECK (app IN ('claude', 'chatgpt', 'other')),
    redirect_host       text NOT NULL CHECK (char_length(redirect_host) <= 253),
    scopes              text NOT NULL DEFAULT '' CHECK (char_length(scopes) <= 200),
    auth_code_hash      text UNIQUE CHECK (auth_code_hash IS NULL OR char_length(auth_code_hash) = 64),
    refresh_token_hash  text UNIQUE CHECK (refresh_token_hash IS NULL OR char_length(refresh_token_hash) = 64),
    refresh_expires_at  timestamptz,
    data                jsonb NOT NULL DEFAULT '{}',
    created_at          timestamptz NOT NULL DEFAULT now(),
    connected_at        timestamptz,
    last_used_at        timestamptz,
    revoked_at          timestamptz
);
CREATE INDEX IF NOT EXISTS mm_connector_grants_user_idx ON mm_connector_grants (user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS mm_connector_tokens (
    token_hash  text PRIMARY KEY CHECK (char_length(token_hash) = 64),
    grant_id    uuid NOT NULL REFERENCES mm_connector_grants(id) ON DELETE CASCADE,
    data        jsonb NOT NULL,
    expires_at  timestamptz NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS mm_connector_tokens_grant_idx ON mm_connector_tokens (grant_id);
CREATE INDEX IF NOT EXISTS mm_connector_tokens_expires_idx ON mm_connector_tokens (expires_at);

CREATE TABLE IF NOT EXISTS mm_connector_calls (
    id           bigserial PRIMARY KEY,
    user_id      uuid NOT NULL REFERENCES mm_users(id) ON DELETE CASCADE,
    grant_id     uuid REFERENCES mm_connector_grants(id) ON DELETE SET NULL,
    app          text NOT NULL CHECK (app IN ('claude', 'chatgpt', 'other')),
    tool         text NOT NULL CHECK (char_length(tool) <= 64),
    outcome      text NOT NULL CHECK (outcome IN ('ok', 'refused', 'error')),
    ops_count    integer NOT NULL DEFAULT 0 CHECK (ops_count >= 0),
    duration_ms  integer NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS mm_connector_calls_user_idx ON mm_connector_calls (user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS mm_connector_calls_created_idx ON mm_connector_calls (created_at);

ALTER TABLE mm_usage_counters DROP CONSTRAINT IF EXISTS mm_usage_counters_metric_check;
ALTER TABLE mm_usage_counters ADD CONSTRAINT mm_usage_counters_metric_check
    CHECK (metric IN ('ops', 'ai_ops', 'bytes_in', 'export', 'vector_export', 'assistant_turns', 'connector_calls'));

COMMIT;
