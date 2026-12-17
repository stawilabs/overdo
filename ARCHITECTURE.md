# Overdo — System Architecture

> A goal coach that automatically schedules work on your calendar and recognizes real effort.

**Status**: Proposed design (2026-02-20). The launched service differs; see below.

> **As built for launch** (where this document disagrees, the code wins):
> - **No NATS, Valkey or projection tables.** Events are appended to Postgres with a per-goal `seq` (unique
>   `(goal_id, seq)`, optimistic retry). Progress and effort are folded from the goal's event log on read
>   (`business/projection.go`).
> - **LLM**: any OpenAI-compatible Chat Completions API through the official `openai-go` SDK (`pkg/llm`), configured
>   by `LLM_BASE_URL`, `LLM_MODEL` and `LLM_API_KEY`. BAML was removed (it needs CGO). In the cluster it calls the
>   AI gateway's `stawi-chat` model.
> - **Auth**: every `/api/v1` route needs a verified JWT (Frame); the subject is the user. Goals are owner-checked
>   on every call. Calls that reach the LLM are capped per user per day (`LLM_DAILY_CALLS_PER_USER`).
> - **Calendar**: optional. Accepting a task books a slot inside the user's working hours and days; a calendar
>   failure is recorded and never fails the accept. OAuth state is HMAC-signed and expires.
> - **Deployment**: `stawi-org/deployment.manifests`, `domains/platform/overdo` (the migration Job runs `setup`).

---

## Table of Contents

