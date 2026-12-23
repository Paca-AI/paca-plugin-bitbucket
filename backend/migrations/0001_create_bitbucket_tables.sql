-- 0001_create_bitbucket_tables.sql
-- The Bitbucket provider's own state. Repositories, pull requests and task
-- links live in Paca core.
-- Run with search_path = plugin_data_com_paca_bitbucket, public.

-- One row per connection. Tokens and the webhook secret are encrypted.
CREATE TABLE IF NOT EXISTS bitbucket_identities (
    id                 UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Atlassian account e-mail for an API token; empty for an access token.
    email              TEXT        NOT NULL DEFAULT '',
    token_enc          TEXT        NOT NULL,
    read_token_enc     TEXT        NOT NULL DEFAULT '',
    webhook_secret_enc TEXT        NOT NULL,
    -- The name people mention in plain text.
    handle             TEXT        NOT NULL,
    display_name       TEXT        NOT NULL DEFAULT '',
    -- The Bitbucket account the token acts as; empty until known.
    account_id         TEXT        NOT NULL DEFAULT '',
    account_uuid       TEXT        NOT NULL DEFAULT '',
    -- What the connection is limited to; empty = no limit of its own.
    workspace          TEXT        NOT NULL DEFAULT '',
    repo_slug          TEXT        NOT NULL DEFAULT '',
    -- Entered by the user (Bitbucket does not report it); NULL when unknown.
    expires_at         TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- One row per identity-setup attempt; state is the single-use nonce.
CREATE TABLE IF NOT EXISTS bitbucket_setup_sessions (
    state        TEXT        PRIMARY KEY,
    scope        TEXT        NOT NULL DEFAULT 'shared',
    completed_at TIMESTAMPTZ,
    expires_at   TIMESTAMPTZ NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- What a pull request looked like at its last delivery: Bitbucket's
-- "pullrequest:updated" does not say what changed, so it is worked out here.
CREATE TABLE IF NOT EXISTS bitbucket_pr_snapshots (
    identity_id   UUID        NOT NULL REFERENCES bitbucket_identities(id) ON DELETE CASCADE,
    repo          TEXT        NOT NULL,
    number        BIGINT      NOT NULL,
    delivery_id   TEXT        NOT NULL,
    current_state TEXT        NOT NULL,
    -- The state before delivery_id, so a repeated delivery reads the same.
    previous_state TEXT       NOT NULL DEFAULT '',
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (identity_id, repo, number)
);
