-- What keeps calls to a person's calendar within the provider's limits. The table
-- is in use: adding columns with constant defaults rewrites nothing, and the
-- timeout keeps a long transaction from making everyone queue behind this one.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '30s';

-- status is 'active', 'connecting' until the first tokens are stored, 'revoked' once
-- the provider refuses them, or 'disconnected'. Only an active row has tokens. next_allowed_at is when the next call may be
-- made for this connection, by any replica. The row stays when a connection ends, so
-- that connecting again is no way around it.
ALTER TABLE oauth_tokens
    ADD COLUMN IF NOT EXISTS status          VARCHAR(20) NOT NULL DEFAULT 'active',
    ADD COLUMN IF NOT EXISTS next_allowed_at TIMESTAMPTZ NOT NULL DEFAULT '1970-01-01 00:00:00+00';
