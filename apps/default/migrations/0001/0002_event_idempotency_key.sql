-- Idempotency key for events: a redelivered conversation turn appends each
-- event once. NULL keys (direct API calls) are unconstrained.
ALTER TABLE events ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(200);

CREATE UNIQUE INDEX IF NOT EXISTS events_user_idempotency_key_uq
    ON events (user_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
