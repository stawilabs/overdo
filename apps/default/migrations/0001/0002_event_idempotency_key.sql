-- Idempotency key for events: a redelivered conversation turn appends each
-- event once. NULL keys (direct API calls) are unconstrained.
--
-- events is in use while this runs. The column needs no rewrite, and the index
-- starts out empty, but writes wait while the table is read for it. Should that or
-- getting the lock take long, the migration fails and changes nothing.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '30s';

ALTER TABLE events ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(200);

CREATE UNIQUE INDEX IF NOT EXISTS events_user_idempotency_key_uq
    ON events (user_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