1. [System Overview](#1-system-overview)
2. [Architecture Decision Records](#2-architecture-decision-records)
3. [Component Architecture](#3-component-architecture)
4. [Data Architecture](#4-data-architecture)
5. [Event Catalog](#5-event-catalog)
6. [Projection Design](#6-projection-design)
7. [LLM Coach Design](#7-llm-coach-design)
8. [Calendar Adapter Design](#8-calendar-adapter-design)
9. [Review Loop Design](#9-review-loop-design)
10. [API Surface](#10-api-surface)
11. [Security & Multi-tenancy](#11-security--multi-tenancy)
12. [Infrastructure & Deployment](#12-infrastructure--deployment)
13. [Operational Concerns](#13-operational-concerns)
14. [Scaling Path](#14-scaling-path)
15. [What We Intentionally Do Not Build](#15-what-we-intentionally-do-not-build)

---

## 1. System Overview

### The Product Loop

```
goals → actions → effort → next best step → calendar
```

Expanded:

```
events
  → projections
      → LLM proposes next step + estimate
           → user accepts
                → calendar entry
                     → work session
                          → events
                               → (review checkpoint)
                                    → improvement action
                                         → back into the loop
```

### High-Level Architecture

```
┌─────────────────────────────────────────────────────────────────┐
│                      Client Applications                         │
│                   (Web SPA / Mobile / CLI)                        │
└──────────────────────────┬──────────────────────────────────────┘
                           │ Connect RPC
                           │
┌──────────────────────────▼──────────────────────────────────────┐
│                    Overdo Service (Go / Frame)                    │
│                                                                  │
│  ┌────────────┐  ┌────────────┐  ┌─────────────┐  ┌──────────┐ │
│  │  Handlers  │→ │  Business   │→ │ Repository  │→ │ Postgres │ │
│  │ (Connect)  │  │   Logic     │  │  (GORM)     │  │          │ │
│  └────────────┘  └─────┬──────┘  └─────────────┘  └──────────┘ │
│                        │                                         │
│                  Events (NATS)                                   │
│                        │                                         │
│  ┌─────────────────────▼───────────────────────────────────────┐ │
│  │              Frame Abstraction Layer                          │ │
│  │  datastore.Manager   events.Manager   queue.Manager          │ │
│  │  cache.Manager       workerpool       security.Manager       │ │
│  └──────┬───────────────────┬────────────────────┬─────────────┘ │
│         │                   │                    │               │
│  ┌──────▼─────┐     ┌──────▼──────┐     ┌──────▼──────┐        │
│  │ PostgreSQL │     │    NATS     │     │   Valkey    │        │
│  │(EventStore │     │ (JetStream) │     │  (Cache)    │        │
│  │+Projections)│    └─────────────┘     └─────────────┘        │
│  └────────────┘                                                  │
│                                                                  │
│  ┌──────────────────────────────────────────────────────────────┐ │
│  │                   External Adapters                           │ │
│  │  ┌───────────────┐  ┌──────────────┐  ┌──────────────────┐  │ │
│  │  │ Google Cal    │  │ Microsoft    │  │ LLM Provider     │  │ │
│  │  │ (OAuth2)      │  │ Graph API    │  │ (Anthropic API)  │  │ │
│  │  │               │  │ (OAuth2)     │  │                  │  │ │
│  │  └───────────────┘  └──────────────┘  └──────────────────┘  │ │
│  └──────────────────────────────────────────────────────────────┘ │
└──────────────────────────────────────────────────────────────────┘
```

### Component Count: 4 Internal + 3 External

| # | Component | Role |
|---|-----------|------|
| 1 | Event Store | Single PostgreSQL table — source of truth |
| 2 | Progress Projection | Derived read model per goal |
| 3 | Effort Projection | Derived read model per goal |
| 4 | LLM Coach | Stateless — receives projections, returns proposals |
| E1 | Google Calendar Adapter | OAuth2 + create/update/delete events |
| E2 | Microsoft Calendar Adapter | OAuth2 + Graph API events |
| E3 | LLM Provider | Anthropic Claude API |

---

## 2. Architecture Decision Records

### ADR-001: Event-Sourced with PostgreSQL (not a separate event store)

**Status**: Accepted

**Context**: The system's core loop is event-driven (goals → actions → effort → review). We need an append-only log of all state changes. A dedicated event store (EventStoreDB, Axon) adds operational complexity.

**Decision**: Use PostgreSQL as both event store and projection store. Events are append-only rows in a single `events` table. Projections are materialized in separate tables, rebuilt from events.

**Rationale**:
- PostgreSQL is already in the stack (Frame's datastore)
- Single database to operate, back up, monitor
- JSONB for flexible event payloads
- Event volume is low (humans produce ~10-50 events/day per goal)
- Can migrate to dedicated event store later if needed

**Consequences**:
- (+) Simple operations, single backup strategy
- (+) Transactional consistency between events and projections
- (-) No built-in event subscriptions (use NATS for that)
- (-) Replay requires table scan (acceptable at this scale)

---

### ADR-002: Frame's Event System for Async Processing

**Status**: Accepted

**Context**: After an event is persisted, projections must be updated and side effects triggered (calendar creation, LLM calls). These should not block the user request.

**Decision**: Use Frame's `events.Manager` with NATS JetStream as the transport. Each domain event is published after persistence. Event handlers update projections and trigger side effects.

**Rationale**:
- Frame already provides `EventI` interface, `Emit()`, and subscriber infrastructure
- NATS JetStream provides durable delivery with at-least-once semantics
- Worker pool handles concurrent event processing
- Consistent with how other services in the ecosystem work

**Consequences**:
- (+) Decoupled event handling
- (+) Retries on failure
- (+) Familiar pattern from antinvestor services
- (-) Eventually consistent projections (acceptable — latency is sub-second)

---

### ADR-003: Connect RPC for All APIs

**Status**: Accepted

**Context**: Need a typed API for web, mobile, and potential CLI clients.

**Decision**: Use Connect RPC with protobuf definitions. Define all service methods in `.proto` files under `proto/overdo/v1/`.

**Rationale**:
- Type-safe contracts
- Browser-compatible (Connect protocol over HTTP)
- Streaming support for future real-time features
- Consistent with antinvestor API patterns
- Generated Go server + TypeScript client

**Consequences**:
- (+) Strong contracts between client and server
- (+) Generated code reduces boilerplate
- (-) Requires buf toolchain for code generation

---

### ADR-004: Stateless LLM Coach

**Status**: Accepted

**Context**: The LLM must help users by proposing next actions, time estimates, and encouragement. It must not become a source of truth.

**Decision**: The LLM is called with a fully assembled context (goal + projections + recent events + user message) and returns a structured response. It has no memory, no state, no direct database access.

**Rationale**:
- Projections already contain all computed state
- LLM hallucination cannot corrupt system state
- Easy to swap providers or models
- Deterministic system behavior regardless of LLM quality
- Cost-efficient: one call per user interaction, not continuous

**Consequences**:
- (+) LLM failures are non-fatal (user can still see projections)
- (+) Testable: mock the LLM, verify system behavior
- (+) No token cost for maintaining conversation history
- (-) No multi-turn conversation (by design — this is a coach, not a chatbot)

---

### ADR-005: Calendar is a Projection, Not a Source of Truth

**Status**: Accepted

**Context**: Users schedule work sessions via Google Calendar or Microsoft 365. The calendar must reflect accepted tasks but must never be the authoritative record.

**Decision**: Calendar events are created as side effects of `TaskAccepted` events. The event store remains the source of truth. Calendar event IDs are stored for update/delete operations. If a calendar event is deleted externally, the task remains in the system.

**Rationale**:
- Calendar APIs are unreliable (rate limits, auth expiry, sync delays)
- Users may have multiple calendars or switch providers
- Event store provides complete audit trail
- Calendar sync can be replayed from events

**Consequences**:
- (+) System works even if calendar API is down
- (+) Can switch calendar providers without data loss
- (-) Calendar may drift from system state (mitigated by periodic sync)

---

### ADR-006: Single Modular Monolith

**Status**: Accepted

**Context**: This is a new product with a small team. Microservices add deployment and operational complexity without benefit at this scale.

**Decision**: Single Go binary, modular internal structure. Extract services only when proven necessary.

**Rationale**:
- One deployment unit
- Shared database transactions
- Simple local development
- Frame supports modular monolith pattern

**Consequences**:
- (+) Fast iteration, simple deployment
- (+) No network overhead between components
- (-) Must maintain internal module boundaries through discipline

---

## 3. Component Architecture

### Internal Module Structure

```
overdo/
├── proto/
│   └── overdo/v1/
│       ├── events.proto          # Event payload types
│       ├── goals.proto           # Goal service RPCs
│       ├── coach.proto           # Coach service RPCs
│       ├── calendar.proto        # Calendar service RPCs
│       └── reviews.proto         # Review service RPCs
│
├── cmd/
│   └── server/
│       └── main.go               # Frame service entry point
│
├── apps/
│   └── default/
│       ├── handlers/             # Connect RPC handlers
│       │   ├── goal_handler.go
│       │   ├── coach_handler.go
│       │   ├── calendar_handler.go
│       │   └── review_handler.go
│       │
│       ├── business/             # Domain logic (pure)
│       │   ├── goal_service.go
│       │   ├── coach_service.go
│       │   ├── calendar_service.go
│       │   ├── review_service.go
│       │   ├── scheduler.go      # Slot-finding logic
│       │   └── projection_builder.go
│       │
│       ├── repository/           # Data access
│       │   ├── event_repo.go     # Append-only event store
│       │   ├── goal_repo.go
│       │   ├── progress_repo.go  # Progress projection table
│       │   ├── effort_repo.go    # Effort projection table
│       │   └── calendar_repo.go  # Calendar event reference table
│       │
│       ├── models/               # Domain models (GORM)
│       │   ├── event.go
│       │   ├── goal.go
│       │   ├── progress.go
│       │   ├── effort.go
│       │   └── calendar_entry.go
│       │
│       └── events/               # Frame event handlers
│           ├── projection_updater.go   # Updates projections on events
│           ├── calendar_syncer.go      # Creates/updates calendar on TaskAccepted
│           └── review_scheduler.go     # Schedules reviews after N sessions
│
├── pkg/
│   ├── calendar/                 # Calendar provider abstraction
│   │   ├── provider.go           # Interface
│   │   ├── google.go             # Google Calendar implementation
│   │   └── microsoft.go          # Microsoft Graph implementation
│   │
│   └── llm/                      # LLM provider abstraction
│       ├── coach.go              # Interface
│       └── claude.go             # Anthropic Claude implementation
│
├── migrations/
│   └── 0001/
│       └── 0001_initial_schema_up.sql
│
├── buf.gen.yaml
├── buf.yaml
├── go.mod
├── go.sum
├── Dockerfile
├── docker-compose.yml
└── Makefile
```

### Dependency Flow (Strict)

```
handlers → business → repository → PostgreSQL
                ↓
           events.Manager → NATS → event handlers → repository
                ↓
           pkg/calendar → Google/Microsoft APIs
                ↓
           pkg/llm → Anthropic API
```

Rules:
- Handlers never access repositories directly
- Business layer owns all domain logic
- Event handlers only call business layer or repositories
- External adapters (`pkg/`) are injected as interfaces
- No circular dependencies

---

## 4. Data Architecture

### 4.1 Events Table (Source of Truth)

```sql
CREATE TABLE events (
    id          VARCHAR(50) PRIMARY KEY,
    tenant_id   VARCHAR(50) NOT NULL,
    user_id     VARCHAR(50) NOT NULL,
    goal_id     VARCHAR(50),
    type        VARCHAR(100) NOT NULL,
    payload     JSONB NOT NULL DEFAULT '{}',
    version     BIGINT NOT NULL,              -- per-goal sequence number
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    -- Constraints
    CONSTRAINT events_goal_version_unique UNIQUE (goal_id, version)
);

-- Indexes
CREATE INDEX idx_events_user ON events(user_id);
CREATE INDEX idx_events_goal ON events(goal_id);
CREATE INDEX idx_events_type ON events(type);
CREATE INDEX idx_events_created ON events(created_at);
CREATE INDEX idx_events_tenant ON events(tenant_id);
```

**Design notes**:
- `version` is a per-goal monotonically increasing sequence number. This provides optimistic concurrency control: if two events try to write the same version for the same goal, one fails.
- `payload` is JSONB — each event type has its own payload schema (defined in protobuf, stored as JSON).
- Events are **never updated or deleted**. This table is append-only.
- `tenant_id` supports multi-tenancy from day one (Frame's BaseModel convention).

### 4.2 Goals Table (Convenience, Derivable)

```sql
CREATE TABLE goals (
    id          VARCHAR(50) PRIMARY KEY,
    tenant_id   VARCHAR(50) NOT NULL,
    user_id     VARCHAR(50) NOT NULL,
    title       VARCHAR(500) NOT NULL,
    description TEXT,
    status      VARCHAR(50) NOT NULL DEFAULT 'active',  -- active, paused, completed, abandoned
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at  TIMESTAMPTZ,
    version     BIGINT NOT NULL DEFAULT 1,

    CONSTRAINT goals_user_idx UNIQUE (user_id, title)
);

CREATE INDEX idx_goals_user ON goals(user_id);
CREATE INDEX idx_goals_tenant ON goals(tenant_id);
CREATE INDEX idx_goals_status ON goals(status);
```

**Design notes**:
- This table is a convenience projection. It could be derived entirely from `GoalCreated`, `GoalPaused`, `GoalCompleted`, `GoalAbandoned` events.
- Keeps it for efficient listing and filtering without replaying events.
- `status` transitions: `active → paused → active`, `active → completed`, `active → abandoned`.

### 4.3 Progress Projection Table

```sql
CREATE TABLE progress_projections (
    id                VARCHAR(50) PRIMARY KEY,
    tenant_id         VARCHAR(50) NOT NULL,
    goal_id           VARCHAR(50) NOT NULL UNIQUE,
    completed_tasks   INTEGER NOT NULL DEFAULT 0,
    open_tasks        INTEGER NOT NULL DEFAULT 0,
    total_tasks       INTEGER NOT NULL DEFAULT 0,
    milestones_done   INTEGER NOT NULL DEFAULT 0,
    last_activity_at  TIMESTAMPTZ,
    last_event_id     VARCHAR(50),              -- watermark: last processed event
    modified_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version           BIGINT NOT NULL DEFAULT 1,

    CONSTRAINT fk_progress_goal FOREIGN KEY (goal_id) REFERENCES goals(id)
);

CREATE INDEX idx_progress_goal ON progress_projections(goal_id);
```

### 4.4 Effort Projection Table

```sql
CREATE TABLE effort_projections (
    id                  VARCHAR(50) PRIMARY KEY,
    tenant_id           VARCHAR(50) NOT NULL,
    goal_id             VARCHAR(50) NOT NULL UNIQUE,
    total_time_spent    INTEGER NOT NULL DEFAULT 0,    -- minutes
    work_sessions       INTEGER NOT NULL DEFAULT 0,
    active_days         INTEGER NOT NULL DEFAULT 0,
    retry_count         INTEGER NOT NULL DEFAULT 0,
    last_session_at     TIMESTAMPTZ,
    active_days_bitmap  JSONB DEFAULT '[]',            -- date strings for dedup
    last_event_id       VARCHAR(50),                   -- watermark
    modified_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version             BIGINT NOT NULL DEFAULT 1,

    CONSTRAINT fk_effort_goal FOREIGN KEY (goal_id) REFERENCES goals(id)
);

CREATE INDEX idx_effort_goal ON effort_projections(goal_id);
```

**Design notes**:
- `active_days_bitmap` stores date strings (e.g., `["2026-02-18", "2026-02-19"]`) for deduplication when counting active days. At human scale this is tiny.
- `retry_count` increments when a task is re-proposed after a `BlockedReported` event.
- `last_event_id` is a watermark — during replay, skip events already processed.

### 4.5 Calendar Entries Table (Reference Only)

```sql
CREATE TABLE calendar_entries (
    id                  VARCHAR(50) PRIMARY KEY,
    tenant_id           VARCHAR(50) NOT NULL,
    user_id             VARCHAR(50) NOT NULL,
    goal_id             VARCHAR(50) NOT NULL,
    task_event_id       VARCHAR(50) NOT NULL,        -- the TaskAccepted event
    provider            VARCHAR(50) NOT NULL,         -- 'google' or 'microsoft'
    external_event_id   VARCHAR(255) NOT NULL,        -- calendar provider's event ID
    calendar_id         VARCHAR(255),                 -- which calendar
    starts_at           TIMESTAMPTZ NOT NULL,
    ends_at             TIMESTAMPTZ NOT NULL,
    status              VARCHAR(50) NOT NULL DEFAULT 'scheduled',  -- scheduled, completed, cancelled
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version             BIGINT NOT NULL DEFAULT 1,

    CONSTRAINT fk_cal_goal FOREIGN KEY (goal_id) REFERENCES goals(id)
);

CREATE INDEX idx_cal_user ON calendar_entries(user_id);
CREATE INDEX idx_cal_goal ON calendar_entries(goal_id);
CREATE INDEX idx_cal_status ON calendar_entries(status);
CREATE INDEX idx_cal_starts ON calendar_entries(starts_at);
```

### 4.6 OAuth Tokens Table (Calendar Auth)

```sql
CREATE TABLE oauth_tokens (
    id              VARCHAR(50) PRIMARY KEY,
    tenant_id       VARCHAR(50) NOT NULL,
    user_id         VARCHAR(50) NOT NULL,
    provider        VARCHAR(50) NOT NULL,         -- 'google' or 'microsoft'
    access_token    TEXT NOT NULL,                 -- encrypted at rest
    refresh_token   TEXT NOT NULL,                 -- encrypted at rest
    token_type      VARCHAR(50),
    expires_at      TIMESTAMPTZ NOT NULL,
    scopes          TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version         BIGINT NOT NULL DEFAULT 1,

    CONSTRAINT oauth_user_provider_unique UNIQUE (user_id, provider)
);

CREATE INDEX idx_oauth_user ON oauth_tokens(user_id);
```

### 4.7 User Preferences Table

```sql
CREATE TABLE user_preferences (
    id                  VARCHAR(50) PRIMARY KEY,
    tenant_id           VARCHAR(50) NOT NULL,
    user_id             VARCHAR(50) NOT NULL UNIQUE,
    timezone            VARCHAR(100) NOT NULL DEFAULT 'UTC',
    working_hours_start TIME NOT NULL DEFAULT '09:00',
    working_hours_end   TIME NOT NULL DEFAULT '17:00',
    working_days        JSONB NOT NULL DEFAULT '[1,2,3,4,5]',  -- 1=Mon, 7=Sun
    calendar_provider   VARCHAR(50),                            -- preferred provider
    calendar_id         VARCHAR(255),                           -- preferred calendar
    review_frequency    VARCHAR(50) NOT NULL DEFAULT 'weekly',  -- weekly, after_n_sessions
    review_session_count INTEGER NOT NULL DEFAULT 5,            -- if after_n_sessions
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version             BIGINT NOT NULL DEFAULT 1
);
```

### Entity Relationship Diagram

```
┌──────────────┐     ┌──────────────────────┐
│    goals     │────<│       events         │
│              │     │  (append-only log)   │
│  id          │     │  id                  │
│  user_id     │     │  user_id             │
│  title       │     │  goal_id             │
│  status      │     │  type                │
└──────┬───────┘     │  payload (JSONB)     │
       │             │  version             │
       │             └──────────────────────┘
       │
       ├─────────┐
       │         │
┌──────▼───┐  ┌──▼────────────┐
│ progress │  │    effort     │
│projection│  │  projection   │
│          │  │               │
│ goal_id  │  │  goal_id      │
│ open     │  │  time_spent   │
│ done     │  │  sessions     │
│ last_at  │  │  active_days  │
└──────────┘  └───────────────┘
       │
┌──────▼───────────┐     ┌──────────────────┐
│ calendar_entries │     │  oauth_tokens    │
│                  │     │                  │
│  goal_id         │     │  user_id         │
│  external_id     │     │  provider        │
│  starts_at       │     │  access_token    │
│  ends_at         │     │  refresh_token   │
└──────────────────┘     └──────────────────┘
```

---

## 5. Event Catalog

Every state change in the system is an event. Events are immutable and append-only.

### 5.1 Goal Events

| Event Type | Payload | Trigger |
|------------|---------|---------|
| `goal.created` | `{ title, description }` | User creates a goal |
| `goal.updated` | `{ title?, description? }` | User edits goal details |
| `goal.paused` | `{ reason? }` | User pauses a goal |
| `goal.resumed` | `{}` | User resumes a paused goal |
| `goal.completed` | `{ reflection? }` | User marks goal as done |
| `goal.abandoned` | `{ reason? }` | User abandons a goal |

### 5.2 Task Events

| Event Type | Payload | Trigger |
|------------|---------|---------|
| `task.proposed` | `{ description, estimated_minutes, rationale }` | LLM proposes next action |
| `task.accepted` | `{ scheduled_at?, duration_minutes }` | User accepts the proposal |
| `task.rejected` | `{ reason? }` | User rejects the proposal |
| `task.completed` | `{ notes?, actual_minutes? }` | User marks task done |
| `task.skipped` | `{ reason? }` | User skips without completing |

### 5.3 Work Session Events

| Event Type | Payload | Trigger |
|------------|---------|---------|
| `session.started` | `{ task_event_id? }` | User begins working |
| `session.completed` | `{ duration_minutes, notes? }` | User finishes working |
| `session.cancelled` | `{ reason? }` | User cancels mid-session |

### 5.4 Blocker Events

| Event Type | Payload | Trigger |
|------------|---------|---------|
| `blocked.reported` | `{ description, category? }` | User reports being stuck |
| `blocked.resolved` | `{ resolution? }` | Blocker is resolved |

### 5.5 Calendar Events

| Event Type | Payload | Trigger |
|------------|---------|---------|
| `calendar.event_created` | `{ provider, external_id, starts_at, ends_at }` | Calendar entry created |
| `calendar.event_updated` | `{ external_id, starts_at?, ends_at? }` | Calendar entry moved |
| `calendar.event_deleted` | `{ external_id }` | Calendar entry removed |
| `calendar.sync_failed` | `{ provider, error }` | Calendar API error |

### 5.6 Review Events

| Event Type | Payload | Trigger |
|------------|---------|---------|
| `review.started` | `{}` | Review session begins |
| `review.completed` | `{ what_went_well, what_was_hard, what_to_change, confidence }` | User answers questions |
| `review.improvement_proposed` | `{ process_change, next_action, estimated_minutes }` | LLM suggests improvement |

### 5.7 Event Versioning

Events are versioned per goal using the `version` field. This guarantees ordering within a goal's event stream:

```
goal_id=abc, version=1 → goal.created
goal_id=abc, version=2 → task.proposed
goal_id=abc, version=3 → task.accepted
goal_id=abc, version=4 → calendar.event_created
goal_id=abc, version=5 → session.completed
goal_id=abc, version=6 → task.completed
```

Global ordering is by `created_at` timestamp (sufficient at human-event scale).

---

## 6. Projection Design

### 6.1 Progress Projection

**Rebuilt from events**:

| Event | Effect on Progress |
|-------|-------------------|
| `task.proposed` | `open_tasks += 1`, `total_tasks += 1` |
| `task.completed` | `completed_tasks += 1`, `open_tasks -= 1`, `last_activity_at = now` |
| `task.rejected` | `open_tasks -= 1`, `total_tasks -= 1` |
| `task.skipped` | `open_tasks -= 1` |
| `goal.completed` | `milestones_done += 1` |

**Rebuild strategy**: On projection corruption or schema change, replay all events for a goal from the events table. Expected replay time: <100ms per goal (humans produce few events).

### 6.2 Effort Projection

**Rebuilt from events**:

| Event | Effect on Effort |
|-------|-----------------|
| `session.completed` | `work_sessions += 1`, `total_time_spent += duration`, update `active_days`, `last_session_at = now` |
| `blocked.reported` | `retry_count += 1` |

**Active days calculation**: Extract date from `session.completed` timestamp (in user's timezone). Add to `active_days_bitmap` if not present. `active_days = len(active_days_bitmap)`.

### 6.3 Derived Signals (Computed at Read Time, Not Stored)

These are calculated when assembling the LLM context, not persisted:

```
effort_level:
  "high"   if total_time_spent > 120 AND work_sessions > 3
  "medium" if total_time_spent > 30 OR work_sessions > 1
  "low"    otherwise

progress_rate:
  completed_tasks / max(active_days, 1)

stuck_signal:
  true if effort_level == "high" AND completed_tasks == 0

momentum:
  "rising"  if last 3 sessions are within 3 days
  "steady"  if last session is within 7 days
  "fading"  otherwise
```

These are cheap to compute and should not be persisted — they are presentation-layer concerns.

### 6.4 Projection Update Flow

```
User action
  → Handler persists event to events table (synchronous, in transaction)
  → Handler emits event via Frame events.Manager (async, NATS)
  → ProjectionUpdater event handler receives event
  → ProjectionUpdater updates progress_projections and/or effort_projections
  → Projection available for next read
```

**Consistency guarantee**: The event is persisted before the response returns to the user. Projections are eventually consistent (sub-second latency via NATS).

**Idempotency**: Each projection stores `last_event_id`. Event handlers skip events with ID <= watermark. This makes replay safe.

---

## 7. LLM Coach Design

### 7.1 Interface

```
Input (assembled by business layer):
{
  goal:                { title, description, status, created_at }
  progress:            { completed_tasks, open_tasks, total_tasks, milestones_done, last_activity_at }
  effort:              { total_time_spent, work_sessions, active_days, retry_count }
  derived_signals:     { effort_level, progress_rate, stuck_signal, momentum }
  recent_events:       [ last 10 events for this goal ]
  last_review:         { what_went_well, what_was_hard, what_to_change } (if exists)
  user_message:        "..." (optional, for freeform input)
  mode:                "propose" | "review" | "encourage"
}

Output (structured, validated by business layer):
{
  next_action:         "Write the database schema for billing events"
  estimated_minutes:   45
  rationale:           "Based on your progress, the schema is the next concrete step..."
  encouragement:       "You've maintained focus across three sessions..."  (optional)
  process_change:      "..."  (only in review mode)
}
```

### 7.2 Constraints

- The LLM **never** receives the full event history (only last 10 events + projections)
- The LLM **never** modifies state directly
- The LLM output is **always validated** against a schema before use
- If the LLM call fails, the system still works: user sees projections and can create tasks manually
- LLM calls are **not cached** (each proposal should reflect current state)

### 7.3 Prompt Architecture

Three distinct system prompts, selected by `mode`:

| Mode | System Prompt Intent | Output |
|------|---------------------|--------|
| `propose` | Given this goal and progress, suggest the single most impactful next action with a time estimate | `next_action`, `estimated_minutes`, `rationale` |
| `review` | Given this goal, progress, effort, and the user's review answers, suggest one process improvement | `process_change`, `next_action`, `estimated_minutes` |
| `encourage` | Given this effort data, generate genuine recognition of work done | `encouragement` |

### 7.4 Provider Abstraction

```
interface CoachProvider {
    Propose(ctx, CoachInput) → (CoachOutput, error)
}
```

Initial implementation: Anthropic Claude API (Messages API with structured output).

The provider is injected into the business layer. Swapping to a different LLM requires only implementing this interface.

### 7.5 Cost & Rate Considerations

- ~1 LLM call per user interaction (propose, review, encourage)
- Expected: 5-20 calls per user per day
- Use `claude-haiku-4-5` for encourage mode (cheap, fast)
- Use `claude-sonnet-4-6` for propose and review modes (better reasoning)
- Token budget per call: ~2K input, ~500 output

---

## 8. Calendar Adapter Design

### 8.1 Provider Interface

```
interface CalendarProvider {
    // Auth
    GetAuthURL(state) → URL
    ExchangeCode(code) → OAuthTokens
    RefreshToken(refreshToken) → OAuthTokens

    // Calendar operations
    ListCalendars(ctx, tokens) → []Calendar
    FindFreeSlots(ctx, tokens, calendarID, duration, workingHours, searchWindow) → []TimeSlot
    CreateEvent(ctx, tokens, calendarID, event) → ExternalEventID
    UpdateEvent(ctx, tokens, calendarID, externalEventID, event) → error
    DeleteEvent(ctx, tokens, calendarID, externalEventID) → error
}
```

### 8.2 Google Calendar Implementation

- OAuth2 scopes: `https://www.googleapis.com/auth/calendar.events`, `https://www.googleapis.com/auth/calendar.readonly`
- Uses Google Calendar API v3
- FreeBusy API for slot finding
- Event creation with `conferenceData` excluded (keep it simple)

### 8.3 Microsoft Graph Implementation

- OAuth2 scopes: `Calendars.ReadWrite`
- Uses Microsoft Graph API v1.0
- `/me/calendar/getSchedule` for free/busy
- `/me/events` for CRUD

### 8.4 Slot-Finding Algorithm

```
FindNextFreeSlot(duration, workingHours, searchWindow):
    1. Get user's working hours and working days from preferences
    2. Generate candidate slots:
       - Start from tomorrow (never today — give the user breathing room)
       - For each working day in search window (default: 7 days):
           - Generate 30-minute-aligned slots within working hours
           - Filter slots where end <= working_hours_end
    3. Get busy times from calendar provider (FreeBusy API)
    4. Remove candidate slots that overlap with busy times
    5. Return first available slot of >= requested duration
    6. If no slot found in window, extend window by 7 days (max 28 days)
    7. If still no slot, return error: "No available slots found"
```

**Design notes**:
- 30-minute alignment keeps calendars tidy
- "Tomorrow, not today" prevents stress scheduling
- Search window prevents unbounded API calls
- The algorithm is intentionally simple — no priority scoring, no slot optimization

### 8.5 Calendar Sync Flow

```
TaskAccepted event
  → CalendarSyncer event handler
      → Load user preferences (timezone, working hours)
      → Load OAuth tokens for user's provider
      → Call FindFreeSlots on provider
      → Call CreateEvent on provider
      → Persist CalendarEntry to calendar_entries table
      → Emit calendar.event_created event

WorkSessionCompleted event
  → CalendarSyncer event handler
      → Update calendar_entries status to 'completed'
      → (Optional) Update calendar event description with outcome

TaskSkipped / TaskRejected event
  → CalendarSyncer event handler
      → Call DeleteEvent on provider
      → Update calendar_entries status to 'cancelled'
      → Emit calendar.event_deleted event
```

### 8.6 Token Refresh Strategy

- Store encrypted tokens in `oauth_tokens` table
- Before each API call, check `expires_at`
- If expired (or within 5-minute buffer), refresh automatically
- If refresh fails (revoked), mark token as invalid and notify user
- User must re-authorize via OAuth flow

---

## 9. Review Loop Design

### 9.1 Review Triggers

Reviews are triggered by one of:

| Trigger | Condition | Event |
|---------|-----------|-------|
| Weekly | 7 days since last `review.completed` for this goal | Cron check |
| Session count | N `session.completed` events since last review (default N=5) | Event handler check |
| Manual | User requests a review | Direct API call |

### 9.2 Review Flow

```
┌──────────────┐
│ Trigger       │
│ (cron/event/  │
│  manual)      │
└──────┬───────┘
       │
       ▼
┌──────────────┐
│ review.      │  System emits this event
│ started      │
└──────┬───────┘
       │
       ▼
┌──────────────────────────────────────┐
│ User answers 3 questions:            │
│                                      │
│  1. What helped?                     │
│  2. What blocked you?                │
│  3. What would you do differently?   │
│                                      │
│  + confidence level (1-5)            │
└──────────────┬───────────────────────┘
               │
               ▼
┌──────────────────────┐
│ review.completed     │  Answers persisted as event
└──────────┬───────────┘
           │
           ▼
┌──────────────────────────────────────┐
│ LLM (review mode)                    │
│                                      │
│ Input: goal + projections + answers  │
│ Output: one process_change           │
│         one next_action              │
│         one time estimate            │
└──────────┬───────────────────────────┘
           │
           ▼
┌──────────────────────────┐
│ review.improvement_      │
│ proposed                 │
└──────────┬───────────────┘
           │
           ▼
┌──────────────────────────┐
│ task.proposed            │  Re-enters the normal loop
└──────────────────────────┘
```

### 9.3 Calendar Integration for Reviews

A review session is scheduled exactly like a work session:

```
Title: "Review: <goal title>"
Duration: 15 minutes
Description: "Reflect on progress and plan next steps for <goal>"
```

The review uses the same `FindNextFreeSlot` algorithm but with a fixed 15-minute duration.

### 9.4 Review Constraints

- A review produces **exactly one** process change and **one** next action
- Not a list. One each. This prevents analysis paralysis.
- The improvement action becomes a normal `task.proposed` event
- Reviews do NOT get their own projection table (reuse progress + effort projections)

---

## 10. API Surface

### 10.1 Connect RPC Services

```protobuf
// Goals service
service GoalService {
  rpc CreateGoal(CreateGoalRequest) returns (Goal);
  rpc GetGoal(GetGoalRequest) returns (Goal);
  rpc ListGoals(ListGoalsRequest) returns (ListGoalsResponse);
  rpc UpdateGoal(UpdateGoalRequest) returns (Goal);
  rpc PauseGoal(PauseGoalRequest) returns (Goal);
  rpc ResumeGoal(ResumeGoalRequest) returns (Goal);
  rpc CompleteGoal(CompleteGoalRequest) returns (Goal);
  rpc AbandonGoal(AbandonGoalRequest) returns (Goal);
  rpc GetGoalDashboard(GetGoalDashboardRequest) returns (GoalDashboard);
}

// Coach service
service CoachService {
  rpc ProposeNextAction(ProposeRequest) returns (Proposal);
  rpc AcceptProposal(AcceptProposalRequest) returns (AcceptProposalResponse);
  rpc RejectProposal(RejectProposalRequest) returns (RejectProposalResponse);
  rpc GetEncouragement(EncouragementRequest) returns (EncouragementResponse);
}

// Session service
service SessionService {
  rpc StartSession(StartSessionRequest) returns (Session);
  rpc CompleteSession(CompleteSessionRequest) returns (Session);
  rpc CancelSession(CancelSessionRequest) returns (Session);
  rpc ReportBlocked(ReportBlockedRequest) returns (BlockedResponse);
  rpc ResolveBlocked(ResolveBlockedRequest) returns (ResolveBlockedResponse);
}

// Calendar service
service CalendarService {
  rpc ConnectCalendar(ConnectCalendarRequest) returns (ConnectCalendarResponse);
  rpc DisconnectCalendar(DisconnectCalendarRequest) returns (DisconnectCalendarResponse);
  rpc GetCalendarStatus(GetCalendarStatusRequest) returns (CalendarStatus);
  rpc ListUpcoming(ListUpcomingRequest) returns (ListUpcomingResponse);
}

// Review service
service ReviewService {
  rpc StartReview(StartReviewRequest) returns (ReviewSession);
  rpc SubmitReview(SubmitReviewRequest) returns (ReviewResult);
  rpc GetLastReview(GetLastReviewRequest) returns (ReviewResult);
}

// Preferences service
service PreferencesService {
  rpc GetPreferences(GetPreferencesRequest) returns (UserPreferences);
  rpc UpdatePreferences(UpdatePreferencesRequest) returns (UserPreferences);
}
```

### 10.2 Key Response Types

```protobuf
message GoalDashboard {
  Goal goal = 1;
  ProgressProjection progress = 2;
  EffortProjection effort = 3;
  repeated Event recent_events = 4;
  Proposal current_proposal = 5;          // if one is pending
  CalendarEntry next_scheduled = 6;       // next upcoming session
  ReviewSummary last_review = 7;          // if exists
  DerivedSignals signals = 8;             // effort_level, momentum, etc.
}

message DerivedSignals {
  string effort_level = 1;                // high, medium, low
  double progress_rate = 2;               // tasks/day
  bool stuck = 3;
  string momentum = 4;                    // rising, steady, fading
}
```

### 10.3 OAuth Callback Endpoints

These are standard HTTP endpoints (not Connect RPC) since they handle browser redirects:

```
GET  /auth/google/callback?code=...&state=...
GET  /auth/microsoft/callback?code=...&state=...
```

These exchange the authorization code for tokens and redirect back to the app.

---

## 11. Security & Multi-tenancy

### 11.1 Authentication

- OAuth2/OIDC via Frame's `security.Manager`
- JWT tokens validated on every request
- User identity extracted from JWT claims
- Same pattern as stawi.org backend

### 11.2 Authorization

- All queries are scoped by `user_id` from JWT (row-level security at the application layer)
- Users can only access their own goals, events, projections, and calendar entries
- `tenant_id` on all tables for future multi-tenancy
- No admin API in v1 (add later if needed)

### 11.3 Data Protection

- OAuth tokens encrypted at rest (AES-256-GCM, key from environment variable)
- Calendar event descriptions contain only `task_id` and `goal_id` (no sensitive content)
- LLM API calls do not include user identity (only goal content)
- Event payloads may contain user-authored text — treat as PII

### 11.4 Rate Limiting

| Endpoint Category | Limit (per minute) |
|-------------------|--------------------|
| Read (goals, projections) | 120 |
| Write (events, sessions) | 30 |
| LLM (propose, review) | 10 |
| Calendar (sync, connect) | 20 |
| Auth (OAuth callbacks) | 10 |

Implemented via Valkey counters using Frame's cache.Manager.

---

## 12. Infrastructure & Deployment

### 12.1 Development Environment

```yaml
# docker-compose.yml
services:
  postgres:
    image: postgres:16-alpine
    environment:
      POSTGRES_DB: overdo_dev
      POSTGRES_USER: overdo
      POSTGRES_PASSWORD: overdo_dev
    ports:
      - "5432:5432"
    volumes:
      - pgdata:/var/lib/postgresql/data
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U overdo"]
      interval: 5s
      timeout: 5s
      retries: 5

  nats:
    image: nats:2-alpine
    command: ["--jetstream", "--store_dir=/data"]
    ports:
      - "4222:4222"
      - "8222:8222"
    volumes:
      - natsdata:/data

  valkey:
    image: valkey/valkey:8-alpine
    ports:
      - "6379:6379"

volumes:
  pgdata:
  natsdata:
```

### 12.2 Production Deployment

```
┌────────────────────────────────────────────────┐
│            Load Balancer / Reverse Proxy         │
│                   (Nginx / Caddy)               │
└──────────────────────┬─────────────────────────┘
                       │
          ┌────────────▼────────────┐
          │    Overdo Service       │
          │    (single Go binary)   │
          │    N replicas           │
          └────┬──────┬──────┬─────┘
               │      │      │
        ┌──────▼┐  ┌──▼───┐  ┌▼──────┐
        │  PG   │  │ NATS │  │Valkey │
        │primary│  │cluster│  │       │
        │+ replica│ │(3)   │  │       │
        └───────┘  └──────┘  └───────┘
```

- Single binary deployment (Go)
- Horizontal scaling: add more service replicas behind load balancer
- Stateless service instances (all state in PostgreSQL/NATS/Valkey)
- Health check: `/healthz` endpoint

### 12.3 Environment Variables

```
# Core
APP_NAME=overdo
APP_ENVIRONMENT=production
APP_HTTP_PORT=8080

# Database
DATABASE_PRIMARY_URL=postgres://overdo:xxx@pg-primary:5432/overdo?sslmode=require
DATABASE_REPLICA_URL=postgres://overdo:xxx@pg-replica:5432/overdo?sslmode=require
DATABASE_MIGRATE=true

# NATS
EVENTS_QUEUE_NAME=overdo-events
EVENTS_QUEUE_URL=nats://nats:4222?jetstream=true&subject=overdo.events

# Cache
CACHE_URL=valkey://valkey:6379

# Auth
OIDC_ISSUER_URL=https://auth.example.com
OIDC_CLIENT_ID=overdo
OIDC_CLIENT_SECRET=xxx

# Calendar - Google
GOOGLE_CLIENT_ID=xxx
GOOGLE_CLIENT_SECRET=xxx
GOOGLE_REDIRECT_URI=https://app.overdo.com/auth/google/callback

# Calendar - Microsoft
MICROSOFT_CLIENT_ID=xxx
MICROSOFT_CLIENT_SECRET=xxx
MICROSOFT_REDIRECT_URI=https://app.overdo.com/auth/microsoft/callback

# LLM
ANTHROPIC_API_KEY=xxx
LLM_MODEL_PROPOSE=claude-sonnet-4-6
LLM_MODEL_REVIEW=claude-sonnet-4-6
LLM_MODEL_ENCOURAGE=claude-haiku-4-5

# Encryption
TOKEN_ENCRYPTION_KEY=xxx  # 32-byte hex-encoded key for OAuth token encryption

# Observability
SENTRY_DSN=xxx
OTEL_EXPORTER_OTLP_ENDPOINT=https://otel-collector:4317
```

---

## 13. Operational Concerns

### 13.1 Observability

Frame provides OpenTelemetry integration. Key observability points:

**Metrics**:
- `overdo.events.emitted` (counter, by type)
- `overdo.projections.updated` (counter, by projection)
- `overdo.llm.calls` (counter, by mode)
- `overdo.llm.latency` (histogram, by mode)
- `overdo.llm.errors` (counter)
- `overdo.calendar.syncs` (counter, by provider, by result)
- `overdo.calendar.token_refreshes` (counter, by provider)

**Traces**:
- Every Connect RPC call gets a trace
- LLM calls are spans within the parent trace
- Calendar API calls are spans within the parent trace
- Event emission and handling are traced

**Logs**:
- Structured JSON logs via Frame's logger
- Event ID, goal ID, user ID on every log line
- LLM input/output logged at debug level (for troubleshooting)

### 13.2 Error Handling

| Failure | Impact | Mitigation |
|---------|--------|------------|
| LLM API down | No proposals, no encouragement | User sees projections and can create tasks manually. Retry with exponential backoff. |
| Calendar API down | Events not scheduled | Events still stored. Retry queue via NATS JetStream. User notified. |
| Calendar token expired | API calls fail | Auto-refresh. If refresh fails, prompt user to re-authorize. |
| NATS down | Projections not updated | Events are persisted in PostgreSQL first. Projections catch up when NATS recovers. |
| PostgreSQL down | Service unavailable | Standard HA: primary + replica with failover. |

### 13.3 Projection Rebuild

If a projection becomes corrupted or a new projection field is added:

1. Reset projection table for affected goals
2. Replay all events for those goals from the events table
3. Projection rebuilds in-place

This is a background operation. At human scale (hundreds of events per goal), replay completes in milliseconds.

```
Rebuild flow:
  1. SELECT * FROM events WHERE goal_id = ? ORDER BY version ASC
  2. For each event, apply projection logic
  3. UPDATE projection row
```

### 13.4 Backup & Recovery

- PostgreSQL: Daily automated backups + WAL archiving for point-in-time recovery
- Events table is the source of truth — everything else can be rebuilt from it
- NATS JetStream: Data is transient (events are replayed from PostgreSQL on recovery)
- Valkey: Cache only, no backup needed

---

## 14. Scaling Path

### Phase 1: Launch (Current Design)

- Single service instance
- Single PostgreSQL instance
- Single NATS instance
- Valkey optional (in-memory cache sufficient)
- Supports: ~1,000 active users

### Phase 2: Growth (~10K users)

- 2-3 service replicas behind load balancer
- PostgreSQL primary + read replica
- NATS JetStream cluster (3 nodes)
- Valkey for distributed rate limiting and session cache
- Add database connection pooling (PgBouncer)

### Phase 3: Scale (~100K users)

- Extract calendar sync as a separate service (highest external dependency, different scaling profile)
- PostgreSQL read replicas for projections
- Partition events table by user_id (hash partitioning)
- LLM call queue with backpressure (prevent thundering herd)
- Consider: separate LLM proxy service for token budget management

### What Never Needs to Scale

- Event volume: Humans produce ~10-50 events per goal per week. Even 100K users = ~5M events/week. PostgreSQL handles this trivially.
- Projection size: One row per goal per projection. 100K users × 5 goals × 2 projections = 1M rows. Trivial.

---

## 15. What We Intentionally Do Not Build

| Feature | Why Not |
|---------|---------|
| Dependency graphs between tasks | Adds complexity with no proven user need |
| Goal hierarchies / sub-goals | One flat level of goals is sufficient to start |
| Social features | This is a personal tool, not a social network |
| Team workflows | Individual focus first |
| Embeddings / RAG | Projections + recent events provide sufficient context |
| Chat history with LLM | Coach is stateless by design — projections are the memory |
| Complex analytics dashboard | Two projections are enough |
| Mobile push notifications | Calendar notifications serve this purpose |
| Recurring tasks | Each task is proposed fresh by the LLM |
| Task priorities / ordering | LLM proposes one task at a time — no ordering needed |
| File attachments | Out of scope for a goal coach |
| Integrations beyond calendar | Calendar is the only external system that matters |

Each of these can be added later without breaking the core architecture. The event store makes future extensions safe — new projections can be built by replaying existing events.

---

## Appendix A: Frame Event Handler Registration

The service initializes all event handlers during startup:

```
Frame service initialization:
  1. WithDatastore()                          → PostgreSQL connection
  2. WithRegisterEvents(                      → Register all domain events
       &GoalCreatedEvent{},
       &TaskProposedEvent{},
       &TaskAcceptedEvent{},
       &SessionCompletedEvent{},
       ...
     )
  3. WithRegisterPublisher("overdo-events", natsURL)
  4. AddSubscriberStartup(registerProjectionUpdater)
  5. AddSubscriberStartup(registerCalendarSyncer)
  6. AddSubscriberStartup(registerReviewScheduler)
  7. Run(ctx, ":8080")
```

Each event handler implements Frame's `EventI` interface:
- `Name()` returns the event type string
- `PayloadType()` returns the payload struct template
- `Validate()` checks payload integrity
- `Execute()` performs side effects (update projections, sync calendar, etc.)

---

## Appendix B: Complete Event Flow Example

**User creates a goal and gets their first scheduled work session:**

```
1. User → CreateGoal RPC
   → Handler validates input
   → Business layer creates goal row
   → Business layer appends GoalCreated event (version=1)
   → events.Manager.Emit("goal.created", payload)
   → Response: Goal{id, title, status=active}

2. NATS delivers goal.created to ProjectionUpdater
   → Creates initial progress_projection row (all zeros)
   → Creates initial effort_projection row (all zeros)

3. User → ProposeNextAction RPC
   → Handler loads goal + projections + recent events
   → Business layer assembles LLM context
   → Business layer calls CoachProvider.Propose()
   → LLM returns: {next_action: "...", estimated_minutes: 45}
   → Business layer appends TaskProposed event (version=2)
   → events.Manager.Emit("task.proposed", payload)
   → Response: Proposal{description, estimated_minutes, rationale}

4. NATS delivers task.proposed to ProjectionUpdater
   → progress_projection: open_tasks=1, total_tasks=1

5. User → AcceptProposal RPC
   → Business layer appends TaskAccepted event (version=3)
   → events.Manager.Emit("task.accepted", payload)
   → Response: {scheduled: true}

6. NATS delivers task.accepted to CalendarSyncer
   → Load user preferences (timezone, working hours)
   → Load OAuth tokens for Google Calendar
   → FindFreeSlots(45min, working_hours, 7_day_window)
   → CreateEvent on Google Calendar
   → Persist CalendarEntry row
   → Append CalendarEventCreated event (version=4)

7. User sees calendar event: "Work on <goal> — 45 min"

8. User → CompleteSession RPC (after doing the work)
   → Business layer appends SessionCompleted event (version=5)
   → Business layer appends TaskCompleted event (version=6)
   → events.Manager.Emit("session.completed", payload)
   → events.Manager.Emit("task.completed", payload)

9. NATS delivers session.completed to ProjectionUpdater
   → effort_projection: work_sessions=1, total_time_spent=45, active_days=1

10. NATS delivers task.completed to ProjectionUpdater
    → progress_projection: completed_tasks=1, open_tasks=0

11. Loop continues: user requests next proposal...
```

---

## Appendix C: Review Loop Example

```
1. ReviewScheduler detects: 5 sessions completed since last review
   → Emit review.started event

2. System schedules review on calendar (15 min slot)

3. User opens review → sees 3 questions

4. User → SubmitReview RPC
   → Answers: {well: "...", hard: "...", change: "...", confidence: 4}
   → Append ReviewCompleted event
   → Business layer assembles LLM review context
   → LLM returns: {process_change: "...", next_action: "...", estimated_minutes: 30}
   → Append review.improvement_proposed event
   → Append task.proposed event (the improvement becomes a normal task)
   → Response: ReviewResult{process_change, next_action}

5. Normal loop continues: user can accept the proposed improvement task
```
