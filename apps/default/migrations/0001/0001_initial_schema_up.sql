-- Overdo initial schema
-- Event-sourced goal coaching system

-- Goals table (convenience projection, derivable from events).
CREATE TABLE IF NOT EXISTS goals (
    id           VARCHAR(50)  PRIMARY KEY,
    tenant_id    VARCHAR(50)  NOT NULL,
    partition_id VARCHAR(50)  NOT NULL DEFAULT '',
    access_id    VARCHAR(50)  NOT NULL DEFAULT '',
    user_id      VARCHAR(50)  NOT NULL,
    title        VARCHAR(500) NOT NULL,
    description  TEXT         NOT NULL DEFAULT '',
    status       VARCHAR(50)  NOT NULL DEFAULT 'active',
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    deleted_at   TIMESTAMPTZ,
    version      BIGINT       NOT NULL DEFAULT 1
);

CREATE INDEX IF NOT EXISTS idx_goals_tenant ON goals(tenant_id);
CREATE INDEX IF NOT EXISTS idx_goals_user ON goals(user_id);
CREATE INDEX IF NOT EXISTS idx_goals_status ON goals(status);
CREATE UNIQUE INDEX IF NOT EXISTS idx_goals_user_title ON goals(user_id, title) WHERE deleted_at IS NULL;

-- Events table (append-only source of truth).
CREATE TABLE IF NOT EXISTS events (
    id           VARCHAR(50)  PRIMARY KEY,
    tenant_id    VARCHAR(50)  NOT NULL,
    partition_id VARCHAR(50)  NOT NULL DEFAULT '',
    access_id    VARCHAR(50)  NOT NULL DEFAULT '',
    user_id      VARCHAR(50)  NOT NULL,
    goal_id      VARCHAR(50),
    type         VARCHAR(100) NOT NULL,
    payload      JSONB        NOT NULL DEFAULT '{}',
    seq          BIGINT       NOT NULL,
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    deleted_at   TIMESTAMPTZ,
    version      BIGINT       NOT NULL DEFAULT 1
);

