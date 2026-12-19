-- Conversations: one per user, the turns they exchange, the coach's working
-- state for the conversation, and what each user used up per day.

CREATE TABLE IF NOT EXISTS conversations (
    id                 VARCHAR(50)  PRIMARY KEY,
    tenant_id          VARCHAR(50)  NOT NULL,
    partition_id       VARCHAR(50)  NOT NULL DEFAULT '',
    access_id          VARCHAR(50)  NOT NULL DEFAULT '',
    user_id            VARCHAR(50)  NOT NULL,
    channel            VARCHAR(50)  NOT NULL DEFAULT '',
    status             VARCHAR(20)  NOT NULL DEFAULT 'active',
    paused_until       TIMESTAMPTZ,
    welcome_message_id VARCHAR(100) NOT NULL DEFAULT '',
    welcome_sent_at    TIMESTAMPTZ,
    timezone_set       BOOLEAN      NOT NULL DEFAULT FALSE,
    -- When check-ins were planned for the goals the person had before.
    checkins_planned_at TIMESTAMPTZ,
    slowdown_at         TIMESTAMPTZ,
    slowdown_message_id VARCHAR(100) NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at        TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    created_by         VARCHAR(50)  NOT NULL DEFAULT '',
    modified_by        VARCHAR(50)  NOT NULL DEFAULT '',
    deleted_at         TIMESTAMPTZ,
    version            BIGINT       NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS conversations_user_uq ON conversations (user_id);

CREATE TABLE IF NOT EXISTS conversation_turns (
    id               VARCHAR(50)  PRIMARY KEY,
    tenant_id        VARCHAR(50)  NOT NULL,
    partition_id     VARCHAR(50)  NOT NULL DEFAULT '',
    access_id        VARCHAR(50)  NOT NULL DEFAULT '',
    -- seq is the order the turns arrived in.
    seq              BIGSERIAL    NOT NULL,
    message_id       VARCHAR(100) NOT NULL,
    user_id          VARCHAR(50)  NOT NULL,
    channel          VARCHAR(50)  NOT NULL DEFAULT '',
    status           VARCHAR(20)  NOT NULL DEFAULT 'received',
    leased_until     TIMESTAMPTZ  NOT NULL DEFAULT '-infinity',
    intent           VARCHAR(50)  NOT NULL DEFAULT '',
    -- plan is the interpreted intent, stored before it is applied.
    plan             JSONB,
    reply_message_id VARCHAR(100) NOT NULL DEFAULT '',
    reply_text       TEXT         NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    created_by       VARCHAR(50)  NOT NULL DEFAULT '',
    modified_by      VARCHAR(50)  NOT NULL DEFAULT '',
    deleted_at       TIMESTAMPTZ,
    version          BIGINT       NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS conversation_turns_message_uq ON conversation_turns (message_id);
CREATE INDEX IF NOT EXISTS conversation_turns_user_created_idx ON conversation_turns (user_id, created_at);

CREATE TABLE IF NOT EXISTS conversation_states (
    id            VARCHAR(50)  PRIMARY KEY,
    tenant_id     VARCHAR(50)  NOT NULL,
    partition_id  VARCHAR(50)  NOT NULL DEFAULT '',
    access_id     VARCHAR(50)  NOT NULL DEFAULT '',
    user_id       VARCHAR(50)  NOT NULL,
    focus_goal_id VARCHAR(50)  NOT NULL DEFAULT '',
    awaiting      VARCHAR(50)  NOT NULL DEFAULT '',
    -- offered_task_id and offered_at are the step and time a "yes" accepts.
    offered_task_id VARCHAR(50) NOT NULL DEFAULT '',
    offered_at    TIMESTAMPTZ,
    turns         JSONB        NOT NULL DEFAULT '[]',
    -- claimed_by is the message being worked on for this person, until claimed_until.
    claimed_by    VARCHAR(100) NOT NULL DEFAULT '',
    claimed_until TIMESTAMPTZ  NOT NULL DEFAULT '-infinity',
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    created_by    VARCHAR(50)  NOT NULL DEFAULT '',
    modified_by   VARCHAR(50)  NOT NULL DEFAULT '',
    deleted_at    TIMESTAMPTZ,
    -- version is the optimistic-concurrency counter: a save names the version it read.
    version       BIGINT       NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS conversation_states_user_uq ON conversation_states (user_id);

CREATE TABLE IF NOT EXISTS llm_usage (
    id           VARCHAR(50) PRIMARY KEY,
    tenant_id    VARCHAR(50) NOT NULL,
    partition_id VARCHAR(50) NOT NULL DEFAULT '',
    access_id    VARCHAR(50) NOT NULL DEFAULT '',
    user_id      VARCHAR(50) NOT NULL,
    day          DATE        NOT NULL,
    calls        INTEGER     NOT NULL DEFAULT 0,
    -- checkin_claims names the check-ins sent on this day, so that they stay under the daily cap.
    checkin_claims TEXT      NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_by   VARCHAR(50) NOT NULL DEFAULT '',
    modified_by  VARCHAR(50) NOT NULL DEFAULT '',
    deleted_at   TIMESTAMPTZ,
    version      BIGINT      NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS llm_usage_user_day_uq ON llm_usage (user_id, day);
