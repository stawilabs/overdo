-- Check-ins: what Overdo plans to say to a person first, and when. Each
-- scheduled version of one is a timer in Trustage.

CREATE TABLE IF NOT EXISTS checkins (
    id            VARCHAR(50)  PRIMARY KEY,
    tenant_id     VARCHAR(50)  NOT NULL,
    partition_id  VARCHAR(50)  NOT NULL DEFAULT '',
    access_id     VARCHAR(50)  NOT NULL DEFAULT '',
    user_id       VARCHAR(50)  NOT NULL,
    goal_id       VARCHAR(50)  NOT NULL,
    kind          VARCHAR(30)  NOT NULL,
    -- slot_key tells check-ins of one kind apart: the task of a work block.
    slot_key      VARCHAR(50)  NOT NULL DEFAULT '',
    -- agreed_at is the time it is for; due_at is later when it has to wait.
    agreed_at     TIMESTAMPTZ  NOT NULL,
    due_at        TIMESTAMPTZ  NOT NULL,
    status        VARCHAR(20)  NOT NULL DEFAULT 'scheduled',
    -- ingest_status is done once Trustage has the timer of this version.
    ingest_status VARCHAR(20)  NOT NULL DEFAULT 'pending',
    -- message_id belongs to agreed_at, however often it is scheduled for that.
    message_id    VARCHAR(100) NOT NULL DEFAULT '',
    -- sent_at is when this check-in was last sent; scheduling it again keeps it.
    sent_at       TIMESTAMPTZ,
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    created_by    VARCHAR(50)  NOT NULL DEFAULT '',
    modified_by   VARCHAR(50)  NOT NULL DEFAULT '',
    deleted_at    TIMESTAMPTZ,
    -- version counts the schedules; only the timer of the current one may fire.
    version       BIGINT       NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS checkins_user_goal_kind_slot_uq ON checkins (user_id, goal_id, kind, slot_key);
CREATE INDEX IF NOT EXISTS checkins_ingest_modified_idx ON checkins (ingest_status, modified_at);
-- What hourly maintenance reads: finished and overdue check-ins, old messages and
-- usage counts.
CREATE INDEX IF NOT EXISTS checkins_status_modified_idx ON checkins (status, modified_at);
CREATE INDEX IF NOT EXISTS checkins_status_due_idx ON checkins (status, due_at);
CREATE INDEX IF NOT EXISTS conversation_turns_created_idx ON conversation_turns (created_at);
CREATE INDEX IF NOT EXISTS llm_usage_day_idx ON llm_usage (day);

-- Goals whose check-ins have yet to be planned for what happened to them last. A
-- row is stored with the event and deleted once they are. It is a table of its
-- own because an index on goals would have to be built while goals is in use.
CREATE TABLE IF NOT EXISTS pending_plans (
    id            VARCHAR(50)  PRIMARY KEY,
    tenant_id     VARCHAR(50)  NOT NULL,
    partition_id  VARCHAR(50)  NOT NULL DEFAULT '',
    access_id     VARCHAR(50)  NOT NULL DEFAULT '',
    goal_id       VARCHAR(50)  NOT NULL,
    event_id      VARCHAR(50)  NOT NULL,
    pending_at    TIMESTAMPTZ  NOT NULL,
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    created_by    VARCHAR(50)  NOT NULL DEFAULT '',
    modified_by   VARCHAR(50)  NOT NULL DEFAULT '',
    deleted_at    TIMESTAMPTZ,
    version       BIGINT       NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS pending_plans_goal_uq ON pending_plans (goal_id);
CREATE INDEX IF NOT EXISTS pending_plans_pending_idx ON pending_plans (pending_at);