CREATE INDEX IF NOT EXISTS idx_events_tenant ON events(tenant_id);
CREATE INDEX IF NOT EXISTS idx_events_user ON events(user_id);
CREATE INDEX IF NOT EXISTS idx_events_goal ON events(goal_id);
CREATE INDEX IF NOT EXISTS idx_events_type ON events(type);
CREATE INDEX IF NOT EXISTS idx_events_created ON events(created_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_events_goal_seq ON events(goal_id, seq);

-- Progress projection table.
CREATE TABLE IF NOT EXISTS progress_projections (
    id               VARCHAR(50) PRIMARY KEY,
    tenant_id        VARCHAR(50) NOT NULL,
    partition_id     VARCHAR(50) NOT NULL DEFAULT '',
    access_id        VARCHAR(50) NOT NULL DEFAULT '',
    goal_id          VARCHAR(50) NOT NULL UNIQUE,
    completed_tasks  INTEGER     NOT NULL DEFAULT 0,
    open_tasks       INTEGER     NOT NULL DEFAULT 0,
    total_tasks      INTEGER     NOT NULL DEFAULT 0,
    milestones_done  INTEGER     NOT NULL DEFAULT 0,
    last_activity_at TIMESTAMPTZ,
    last_event_id    VARCHAR(50) NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at       TIMESTAMPTZ,
    version          BIGINT      NOT NULL DEFAULT 1,
    CONSTRAINT fk_progress_goal FOREIGN KEY (goal_id) REFERENCES goals(id)
);

CREATE INDEX IF NOT EXISTS idx_progress_goal ON progress_projections(goal_id);

-- Effort projection table.
CREATE TABLE IF NOT EXISTS effort_projections (
    id                  VARCHAR(50) PRIMARY KEY,
    tenant_id           VARCHAR(50) NOT NULL,
    partition_id        VARCHAR(50) NOT NULL DEFAULT '',
    access_id           VARCHAR(50) NOT NULL DEFAULT '',
    goal_id             VARCHAR(50) NOT NULL UNIQUE,
    total_time_spent    INTEGER     NOT NULL DEFAULT 0,
    work_sessions       INTEGER     NOT NULL DEFAULT 0,
    active_days         INTEGER     NOT NULL DEFAULT 0,
    retry_count         INTEGER     NOT NULL DEFAULT 0,
    last_session_at     TIMESTAMPTZ,
    active_days_bitmap  JSONB       NOT NULL DEFAULT '[]',
    last_event_id       VARCHAR(50) NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at          TIMESTAMPTZ,
    version             BIGINT      NOT NULL DEFAULT 1,
    CONSTRAINT fk_effort_goal FOREIGN KEY (goal_id) REFERENCES goals(id)
);

CREATE INDEX IF NOT EXISTS idx_effort_goal ON effort_projections(goal_id);

-- Calendar entries table (reference to external calendar events).
CREATE TABLE IF NOT EXISTS calendar_entries (
    id                VARCHAR(50)  PRIMARY KEY,
    tenant_id         VARCHAR(50)  NOT NULL,
    partition_id      VARCHAR(50)  NOT NULL DEFAULT '',
    access_id         VARCHAR(50)  NOT NULL DEFAULT '',
    user_id           VARCHAR(50)  NOT NULL,
    goal_id           VARCHAR(50)  NOT NULL,
    task_event_id     VARCHAR(50)  NOT NULL,
    provider          VARCHAR(50)  NOT NULL,
    external_event_id VARCHAR(255) NOT NULL,
    calendar_id       VARCHAR(255) NOT NULL DEFAULT '',
    starts_at         TIMESTAMPTZ  NOT NULL,
    ends_at           TIMESTAMPTZ  NOT NULL,
    status            VARCHAR(50)  NOT NULL DEFAULT 'scheduled',
    created_at        TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    deleted_at        TIMESTAMPTZ,
    version           BIGINT       NOT NULL DEFAULT 1,
    CONSTRAINT fk_cal_goal FOREIGN KEY (goal_id) REFERENCES goals(id)
);

CREATE INDEX IF NOT EXISTS idx_cal_user ON calendar_entries(user_id);
CREATE INDEX IF NOT EXISTS idx_cal_goal ON calendar_entries(goal_id);
CREATE INDEX IF NOT EXISTS idx_cal_status ON calendar_entries(status);
CREATE INDEX IF NOT EXISTS idx_cal_starts ON calendar_entries(starts_at);

-- OAuth tokens table (encrypted calendar provider tokens).
CREATE TABLE IF NOT EXISTS oauth_tokens (
    id            VARCHAR(50)  PRIMARY KEY,
    tenant_id     VARCHAR(50)  NOT NULL,
    partition_id  VARCHAR(50)  NOT NULL DEFAULT '',
    access_id     VARCHAR(50)  NOT NULL DEFAULT '',
    user_id       VARCHAR(50)  NOT NULL,
    provider      VARCHAR(50)  NOT NULL,
    access_token  TEXT         NOT NULL,
    refresh_token TEXT         NOT NULL,
    token_type    VARCHAR(50)  NOT NULL DEFAULT 'Bearer',
    expires_at    TIMESTAMPTZ  NOT NULL,
    scopes        TEXT         NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    deleted_at    TIMESTAMPTZ,
    version       BIGINT       NOT NULL DEFAULT 1
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_oauth_user_provider ON oauth_tokens(user_id, provider) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_oauth_user ON oauth_tokens(user_id);

-- User preferences table.
CREATE TABLE IF NOT EXISTS user_preferences (
    id                   VARCHAR(50)  PRIMARY KEY,
    tenant_id            VARCHAR(50)  NOT NULL,
    partition_id         VARCHAR(50)  NOT NULL DEFAULT '',
    access_id            VARCHAR(50)  NOT NULL DEFAULT '',
    user_id              VARCHAR(50)  NOT NULL,
    timezone             VARCHAR(100) NOT NULL DEFAULT 'UTC',
    working_hours_start  TIME         NOT NULL DEFAULT '09:00',
    working_hours_end    TIME         NOT NULL DEFAULT '17:00',
    working_days         JSONB        NOT NULL DEFAULT '[1,2,3,4,5]',
    calendar_provider    VARCHAR(50)  NOT NULL DEFAULT '',
    calendar_id          VARCHAR(255) NOT NULL DEFAULT '',
    review_frequency     VARCHAR(50)  NOT NULL DEFAULT 'weekly',
    review_session_count INTEGER      NOT NULL DEFAULT 5,
    created_at           TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    modified_at          TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    deleted_at           TIMESTAMPTZ,
    version              BIGINT       NOT NULL DEFAULT 1
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_prefs_user ON user_preferences(user_id) WHERE deleted_at IS NULL;
