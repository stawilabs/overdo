-- Links with which people connect a calendar from a conversation. Only a hash of
-- the token in the link is kept.
CREATE TABLE IF NOT EXISTS calendar_start_tokens (
    id            VARCHAR(50)  PRIMARY KEY,
    tenant_id     VARCHAR(50)  NOT NULL,
    partition_id  VARCHAR(50)  NOT NULL DEFAULT '',
    access_id     VARCHAR(50)  NOT NULL DEFAULT '',
    token_hash    VARCHAR(64)  NOT NULL,
    user_id       VARCHAR(50)  NOT NULL,
    provider      VARCHAR(20)  NOT NULL,
    expires_at    TIMESTAMPTZ  NOT NULL,
    -- used_at is when somebody came back with it, which works once, or when it was
    -- ended: by using another link of the same person, or by disconnecting.
    used_at       TIMESTAMPTZ,
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    created_by    VARCHAR(50)  NOT NULL DEFAULT '',
    modified_by   VARCHAR(50)  NOT NULL DEFAULT '',
    deleted_at    TIMESTAMPTZ,
    version       BIGINT       NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS calendar_start_tokens_hash_uq ON calendar_start_tokens (token_hash);
CREATE INDEX IF NOT EXISTS calendar_start_tokens_user_idx ON calendar_start_tokens (user_id) WHERE used_at IS NULL;
CREATE INDEX IF NOT EXISTS calendar_start_tokens_expires_idx ON calendar_start_tokens (expires_at);
