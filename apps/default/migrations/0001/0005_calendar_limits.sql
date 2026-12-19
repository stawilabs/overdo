-- What keeps calls to a person's calendar within the provider's limits, and what a
-- booking needs to go on after a crash. The tables are in use: adding columns with
-- constant defaults rewrites nothing, and the timeout keeps a long transaction from
-- making everyone queue behind this one.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '30s';

-- status is 'active', 'connecting' until the first tokens are stored, 'revoked' once
-- the provider refuses them, or 'disconnected'. Only an active row has tokens.
-- next_allowed_at is when the next call may be made for this connection, by any
-- replica. The row stays when a connection ends, so that connecting again is no way
-- around it.
ALTER TABLE oauth_tokens
    ADD COLUMN IF NOT EXISTS status          VARCHAR(20) NOT NULL DEFAULT 'active',
    ADD COLUMN IF NOT EXISTS next_allowed_at TIMESTAMPTZ NOT NULL DEFAULT '1970-01-01 00:00:00+00',
    -- pending_connect_id is the one attempt to connect that may still store its tokens;
    -- disconnecting clears it. connect_id is the attempt that stored the present ones,
    -- and connected_at when; it is 1970 for those from before this migration.
    ADD COLUMN IF NOT EXISTS pending_connect_id VARCHAR(50) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS connect_id         VARCHAR(50) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS connected_at       TIMESTAMPTZ NOT NULL DEFAULT '1970-01-01 00:00:00+00';

-- accepted_event_id is the acceptance an entry is for, reason and next_slot say what
-- became of one without an event, and settled_at when the person was told.
ALTER TABLE calendar_entries
    ADD COLUMN IF NOT EXISTS accepted_event_id VARCHAR(50) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS reason            VARCHAR(30) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS next_slot         TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS settled_at        TIMESTAMPTZ;
