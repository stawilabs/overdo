# Overdo Product Completion And Chat Frontend Integration Plan

## 1. Purpose

This document defines what should be put in place to make Overdo genuinely useful as a goal execution system, and how it should be integrated with a chat application that acts as the primary frontend.

It is intentionally implementation-oriented. It covers the product model, missing backend capabilities, chat UX, API contracts, event model, state ownership, reliability, security, observability, testing, and rollout order.

## 2. Current Application Summary

Overdo is currently a Go service built on Frame. It implements an event-sourced goal coaching loop:

```text
goal -> LLM task proposal -> accept/reject -> work session -> events -> projections -> review -> improvement task
```

Current runtime components:

- HTTP JSON API using `net/http`.
- PostgreSQL through Frame datastore.
- NATS/Frame events for asynchronous projection updates.
- Valkey cache manager is wired by Frame, but app-specific cache/rate-limit behavior is not implemented.
- BAML-generated LLM client for task proposals, encouragement, and reviews.
- Google Calendar and Microsoft Calendar provider adapters.
- Kubernetes/Flux deployment manifests.

Current durable state:

- `goals`: convenience table for current goal metadata.
- `events`: append-only source of truth for goal activity.
- `progress_projections`: read model for task counts and activity.
- `effort_projections`: read model for time, sessions, active days, retry count.
- `calendar_entries`: references to external calendar events.
- `oauth_tokens`: encrypted external calendar tokens.
- `user_preferences`: per-user scheduling and review preferences.

Current major gaps:

- The documented architecture says Connect RPC, but implementation is HTTP JSON.
- The calendar scheduling service exists but is not wired into the accepted-task flow.
- There is no native Overdo chat/conversation model. This should be provided by `stawilabs/chat`, not duplicated in Overdo.
- There is no durable current proposal model.
- There is no idempotency for user actions.
- There is no robust per-user authorization enforcement for all goal reads/writes.
- There are no Go tests.
- There is no rate limiting, quota control, or LLM cost accounting.
- There is no notification/reminder loop.
- There is no full review scheduler.
- There is no projection rebuild command.

## 2.1 Current Chat Application Summary

The chat application is in `/home/j/code/stawilabs/chat`. It is not just a frontend. It is a complete messaging platform with:

- A Go default service in `apps/default`.
- A Go gateway service in `apps/gateway`.
- Connect/gRPC protobuf APIs under `proto/chat/v1`.
- Generated Go and Dart SDKs.
- A Flutter client under `ui`.
- Room, subscription, event, delivery, replay, outbox, and authorization models.
- A queue-backed gateway for real-time device delivery.
- Existing typed message payloads, including text, attachments, room changes, calls, motions, votes, form requests, and form submission results.

Important chat primitives Overdo should reuse:

- `ChatService.CreateRoom`
- `ChatService.SendEvent`
- `ChatService.GetHistory`
- `GatewayService.Stream`
- `RoomType.ROOM_TYPE_BOT`
- `RoomEvent`
- `Payload`
- `PayloadType.PAYLOAD_TYPE_TEXT`
- `PayloadType.PAYLOAD_TYPE_FORM_REQUEST`
- `PayloadType.PAYLOAD_TYPE_FORM_SUBMISSION_RESULT`
- `FormRequestContent`
- `FormSubmissionResultContent`
- Room metadata via `google.protobuf.Struct`
- Room subscriptions and roles
- Existing idempotency-by-event-id behavior
- Existing delivery outbox and replay mechanisms

This changes the integration strategy materially:

- Do not add conversation tables to Overdo unless there is a future need to audit chat text inside Overdo.
- Do not make the Flutter client call Overdo directly for the main chat loop.
- Do not create a second realtime channel for Overdo messages.
- Use Chat as the conversation, delivery, and device synchronization layer.
- Use Overdo as the domain service and coaching brain.
- Add a small bridge between Chat room events and Overdo commands.

## 3. Target Product Definition

Overdo should become a personal execution coach that helps a user:

1. Capture goals in natural language.
2. Turn each goal into one small next action.
3. Put accepted actions on the calendar or into a focused work session.
4. Record effort with almost no friction.
5. Detect drift, stuckness, avoidance, and momentum loss.
6. Trigger reviews at useful moments.
7. Suggest one behavior change when the user is not making progress.
8. Preserve all durable state as events and projections.
9. Make the chat app feel like the user's working surface rather than a generic chatbot.

The most important product constraint should remain: Overdo proposes exactly one next action at a time. The system should avoid becoming a task database, project management suite, or open-ended assistant.

## 4. Product Principles

### 4.1 One Action At A Time

The frontend should never show a backlog as the main product surface. The core experience should show:

- The selected goal.
- The current proposed action.
- Why this action was chosen.
- The action's time estimate.
- Clear controls: accept, edit, reject, schedule, start, complete, blocked.

Task lists can exist as history, but they should not become the main workflow.

### 4.2 Chat Plus Structured Controls

The chat application should not be plain free-form chat. It should combine:

- Natural language input for low-friction capture and reflection.
- Structured cards for goal state, proposals, sessions, reviews, and calendar actions.
- Explicit buttons for irreversible or state-changing actions.
- Inline forms for duration, scheduling, blocker category, confidence, and review answers.

The user should be able to type "I finished it in 35 minutes" or click a "Complete" button. Both should produce the same backend event.

### 4.3 Events Are The Product Memory

Conversation history is useful for display, but it must not become the business memory. The durable product memory should be:

- Goals.
- Domain events.
- Projections.
- Review outcomes.
- Calendar entry references.
- Preferences.

The chat app can store messages, but the Overdo domain model must remain the source of truth.

### 4.4 AI Is A Recommender, Not The Authority

The LLM may propose actions, summarize state, classify messages, or suggest review improvements. It must not directly mutate business state. All mutations should go through explicit command endpoints that validate:

- Authenticated user.
- Goal ownership.
- Current state.
- Idempotency key.
- Input constraints.
- Permission to perform the action.

### 4.5 Calendar Is A Projection And Reminder Surface

Calendar entries should not become the source of truth for work. They are external reminders and scheduling aids. If calendar APIs fail, Overdo should still be usable.

## 5. Recommended System Architecture

### 5.1 Logical Components

```text
Chat App
  - Conversation UI
  - Goal dashboard cards
  - Action cards
  - Review forms
  - Calendar status widgets

Chat Services
  - Room and subscription management
  - Message persistence
  - Form request/submission payloads
  - Delivery outbox and gateway streaming
  - Device replay and offline catch-up

Overdo Chat Bridge
  - Chat room bootstrap
  - Chat event consumption
  - Command interpretation
  - Overdo API/client calls
  - Bot Text/Form RoomEvent publishing

Overdo Service
  - Domain commands
  - Event store
  - Projections
  - LLM coach
  - Calendar integration
  - Review scheduler
  - Notification scheduler

Infrastructure
  - PostgreSQL
  - NATS JetStream
  - Valkey
  - OIDC provider
  - OpenTelemetry collector
  - Vault/ExternalSecrets
```

### 5.2 Best Integration Pattern For `stawilabs/chat`

Use `stawilabs/chat` as the conversation and delivery layer. Add an Overdo bridge that connects Chat room events to Overdo domain commands.

The bridge should:

- Watch Chat room events for rooms marked as Overdo rooms.
- Ignore events sent by the Overdo bot itself.
- Interpret user text and form submissions.
- Call Overdo domain APIs or an internal Overdo service client.
- Persist every domain mutation in Overdo.
- Send bot responses back to Chat through `ChatService.SendEvent`.
- Use Chat `FORM_REQUEST` payloads for structured interactive controls.
- Use Chat `FORM_SUBMISSION_RESULT` payloads for submitted completion/review/blocker forms.

Chat should:

- Own rooms, room subscriptions, history, delivery, device replay, read markers, typing, and notifications.
- Render Overdo bot messages inside normal chat threads.
- Render Overdo interactive controls through its existing form-message UI.
- Continue to use `GatewayService.Stream` for real-time delivery.

Overdo should:

- Own goals, events, projections, proposals, sessions, reviews, calendar entries, OAuth tokens, preferences, and LLM prompts.
- Validate all domain mutations.
- Enforce goal ownership.
- Emit Overdo domain events.
- Return domain results that the bridge can translate into Chat payloads.

The Flutter app should not call Overdo directly for the core chat loop. Direct Overdo calls from Flutter are acceptable only for non-chat screens such as a future Overdo dashboard tab, and even then they should use the same authenticated identity and not bypass domain authorization.

### 5.3 Keep The LLM Boundary In Overdo

The chat application may have its own assistant model, but Overdo-specific coaching should stay in Overdo. Otherwise prompts, safety rules, and domain constraints split across systems.

Recommended model:

```text
User message in chat
  -> Chat default service persists RoomEvent
  -> Chat outbox/gateway delivers the user's message to devices
  -> Overdo bridge receives or polls the durable RoomEvent
  -> Overdo loads goal state and recent events
  -> Overdo calls BAML coach or deterministic command interpreter
  -> Overdo mutates domain state if command is valid
  -> Overdo bridge sends Text/Form RoomEvents as the Overdo bot
  -> Chat gateway streams those events to devices
```

## 6. Plane Decomposition

### 6.1 Interaction Plane

Responsibilities:

- Chat thread UI.
- Goal selector.
- Current action card.
- Session timer.
- Review forms.
- Calendar connection flow.
- Notifications and reminders.
- Optimistic UI for safe operations.

Public interfaces:

- `GET /api/v1/me/overdo/home`
- `POST /api/v1/chat/messages`
- `POST /api/v1/goals`
- `POST /api/v1/goals/{goal_id}/proposals`
- `POST /api/v1/goals/{goal_id}/proposals/{proposal_id}/accept`
- `POST /api/v1/goals/{goal_id}/sessions`
- `POST /api/v1/goals/{goal_id}/sessions/{session_id}/complete`
- `POST /api/v1/goals/{goal_id}/reviews`

Trust boundary:

- Browser/client is untrusted.
- All user input must be validated by Overdo.
- Chat-rendered markdown must be sanitized.

### 6.2 Control Plane

Responsibilities:

- Feature flags.
- LLM model routing.
- Rate limits.
- User preferences.
- Review scheduling policy.
- Calendar scheduling policy.
- Notification policy.
- Quotas and cost budgets.

State:

- `user_preferences`
- new `user_feature_flags`
- new `llm_usage_records`
- new `rate_limit_counters` in Valkey

### 6.3 Execution Plane

Responsibilities:

- Goal lifecycle.
- Proposal generation and acceptance.
- Session lifecycle.
- Event append.
- Projection updates.
- Review generation.
- Calendar scheduling and cancellation.
- Notification jobs.
- Chat command interpretation.

Execution rules:

- Business services should validate goal ownership.
- Mutations should use idempotency keys.
- Event append and convenience table updates should be atomic where correctness requires it.
- External side effects should be represented by jobs/outbox entries.

### 6.4 Data Plane

Responsibilities:

- Event store.
- Read projections.
- Chat room link state.
- Processed Chat event state.
- Durable current proposal state.
- Calendar references.
- OAuth tokens.
- Audit records.
- Queue/outbox records.

Primary owner:

- Overdo owns domain data.
- Chat owns rooms, room events, subscriptions, message history, delivery, and device replay.
- Overdo owns the mapping from Chat rooms/events to Overdo goals and commands.

### 6.5 Integration Plane

Responsibilities:

- OIDC auth.
- Anthropic/BAML LLM calls.
- Google Calendar.
- Microsoft Graph Calendar.
- `stawilabs/chat` default service and gateway.
- Overdo bridge worker.
- OpenTelemetry collector.
- NATS JetStream.

Failure posture:

- External LLM failures should degrade to "I cannot propose a new action right now" while preserving existing actions.
- Calendar failures should not block manual work sessions.
- Chat app failures should not corrupt domain state because mutations are idempotent.

## 7. Chat Frontend Product Design

### 7.1 Primary Screens

The chat app should expose Overdo through five surfaces:

1. Home
2. Goal thread
3. Current action
4. Work session
5. Review

#### Home

Purpose:

- Show the user what to do next across all goals.

Contents:

- Active goal count.
- One recommended goal to focus on.
- Current action card if one is pending.
- Scheduled next session if one exists.
- Goals that are fading or stuck.
- Quick entry box: "What do you want to make progress on?"

Required actions:

- Create goal.
- Open goal thread.
- Start current action.
- Schedule current action.
- Complete current action.
- Start review.

#### Goal Thread

Purpose:

- Make each goal feel like a focused conversation with memory.

Contents:

- Conversation history derived from domain events and optional chat messages.
- Goal status header.
- Progress and effort compact stats.
- Current action card.
- Recent work history.
- Review prompt when due.

Required actions:

- Ask for next action.
- Accept/reject/edit proposal.
- Start session.
- Complete session.
- Report blocker.
- Pause/resume/complete/abandon goal.
- Start review.

#### Current Action

Purpose:

- Keep the user focused on one small commitment.

Card fields:

- Action title.
- Estimate.
- Rationale.
- Status: proposed, accepted, scheduled, in progress, completed, skipped, rejected.
- Schedule if present.
- Buttons: Accept, Edit, Reject, Schedule, Start, Complete, Blocked.

#### Work Session

Purpose:

- Capture effort with low friction.

States:

- Ready to start.
- In progress.
- Completed.
- Cancelled.
- Blocked.

Fields:

- Started at.
- Duration timer.
- Notes.
- Task completed flag.
- Blocker description and category if blocked.

#### Review

Purpose:

- Close the loop when effort is not translating into progress.

Fields:

- What went well?
- What was hard?
- What should change?
- Confidence 1-5.

Output:

- One process change.
- One next action.
- Option to accept the next action.

### 7.2 Message Types

The chat app should render typed message blocks, not only strings.

Recommended block union:

```json
{
  "type": "assistant_text",
  "text": "You have been consistent this week. The best next step is small."
}
```

```json
{
  "type": "goal_card",
  "goal": {
    "id": "goal_123",
    "title": "Launch personal blog",
    "status": "active",
    "progress": {
      "completed_tasks": 2,
      "total_tasks": 5
    },
    "effort": {
      "total_time_spent": 180,
      "work_sessions": 4
    },
    "signals": {
      "effort_level": "medium",
      "momentum": "steady",
      "stuck": false
    }
  }
}
```

```json
{
  "type": "proposal_card",
  "proposal": {
    "id": "proposal_123",
    "goal_id": "goal_123",
    "description": "Draft the outline for the first article",
    "estimated_minutes": 30,
    "rationale": "This converts the goal into a publishable unit.",
    "status": "proposed"
  },
  "actions": [
    {"id": "accept", "label": "Accept"},
    {"id": "edit", "label": "Edit"},
    {"id": "reject", "label": "Reject"}
  ]
}
```

```json
{
  "type": "session_card",
  "session": {
    "id": "session_123",
    "goal_id": "goal_123",
    "proposal_id": "proposal_123",
    "status": "in_progress",
    "started_at": "2026-07-17T09:00:00Z"
  }
}
```

```json
{
  "type": "review_form",
  "goal_id": "goal_123",
  "questions": [
    {"id": "what_went_well", "label": "What helped?"},
    {"id": "what_was_hard", "label": "What was hard?"},
    {"id": "what_to_change", "label": "What should change?"},
    {"id": "confidence", "label": "Confidence", "type": "number", "min": 1, "max": 5}
  ]
}
```

### 7.3 Chat Input Interpretation

The chat frontend should support natural language shortcuts, but the backend should normalize them to explicit commands.

Examples:

| User says | Normalized command |
|---|---|
| "I want to learn Spanish" | `CreateGoal` |
| "Give me the next step" | `ProposeNextAction` |
| "Looks good" | `AcceptProposal` |
| "Put it on my calendar" | `ScheduleProposal` |
| "I did 45 minutes" | `CompleteSession` |
| "I am blocked by the API docs" | `ReportBlocked` |
| "This goal is done" | `CompleteGoal` |
| "Let's review" | `StartReview` |

Command interpretation should be conservative:

- If a command would mutate state and confidence is low, ask a clarification question.
- If a command is destructive, require explicit confirmation.
- If the message is ambiguous between goals, ask the user to choose a goal.
- If a duration is missing for session completion, ask for duration or default to timer duration if a session is active.

### 7.4 Chat Thread Mapping

Recommended thread model:

- One Overdo home thread per user for cross-goal triage.
- One Overdo thread per goal.
- Optional ephemeral session thread for focused work mode.

Thread identifiers:

```text
overdo:user:{user_id}:home
overdo:user:{user_id}:goal:{goal_id}
overdo:user:{user_id}:goal:{goal_id}:session:{session_id}
```

The chat app can store UI message history, but Overdo should be able to reconstruct the meaningful thread from events.

## 8. Backend Capabilities To Add

### 8.1 Enforce Ownership On Every Operation

Current handlers often accept `goal_id` and fetch by id without checking `user_id`.

Required repository APIs:

```go
GetByIDForUser(ctx context.Context, goalID, userID string) (*models.Goal, error)
UpdateForUser(ctx context.Context, goal *models.Goal, userID string, fields ...string) (int64, error)
```

Every business operation should accept `userID` and verify ownership before reading projections, events, or calendar entries.

Default behavior:

- Missing auth subject: `401 Unauthorized`.
- Authenticated user accessing another user's goal: `404 Not Found` or `403 Forbidden`.
- Prefer `404` for user-owned resources to avoid leaking existence.

### 8.2 Add Idempotency

Every mutation endpoint should accept:

```http
Idempotency-Key: <client-generated-uuid>
```

Add table:

```sql
CREATE TABLE idempotency_keys (
    id              VARCHAR(50) PRIMARY KEY,
    tenant_id       VARCHAR(50) NOT NULL,
    user_id         VARCHAR(50) NOT NULL,
    key             VARCHAR(255) NOT NULL,
    operation       VARCHAR(100) NOT NULL,
    request_hash    VARCHAR(128) NOT NULL,
    response_json   JSONB,
    status          VARCHAR(30) NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL,
    UNIQUE(user_id, key)
);
```

Behavior:

- First request inserts `processing`.
- Same key and same request hash returns cached response once complete.
- Same key and different request hash returns `409 Conflict`.
- Keys expire after 24 hours for normal UI commands.

Use idempotency for:

- Create goal.
- Propose action.
- Accept/reject/edit proposal.
- Start/complete/cancel session.
- Report blocker.
- Submit review.
- Schedule/cancel calendar entry.

### 8.3 Add Durable Proposal State

Current task proposals are only events. This makes it hard for the UI to know which proposal is current.

Add table:

```sql
CREATE TABLE task_proposals (
    id                 VARCHAR(50) PRIMARY KEY,
    tenant_id          VARCHAR(50) NOT NULL,
    partition_id       VARCHAR(50) NOT NULL DEFAULT '',
    access_id          VARCHAR(50) NOT NULL DEFAULT '',
    user_id            VARCHAR(50) NOT NULL,
    goal_id            VARCHAR(50) NOT NULL REFERENCES goals(id),
    proposed_event_id  VARCHAR(50) NOT NULL,
    description        TEXT NOT NULL,
    estimated_minutes  INTEGER NOT NULL,
    rationale          TEXT NOT NULL DEFAULT '',
    status             VARCHAR(50) NOT NULL DEFAULT 'proposed',
    accepted_event_id  VARCHAR(50),
    rejected_event_id  VARCHAR(50),
    completed_event_id VARCHAR(50),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at         TIMESTAMPTZ,
    version            BIGINT NOT NULL DEFAULT 1
);

CREATE INDEX idx_task_proposals_user ON task_proposals(user_id);
CREATE INDEX idx_task_proposals_goal ON task_proposals(goal_id);
CREATE INDEX idx_task_proposals_status ON task_proposals(status);
CREATE UNIQUE INDEX idx_one_open_proposal_per_goal
    ON task_proposals(goal_id)
    WHERE status IN ('proposed', 'accepted', 'scheduled', 'in_progress');
```

Statuses:

- `proposed`
- `accepted`
- `scheduled`
- `in_progress`
- `completed`
- `rejected`
- `skipped`
- `cancelled`

Events should still be source of truth. The table is a projection/read model for UI ergonomics.

### 8.4 Add Session State

Current session completion is a single event. The chat frontend needs start/in-progress/cancel flows.

Add table:

```sql
CREATE TABLE work_sessions (
    id                VARCHAR(50) PRIMARY KEY,
    tenant_id         VARCHAR(50) NOT NULL,
    partition_id      VARCHAR(50) NOT NULL DEFAULT '',
    access_id         VARCHAR(50) NOT NULL DEFAULT '',
    user_id           VARCHAR(50) NOT NULL,
    goal_id           VARCHAR(50) NOT NULL REFERENCES goals(id),
    proposal_id       VARCHAR(50),
    task_event_id     VARCHAR(50),
    status            VARCHAR(50) NOT NULL DEFAULT 'started',
    started_at        TIMESTAMPTZ NOT NULL,
    completed_at      TIMESTAMPTZ,
    duration_minutes  INTEGER,
    notes             TEXT NOT NULL DEFAULT '',
    task_completed    BOOLEAN NOT NULL DEFAULT false,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at        TIMESTAMPTZ,
    version           BIGINT NOT NULL DEFAULT 1
);

CREATE INDEX idx_work_sessions_user ON work_sessions(user_id);
CREATE INDEX idx_work_sessions_goal ON work_sessions(goal_id);
CREATE INDEX idx_work_sessions_status ON work_sessions(status);
CREATE UNIQUE INDEX idx_one_active_session_per_user
    ON work_sessions(user_id)
    WHERE status = 'started';
```

Add events:

- `session.started`
- `session.completed`
- `session.cancelled`

Use session state to support:

- Timers.
- Resuming an active session after browser refresh.
- Detecting abandoned sessions.
- Accurate duration capture.

### 8.5 Wire Calendar Scheduling Into Task Acceptance

Current `CalendarService.ScheduleWorkSession` is not called from the normal flow.

Recommended flow:

1. User accepts proposal.
2. Backend emits `task.accepted`.
3. If user preference `auto_schedule = true`, enqueue calendar scheduling job.
4. Calendar worker finds slot and creates external event.
5. Backend stores `calendar_entries`.
6. Backend emits `calendar.event_created`.
7. UI receives updated action card with schedule.

Add preference fields:

```sql
ALTER TABLE user_preferences
ADD COLUMN auto_schedule BOOLEAN NOT NULL DEFAULT false,
ADD COLUMN default_session_minutes INTEGER NOT NULL DEFAULT 30,
ADD COLUMN schedule_horizon_days INTEGER NOT NULL DEFAULT 7,
ADD COLUMN min_notice_minutes INTEGER NOT NULL DEFAULT 120,
ADD COLUMN daily_focus_session_limit INTEGER NOT NULL DEFAULT 2;
```

Calendar scheduling should be explicit by default. Auto-schedule can be enabled after the user trusts it.

### 8.6 Add Outbox For External Side Effects

External calendar calls and notifications should not happen inside the same transaction as domain writes.

Add table:

```sql
CREATE TABLE outbox_jobs (
    id             VARCHAR(50) PRIMARY KEY,
    tenant_id      VARCHAR(50) NOT NULL,
    user_id        VARCHAR(50) NOT NULL,
    goal_id        VARCHAR(50),
    type           VARCHAR(100) NOT NULL,
    payload        JSONB NOT NULL DEFAULT '{}',
    status         VARCHAR(50) NOT NULL DEFAULT 'pending',
    attempts       INTEGER NOT NULL DEFAULT 0,
    max_attempts   INTEGER NOT NULL DEFAULT 5,
    next_run_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_error     TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_outbox_pending
    ON outbox_jobs(status, next_run_at)
    WHERE status IN ('pending', 'retrying');
```

Job types:

- `calendar.schedule_work_session`
- `calendar.cancel_work_session`
- `notification.send_reminder`
- `review.schedule_prompt`
- `llm.generate_proposal`

Retry policy:

- Exponential backoff with jitter.
- Max attempts by job type.
- Permanent failure moves to `failed` and emits an event.
- Calendar failures should produce visible UI state.

### 8.7 Add Review Scheduling

The architecture describes review triggers, but the implementation only supports manual start/submit.

Add review state:

```sql
CREATE TABLE review_checkpoints (
    id                  VARCHAR(50) PRIMARY KEY,
    tenant_id           VARCHAR(50) NOT NULL,
    user_id             VARCHAR(50) NOT NULL,
    goal_id             VARCHAR(50) NOT NULL REFERENCES goals(id),
    status              VARCHAR(50) NOT NULL DEFAULT 'due',
    trigger_type        VARCHAR(50) NOT NULL,
    trigger_event_id    VARCHAR(50),
    sessions_since_last INTEGER NOT NULL DEFAULT 0,
    due_at              TIMESTAMPTZ,
    started_at          TIMESTAMPTZ,
    completed_at        TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
```

Triggers:

- Weekly.
- After N sessions.
- When stuck signal is true.
- Manual.
- After repeated blockers.

Review should be shown in chat as a card, not as a modal that interrupts unrelated work.

### 8.8 Add Conversation Display State

There are two viable options.

Preferred option:

- Chat app owns generic message persistence.
- Overdo returns domain cards and assistant replies.
- Overdo does not store full chat messages unless the message caused a domain event.

Do not implement Overdo-owned conversation tables for the `stawilabs/chat` integration. Chat already owns rooms and room events. The schema below is retained only as a fallback for a future deployment where Overdo is used without the Chat service:

```sql
CREATE TABLE conversation_threads (
    id             VARCHAR(50) PRIMARY KEY,
    tenant_id      VARCHAR(50) NOT NULL,
    user_id        VARCHAR(50) NOT NULL,
    goal_id        VARCHAR(50),
    type           VARCHAR(50) NOT NULL,
    title          VARCHAR(500) NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at     TIMESTAMPTZ
);

CREATE TABLE conversation_messages (
    id             VARCHAR(50) PRIMARY KEY,
    tenant_id      VARCHAR(50) NOT NULL,
    thread_id      VARCHAR(50) NOT NULL REFERENCES conversation_threads(id),
    user_id        VARCHAR(50) NOT NULL,
    goal_id        VARCHAR(50),
    role           VARCHAR(30) NOT NULL,
    content        TEXT NOT NULL DEFAULT '',
    blocks         JSONB NOT NULL DEFAULT '[]',
    event_id       VARCHAR(50),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_conversation_messages_thread
    ON conversation_messages(thread_id, created_at);
```

If this is added, do not use conversation messages as input memory by default. Use them only for rendering or for messages that did not produce a domain event.

### 8.9 Add Command Interpretation

Add a service that converts chat input into an explicit command plan.

Interface:

```go
type ChatCommandType string

const (
    CommandCreateGoal       ChatCommandType = "create_goal"
    CommandProposeAction    ChatCommandType = "propose_action"
    CommandAcceptProposal   ChatCommandType = "accept_proposal"
    CommandRejectProposal   ChatCommandType = "reject_proposal"
    CommandScheduleProposal ChatCommandType = "schedule_proposal"
    CommandStartSession     ChatCommandType = "start_session"
    CommandCompleteSession  ChatCommandType = "complete_session"
    CommandReportBlocked    ChatCommandType = "report_blocked"
    CommandStartReview      ChatCommandType = "start_review"
    CommandSubmitReview     ChatCommandType = "submit_review"
    CommandAskQuestion      ChatCommandType = "ask_question"
)

type ChatCommandPlan struct {
    Type              ChatCommandType `json:"type"`
    Confidence        float64         `json:"confidence"`
    RequiresConfirm   bool            `json:"requires_confirm"`
    RequiresSelection bool            `json:"requires_selection"`
    GoalID            string          `json:"goal_id,omitempty"`
    ProposalID        string          `json:"proposal_id,omitempty"`
    SessionID         string          `json:"session_id,omitempty"`
    Arguments         map[string]any  `json:"arguments"`
    ClarifyingPrompt  string          `json:"clarifying_prompt,omitempty"`
}
```

Implementation strategy:

- Use deterministic rules first for common button actions and obvious phrases.
- Use BAML for ambiguous natural language classification.
- Never execute a low-confidence mutation automatically.
- Store the command plan in logs/audit for debugging.

### 8.10 Add Current Home Aggregation

The chat app should not need to call many endpoints to render the first screen.

Add:

```http
GET /api/v1/me/overdo/home
```

Response:

```json
{
  "active_goal_count": 3,
  "recommended_goal_id": "goal_123",
  "goals": [],
  "current_actions": [],
  "due_reviews": [],
  "upcoming_calendar_entries": [],
  "alerts": [
    {
      "type": "momentum_fading",
      "goal_id": "goal_123",
      "message": "No work session in 8 days."
    }
  ]
}
```

This endpoint should be read-only and optimized for the frontend.

## 9. API Design For Chat Integration

### 9.1 Transport Recommendation

Short term:

- Keep HTTP JSON because the current service already uses it.
- Make the contracts explicit and versioned.
- Add OpenAPI documentation or generated TypeScript types.

Medium term:

- Move to Connect RPC if the broader platform expects it.
- Generate clients for web/mobile.
- Keep OAuth callbacks as plain HTTP.

Do not support both ad hoc HTTP and Connect indefinitely unless there is a clear compatibility need.

### 9.2 Standard Response Envelope

Use a stable response shape for chat-facing operations:

```json
{
  "result": {},
  "events": [],
  "ui": {
    "messages": [],
    "blocks": [],
    "next_actions": []
  },
  "request_id": "req_123"
}
```

For simple CRUD endpoints, plain JSON is acceptable. For chat endpoints, include `ui.blocks` so the frontend can render cards without reconstructing domain state.

### 9.3 Error Shape

```json
{
  "error": {
    "code": "goal_not_found",
    "message": "Goal not found",
    "retryable": false,
    "details": {}
  },
  "request_id": "req_123"
}
```

Required error codes:

- `unauthenticated`
- `forbidden`
- `goal_not_found`
- `proposal_not_found`
- `invalid_state`
- `validation_failed`
- `idempotency_conflict`
- `rate_limited`
- `llm_unavailable`
- `calendar_not_connected`
- `calendar_unavailable`
- `internal_error`

### 9.4 Core Chat Endpoint

```http
POST /api/v1/chat/messages
Authorization: Bearer <token>
Idempotency-Key: <uuid>
Content-Type: application/json
```

Request:

```json
{
  "thread_id": "overdo:user:u123:goal:g123",
  "goal_id": "g123",
  "message": "I finished this in 40 minutes",
  "client_context": {
    "active_goal_id": "g123",
    "active_proposal_id": "p123",
    "active_session_id": "s123",
    "timezone": "Africa/Kampala"
  }
}
```

Response:

```json
{
  "result": {
    "command": {
      "type": "complete_session",
      "confidence": 0.94,
      "executed": true
    }
  },
  "events": [
    {
      "id": "evt_123",
      "type": "session.completed",
      "goal_id": "g123"
    }
  ],
  "ui": {
    "messages": [
      {
        "role": "assistant",
        "text": "Logged 40 minutes."
      }
    ],
    "blocks": [
      {
        "type": "goal_progress_delta",
        "goal_id": "g123"
      }
    ],
    "next_actions": [
      {
        "type": "propose_next_action",
        "label": "Get the next step"
      }
    ]
  },
  "request_id": "req_123"
}
```

### 9.5 Goal APIs

Required endpoints:

```http
POST /api/v1/goals
GET  /api/v1/goals
GET  /api/v1/goals/{goal_id}
PUT  /api/v1/goals/{goal_id}
POST /api/v1/goals/{goal_id}/pause
POST /api/v1/goals/{goal_id}/resume
POST /api/v1/goals/{goal_id}/complete
POST /api/v1/goals/{goal_id}/abandon
GET  /api/v1/goals/{goal_id}/dashboard
GET  /api/v1/goals/{goal_id}/timeline
```

Add `timeline` for chat rendering:

```json
{
  "goal": {},
  "items": [
    {
      "type": "event",
      "event": {
        "id": "evt_123",
        "type": "task.proposed",
        "created_at": "2026-07-17T09:00:00Z"
      },
      "render_hint": "proposal_card"
    }
  ]
}
```

### 9.6 Proposal APIs

```http
POST /api/v1/goals/{goal_id}/proposals
GET  /api/v1/goals/{goal_id}/proposals/current
POST /api/v1/goals/{goal_id}/proposals/{proposal_id}/accept
POST /api/v1/goals/{goal_id}/proposals/{proposal_id}/edit
POST /api/v1/goals/{goal_id}/proposals/{proposal_id}/reject
POST /api/v1/goals/{goal_id}/proposals/{proposal_id}/skip
POST /api/v1/goals/{goal_id}/proposals/{proposal_id}/schedule
```

Proposal creation request:

```json
{
  "message": "I only have 20 minutes today",
  "preferred_duration_minutes": 20
}
```

Proposal response:

```json
{
  "proposal": {
    "id": "p123",
    "goal_id": "g123",
    "description": "Draft a 5 bullet outline for the first article",
    "estimated_minutes": 20,
    "rationale": "A small outline creates a concrete next writing target.",
    "status": "proposed"
  },
  "ui": {
    "blocks": [
      {
        "type": "proposal_card",
        "proposal_id": "p123"
      }
    ]
  }
}
```

### 9.7 Session APIs

```http
POST /api/v1/goals/{goal_id}/sessions/start
GET  /api/v1/sessions/current
POST /api/v1/goals/{goal_id}/sessions/{session_id}/complete
POST /api/v1/goals/{goal_id}/sessions/{session_id}/cancel
POST /api/v1/goals/{goal_id}/blocked
```

Start request:

```json
{
  "proposal_id": "p123"
}
```

Complete request:

```json
{
  "duration_minutes": 35,
  "notes": "Finished the outline.",
  "task_completed": true
}
```

### 9.8 Review APIs

```http
GET  /api/v1/goals/{goal_id}/reviews/status
POST /api/v1/goals/{goal_id}/reviews/start
POST /api/v1/goals/{goal_id}/reviews/submit
GET  /api/v1/goals/{goal_id}/reviews/latest
```

Review status response:

```json
{
  "due": true,
  "reason": "after_n_sessions",
  "sessions_since_last_review": 5,
  "last_review_at": "2026-07-01T12:00:00Z"
}
```

### 9.9 Calendar APIs

Existing:

```http
POST /api/v1/calendar/connect
GET  /api/v1/calendar/upcoming
GET  /auth/google/callback
GET  /auth/microsoft/callback
```

Add:

```http
GET  /api/v1/calendar/status
GET  /api/v1/calendar/calendars
POST /api/v1/calendar/disconnect
POST /api/v1/goals/{goal_id}/proposals/{proposal_id}/schedule
POST /api/v1/calendar/entries/{entry_id}/cancel
```

Calendar status:

```json
{
  "connected": true,
  "provider": "google",
  "calendar_id": "primary",
  "last_sync_at": "2026-07-17T08:00:00Z"
}
```

## 10. Event Model Changes

### 10.1 Existing Event Types To Keep

- `goal.created`
- `goal.updated`
- `goal.paused`
- `goal.resumed`
- `goal.completed`
- `goal.abandoned`
- `task.proposed`
- `task.accepted`
- `task.rejected`
- `task.completed`
- `task.skipped`
- `session.started`
- `session.completed`
- `session.cancelled`
- `blocked.reported`
- `blocked.resolved`
- `calendar.event_created`
- `calendar.event_updated`
- `calendar.event_deleted`
- `calendar.sync_failed`
- `review.started`
- `review.completed`
- `review.improvement_proposed`

### 10.2 Add Event Metadata

Every event should include metadata:

```json
{
  "request_id": "req_123",
  "idempotency_key": "uuid",
  "source": "chat_app",
  "actor_user_id": "u123",
  "schema_version": 1,
  "trace_id": "trace"
}
```

Add columns or include metadata in payload:

```sql
ALTER TABLE events
ADD COLUMN metadata JSONB NOT NULL DEFAULT '{}',
ADD COLUMN schema_version INTEGER NOT NULL DEFAULT 1;
```

### 10.3 Add Proposal-Specific Events

Current task events are enough for a simple loop, but the chat UI benefits from more explicit event semantics.

Add:

- `task.edited`
- `task.scheduled`
- `task.started`
- `task.cancelled`

Payload examples:

```json
{
  "proposal_id": "p123",
  "description": "Draft a 5 bullet outline",
  "estimated_minutes": 20,
  "rationale": "Fits today's available time."
}
```

```json
{
  "proposal_id": "p123",
  "calendar_entry_id": "cal_123",
  "starts_at": "2026-07-18T09:00:00Z",
  "ends_at": "2026-07-18T09:30:00Z"
}
```

### 10.4 Add Chat Events Only When They Matter

Avoid storing every chat message as a domain event. Add domain events only when a message changes state or represents meaningful reflection.

Useful chat-derived events:

- `coach.message_received`
- `coach.clarification_requested`
- `coach.command_interpreted`

These should be optional and may be stored in conversation tables instead of the domain event stream.

## 11. Projection Design

### 11.1 Extend Goal Dashboard Projection

Current dashboard returns goal, progress, effort, signals, and recent events.

Add:

- Current proposal.
- Active session.
- Next scheduled calendar entry.
- Review status.
- Last review.
- Next recommended command.

Target response:

```json
{
  "goal": {},
  "progress": {},
  "effort": {},
  "signals": {},
  "current_proposal": {},
  "active_session": {},
  "next_scheduled": {},
  "review_status": {},
  "last_review": {},
  "recent_events": [],
  "recommended_action": {
    "type": "start_session",
    "label": "Start now"
  }
}
```

### 11.2 Projection Rebuild

Add an admin/internal command:

```text
overdo rebuild-projections --user-id <id>
overdo rebuild-projections --goal-id <id>
overdo rebuild-projections --all
```

Rebuild process:

1. Load events ordered by `goal_id`, `seq`.
2. Recompute progress projection.
3. Recompute effort projection.
4. Recompute task proposal projection.
5. Recompute review checkpoint projection.
6. Write results transactionally per goal.

Use this for:

- Schema changes.
- Projection bugs.
- Backfills.
- Disaster recovery.

## 12. Data Ownership And Consistency

| State | Owner | Storage | Consistency | Recovery |
|---|---|---|---|---|
| Goals | Overdo | Postgres `goals` and `events` | Strong for command response | Rebuild from events where possible |
| Domain events | Overdo | Postgres `events` | Strong append | Database backup |
| Progress/effort projections | Overdo | Postgres projection tables | Eventual if async | Rebuild from events |
| Current proposal | Overdo | `task_proposals` projection | Eventual if async, read-your-writes on command response | Rebuild from events |
| Work sessions | Overdo | `work_sessions` | Strong for active session | Reconcile from session events |
| Calendar entries | Overdo plus external provider | Postgres references plus provider state | Eventually consistent | Reconcile with provider |
| OAuth tokens | Overdo | Encrypted Postgres | Strong | User reconnect if unrecoverable |
| Chat messages | Chat app preferred | Chat datastore | Display consistency | Rehydrate important state from Overdo |
| Rate limits | Overdo/API gateway | Valkey | Approximate | Expire counters |
| LLM usage | Overdo | `llm_usage_records` | Strong after call | Audit logs and provider billing |
| Outbox jobs | Overdo | Postgres or NATS durable stream | At-least-once | Retry with idempotent handlers |

## 13. Reliability And Failure Handling

### 13.1 Atomicity Boundaries

Keep these operations atomic:

- Create goal and append `goal.created`.
- Generate proposal projection and append `task.proposed` after LLM output is accepted.
- Accept proposal and update proposal status.
- Complete session and append `session.completed`.
- Submit review and append `review.completed`.

Keep external side effects outside core transactions:

- Calendar create/update/delete.
- Notifications.
- Email.
- External analytics.

### 13.2 Idempotent External Jobs

Calendar scheduling job idempotency key:

```text
calendar.schedule:{user_id}:{proposal_id}
```

Before creating an external event:

1. Check whether a `calendar_entries` row already exists for the proposal/task event.
2. If yes, return existing entry.
3. If no, call provider.
4. Store provider event id.

If the provider call succeeds but the DB write fails, retry may create duplicate external events. Mitigate by:

- Supplying provider-specific request IDs where available.
- Searching for an existing provider event with Overdo metadata before creating.
- Storing a pending row before external call with a unique proposal id.

### 13.3 Retry Policy

Recommended retry policy:

- Database transient error: retry 2 times with short jitter if transaction-safe.
- LLM rate limit: retry according to BAML policy, then return `llm_unavailable`.
- Calendar 429/5xx: retry via outbox with exponential backoff.
- Calendar 4xx auth error: mark calendar connection degraded and ask user to reconnect.
- NATS publish failure: event is already in Postgres, so projection recovery must be possible through replay.

### 13.4 Backpressure

Add limits:

- Per-user LLM proposal requests: 10 per hour initially.
- Per-user review requests: 10 per day.
- Per-user calendar scheduling jobs: 20 per day.
- Global LLM concurrency per instance: configurable, default 8.
- Global calendar job concurrency per instance: configurable, default 16.

When overloaded:

- Return `429` for interactive requests.
- Queue background jobs up to configured depth.
- Mark non-critical jobs delayed rather than failing user commands.

## 14. Concurrency And Sequencing

### 14.1 Fix Event Sequence Race

Current `NextSeq` uses `MAX(seq)+1`, which can race for concurrent appends to the same goal.

Recommended options:

Option A, goal row lock:

- Start transaction.
- Lock goal row with `SELECT ... FOR UPDATE`.
- Compute next seq.
- Insert event.
- Update projections/convenience state.
- Commit.

Option B, per-goal sequence table:

```sql
CREATE TABLE goal_event_sequences (
    goal_id VARCHAR(50) PRIMARY KEY,
    next_seq BIGINT NOT NULL
);
```

Use atomic update:

```sql
UPDATE goal_event_sequences
SET next_seq = next_seq + 1
WHERE goal_id = $1
RETURNING next_seq - 1;
```

Option A is simpler and sufficient for this product.

### 14.2 Active Session Concurrency

Rules:

- One active session per user.
- A proposal can have at most one active session.
- Completing a session must reject stale duplicate completion requests.
- If a user starts a session in two browser tabs, one succeeds and one receives `409 invalid_state`.

### 14.3 Current Proposal Concurrency

Rules:

- One open proposal per goal.
- Creating a new proposal while one is open should either:
  - return the existing proposal, or
  - require `replace_current=true`.
- Accepting a rejected/completed proposal should return `409 invalid_state`.

## 15. Security Model

### 15.1 Authentication

Use OIDC through Frame for Overdo APIs.

Required:

- Reject unauthenticated requests by default.
- Extract user subject from validated JWT.
- Include tenant/partition information when available.
- Do not allow empty `userID` to create or read user data.

### 15.2 Authorization

Enforce in business service methods, not only handlers.

Rules:

- A user can only access their own goals.
- A user can only access their own events, projections, proposals, sessions, calendar entries, reviews, and preferences.
- Internal workers may use service identity but must include the target user id in job payloads and validate the resource relationship.
- No admin endpoints until explicitly designed.

### 15.3 Chat App To Overdo Auth

For `stawilabs/chat`, the primary path is service-mediated:

- The Flutter app authenticates to Chat.
- Chat persists a `RoomEvent` with the authenticated sender subscription.
- The Overdo bridge consumes the durable Chat event.
- The bridge maps Chat `profile_id` to Overdo `user_id`.
- Overdo business services still enforce user ownership on every goal/proposal/session/review mutation.
- The bridge calls Chat back with a scoped Overdo service account to send bot messages/forms.

Direct user-token forwarding to Overdo is only needed for non-chat Overdo screens, such as a future dedicated dashboard tab.

### 15.4 CSRF And Browser Safety

If browser calls Overdo with bearer tokens in headers:

- CORS allow only known chat app origins.
- Do not use wildcard origins with credentials.
- Store tokens according to chat app security policy.

If browser calls Overdo with cookies:

- Use SameSite=Lax or Strict where possible.
- Add CSRF token for all mutations.
- Validate Origin and Referer for mutation requests.

### 15.5 Secret Handling

Required:

- Remove zero-key fallback for token encryption in production.
- Fail startup in production when `TOKEN_ENCRYPTION_KEY` is invalid.
- Support key rotation for OAuth token encryption.
- Never log OAuth tokens, authorization codes, refresh tokens, or full provider error bodies if they may contain sensitive data.
- Store calendar secrets in Vault/ExternalSecrets only.

### 15.6 LLM Data Controls

LLM calls should not include:

- User identity.
- OAuth tokens.
- Calendar event details beyond necessary availability metadata.
- Unrelated chat history.

LLM calls may include:

- Goal title and description.
- Projection counters.
- Recent domain events for that goal.
- User's current message.
- Review answers.

Add configurable redaction if users may store sensitive goal content.

## 16. Observability

### 16.1 Required Traces

Add OpenTelemetry spans for:

- Incoming HTTP request.
- Auth extraction.
- Business command execution.
- Event append.
- Event publish.
- Projection handler execution.
- LLM call.
- Calendar provider call.
- Outbox job execution.
- Chat command interpretation.

Example span names:

- `overdo.http.create_goal`
- `overdo.chat.interpret_message`
- `overdo.goal.propose_next_action`
- `overdo.event.append`
- `overdo.projection.update`
- `overdo.llm.propose_next_action`
- `overdo.calendar.schedule_work_session`

Span attributes:

- `overdo.user_id_hash`
- `overdo.goal_id`
- `overdo.event_type`
- `overdo.proposal_id`
- `overdo.session_id`
- `overdo.calendar_provider`
- `overdo.llm.function`
- `overdo.command_type`

Do not include raw user text as span attributes.

### 16.2 Metrics

Counters:

- `overdo_http_requests_total`
- `overdo_commands_total`
- `overdo_events_appended_total`
- `overdo_projection_updates_total`
- `overdo_llm_calls_total`
- `overdo_calendar_calls_total`
- `overdo_outbox_jobs_total`

Histograms:

- `overdo_http_request_duration_seconds`
- `overdo_command_duration_seconds`
- `overdo_llm_duration_seconds`
- `overdo_calendar_call_duration_seconds`
- `overdo_projection_lag_seconds`

Gauges:

- `overdo_outbox_pending_jobs`
- `overdo_active_sessions`
- `overdo_calendar_connections_degraded`

### 16.3 Logs

Use structured logs. Include:

- `request_id`
- `trace_id`
- `user_id_hash`
- `goal_id`
- `operation`
- `event_type`
- `error_code`

Do not log:

- Raw OAuth tokens.
- Authorization headers.
- Full prompt text by default.
- Full user-authored content unless explicitly enabled in a secure audit environment.

### 16.4 SLOs

Initial SLOs:

- Home endpoint p95 under 300ms excluding cold DB.
- Dashboard endpoint p95 under 400ms.
- Command mutation p95 under 500ms excluding LLM/calendar calls.
- Proposal generation p95 under 8s.
- Calendar scheduling background job success within 2 minutes for 95 percent of accepted schedule jobs.
- Event projection lag under 5s for 99 percent of events.

## 17. LLM And Prompt Lifecycle

### 17.1 Prompt Ownership

Prompts should live in `baml_src`. BAML remains the source of truth for:

- Prompt templates.
- Output schemas.
- LLM client configuration.
- Prompt tests.

Generated Go code in `baml_client` should not be edited manually.

### 17.2 Add BAML Functions

Add functions:

- `InterpretChatCommand`
- `SummarizeGoalTimeline`
- `GenerateReviewPrompt`
- `RewriteProposal`
- `ClassifyBlocker`

`InterpretChatCommand` output should be structured and conservative:

```baml
class ChatCommandPlan {
  command string
  confidence float
  requires_confirm bool
  requires_selection bool
  goal_id string?
  proposal_id string?
  session_id string?
  clarification string?
}
```

### 17.3 Output Validation

Before using LLM output:

- Validate enum fields.
- Clamp durations.
- Reject empty action descriptions.
- Reject multi-action proposals if output includes multiple tasks.
- Require confirmation for destructive commands.
- Validate referenced goal/proposal/session belongs to user.

### 17.4 LLM Audit

Add table:

```sql
CREATE TABLE llm_usage_records (
    id              VARCHAR(50) PRIMARY KEY,
    tenant_id       VARCHAR(50) NOT NULL,
    user_id         VARCHAR(50) NOT NULL,
    goal_id         VARCHAR(50),
    function_name   VARCHAR(100) NOT NULL,
    model           VARCHAR(100) NOT NULL,
    prompt_version  VARCHAR(100) NOT NULL,
    input_hash      VARCHAR(128) NOT NULL,
    output_hash     VARCHAR(128) NOT NULL,
    input_tokens    INTEGER NOT NULL DEFAULT 0,
    output_tokens   INTEGER NOT NULL DEFAULT 0,
    cost_micros     BIGINT NOT NULL DEFAULT 0,
    duration_ms     INTEGER NOT NULL DEFAULT 0,
    status          VARCHAR(50) NOT NULL,
    error_code      VARCHAR(100) NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
```

Store hashes by default. Store full prompt/output only in a controlled debug mode with retention limits.

## 18. Notifications And Reminders

The chat app should become the reminder surface, but Overdo should own reminder decisions.

Add notification preferences:

```sql
CREATE TABLE notification_preferences (
    id                     VARCHAR(50) PRIMARY KEY,
    tenant_id              VARCHAR(50) NOT NULL,
    user_id                VARCHAR(50) NOT NULL,
    chat_reminders_enabled BOOLEAN NOT NULL DEFAULT true,
    email_enabled          BOOLEAN NOT NULL DEFAULT false,
    quiet_hours_start      TIME,
    quiet_hours_end        TIME,
    timezone               VARCHAR(100) NOT NULL DEFAULT 'UTC',
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(user_id)
);
```

Reminder triggers:

- Scheduled session starts soon.
- No work session after N days.
- Review due.
- Accepted task not scheduled.
- Active session abandoned.

Delivery methods:

- Chat in-app notification.
- Push notification if chat app supports it.
- Email only if explicitly enabled.

## 19. Frontend State Management

### 19.1 Client State

The chat frontend may keep:

- Currently selected thread.
- Draft message.
- Optimistic button loading states.
- Expanded/collapsed cards.
- Local timer display.
- Cached last dashboard response.

It must not be the source of truth for:

- Goal status.
- Proposal status.
- Session status.
- Calendar schedule.
- Review due state.

### 19.2 Optimistic UI

Safe optimistic updates:

- Button loading state.
- Appending user's chat message.
- Showing "logging session..." pending card.

Avoid optimistic domain state changes for:

- Goal completion.
- Proposal acceptance.
- Calendar scheduling.
- Review submission.

Instead render pending state until backend confirms.

### 19.3 Realtime Updates

Best option for this repo:

- Use Chat's existing `GatewayService.Stream` for realtime delivery.
- Overdo sends bot responses and forms through `ChatService.SendEvent`.
- Chat's existing outbox, gateway, and replay mechanisms deliver Overdo events to devices.

Simple launch option:

- The Overdo bridge can poll Chat history for Overdo rooms.
- Flutter still receives bot responses through the normal Chat stream.

Do not add a separate Overdo WebSocket/SSE channel for chat interactions.

## 20. Integration With An Existing Chat Application

### 20.1 If The Chat App Already Has Tool Calling

Register Overdo as a tool namespace.

Tools:

- `overdo.create_goal`
- `overdo.list_goals`
- `overdo.get_dashboard`
- `overdo.propose_next_action`
- `overdo.accept_proposal`
- `overdo.reject_proposal`
- `overdo.schedule_proposal`
- `overdo.start_session`
- `overdo.complete_session`
- `overdo.report_blocked`
- `overdo.start_review`
- `overdo.submit_review`
- `overdo.get_calendar_status`

Tool calls should map one-to-one to Overdo APIs.

The chat assistant should not invent state. It should call `overdo.get_dashboard` before making claims about goal progress.

### 20.2 If The Chat App Is Just A UI Shell

Add Overdo-specific frontend modules:

- `OverdoHomePanel`
- `GoalThread`
- `GoalCard`
- `ProposalCard`
- `SessionCard`
- `ReviewCard`
- `CalendarConnectionCard`
- `OverdoApiClient`
- `OverdoEventRenderer`

Use typed API responses to render cards. Do not parse assistant text to infer actions.

### 20.3 Recommended Chat Flow

New user:

1. User opens chat.
2. Chat asks what goal they want help executing.
3. User describes goal.
4. Overdo creates goal.
5. Overdo proposes first action.
6. Chat renders proposal card.
7. User accepts or edits.
8. Chat offers start now or schedule.

Returning user:

1. Chat opens with Overdo home aggregation.
2. If a session is scheduled soon, show that first.
3. Else if a proposal is accepted, offer start/schedule.
4. Else if a review is due, show review card.
5. Else propose next action for highest-priority active goal.

Blocked user:

1. User says they are stuck.
2. Overdo records blocker.
3. If blockers or high effort with low progress indicate stuckness, suggest review or smaller next action.
4. Chat shows blocker recorded plus next action.

## 21. Deployment And Configuration

### 21.1 Required Environment Variables

Existing:

- `DATABASE_URL` or Frame equivalent.
- `REPLICA_DATABASE_URL`
- `EVENTS_QUEUE_URL`
- `EVENTS_QUEUE_NAME`
- `ANTHROPIC_API_KEY`
- `TOKEN_ENCRYPTION_KEY`
- `GOOGLE_CLIENT_ID`
- `GOOGLE_CLIENT_SECRET`
- `GOOGLE_REDIRECT_URI`
- `MICROSOFT_CLIENT_ID`
- `MICROSOFT_CLIENT_SECRET`
- `MICROSOFT_REDIRECT_URI`
- `OIDC_ISSUER_URL`
- `OIDC_CLIENT_ID`
- `OIDC_CLIENT_SECRET`

Add:

- `OVERDO_PUBLIC_BASE_URL`
- `CHAT_APP_BASE_URL`
- `CHAT_WEBHOOK_SECRET` if sending notifications to chat backend.
- `LLM_MAX_CONCURRENCY`
- `LLM_DAILY_COST_LIMIT_MICROS`
- `CALENDAR_JOB_CONCURRENCY`
- `OUTBOX_WORKER_ENABLED`
- `REQUIRE_VALID_ENCRYPTION_KEY`
- `RATE_LIMIT_ENABLED`

### 21.2 Runtime Modes

Use one binary with modes:

```text
overdo serve
overdo migrate
overdo worker
overdo rebuild-projections
```

For small launch, `serve` may also run workers. For production, split web and worker deployments:

- `overdo-web`: HTTP API.
- `overdo-worker`: projection/outbox/review/notification jobs.

## 22. Testing Strategy

There are currently no Go tests. The first useful test suite should cover behavior, not implementation details.

### 22.1 Required Unit Tests

Business logic:

- `computeSignals`.
- Proposal duration clamping.
- Preferences update behavior.
- Command interpretation deterministic rules.
- Review due calculation.

### 22.2 Required Integration Tests

Use Postgres testcontainers or the platform's preferred integration test setup.

Test:

- Create goal persists goal and appends `goal.created`.
- Propose action appends `task.proposed` and creates current proposal.
- Accept proposal updates proposal and appends `task.accepted`.
- Complete session updates effort projection.
- Completing task updates progress projection.
- Ownership checks prevent cross-user access.
- Idempotency returns same response for duplicate key.
- Concurrent event appends preserve sequence.

### 22.3 External Adapter Tests

Use HTTP test servers for:

- Google token exchange.
- Google freebusy failure.
- Google create event.
- Microsoft token refresh.
- Microsoft schedule failure.

Do not call real Google/Microsoft APIs in normal tests.

### 22.4 Chat API Tests

Test:

- Natural language "I finished in 30 minutes" completes active session.
- Ambiguous "done" asks clarification when no active proposal exists.
- "Delete this goal" requires confirmation.
- Cross-goal command ambiguity returns selection UI.
- Low-confidence command does not mutate state.

### 22.5 BAML Prompt Tests

Add BAML tests for:

- Propose next action for new goal.
- Propose smaller task when stuck.
- Generate encouragement from real effort data.
- Interpret command with high confidence.
- Interpret ambiguous command with clarification.

## 23. Implementation Roadmap

### Phase 0: Stabilize Existing Backend

Goal:

- Make current service safe enough to expose to a chat frontend.

Tasks:

- Enforce auth required for all `/api/v1` endpoints.
- Add user ownership checks in business services.
- Remove production zero-key encryption fallback.
- Fix event dispatcher registration if per-event emission is not routed correctly.
- Add request IDs and structured errors.
- Add basic tests for goal lifecycle and ownership.

Exit criteria:

- Authenticated user cannot read or mutate another user's goal.
- `go test ./...` includes meaningful tests.
- Current goal loop works through HTTP API.

### Phase 1: Make The Product Loop Frontend-Friendly

Goal:

- Give chat UI durable entities to render.

Tasks:

- Add `task_proposals`.
- Add `work_sessions`.
- Add idempotency.
- Add current dashboard fields.
- Add proposal APIs.
- Add session start/current/complete APIs.
- Add timeline endpoint.

Exit criteria:

- Chat UI can render current proposal and active session after refresh.
- Duplicate button clicks do not duplicate events.
- One open proposal per goal is enforced.

### Phase 2: Chat Integration

Goal:

- Let the chat app become the primary frontend.

Tasks:

- Add `POST /api/v1/chat/messages`.
- Add chat command interpreter.
- Add UI block response format.
- Add home aggregation endpoint.
- Add typed frontend client.
- Add goal thread rendering from timeline.

Exit criteria:

- User can create a goal, get a proposal, accept it, start a session, complete it, and get the next proposal from chat.

### Phase 3: Calendar Completion

Goal:

- Make accepted work schedulable.

Tasks:

- Add calendar status/list calendars/disconnect.
- Add schedule proposal endpoint.
- Add outbox jobs.
- Wire accept proposal to optional scheduling.
- Add calendar failure UI states.

Exit criteria:

- User can connect Google/Microsoft Calendar.
- User can schedule an accepted action.
- Calendar failures do not break core goal workflow.

### Phase 4: Review And Momentum System

Goal:

- Make the system useful beyond simple task suggestion.

Tasks:

- Add review checkpoints.
- Add review scheduler.
- Add stuck/momentum alerts.
- Add review cards in chat.
- Add improvement-to-proposal flow.

Exit criteria:

- Reviews are automatically surfaced when due.
- Review submission generates a process change and next action.

### Phase 5: Notifications And Operations

Goal:

- Make the product reliable in daily use.

Tasks:

- Add notification preferences.
- Integrate chat notifications.
- Add projection rebuild command.
- Add LLM usage records and cost limits.
- Add OpenTelemetry metrics and dashboards.
- Add operational runbooks.

Exit criteria:

- User gets useful reminders.
- Operators can debug LLM/calendar/projection failures.
- Projections can be rebuilt safely.

## 24. Product Details That Matter

### 24.1 Onboarding

Ask for one goal only. Do not ask users to configure everything first.

Minimum onboarding:

1. Goal title/description.
2. Preferred working time.
3. Calendar connection optional.
4. First next action.

Preferences can be inferred and adjusted later.

### 24.2 Goal Quality

Add a lightweight goal refinement step:

- If goal is vague, ask one clarifying question.
- If goal is too large, keep it as a goal but propose a very small first action.
- If goal is actually a recurring habit, frame it as an outcome with repeated sessions.

### 24.3 Action Quality

A good Overdo action must:

- Start with a verb.
- Be completable in 15-120 minutes.
- Produce a visible artifact or decision.
- Be tied to one goal.
- Be small enough to start today.

Reject or rewrite LLM proposals that fail this.

### 24.4 Reviews

Reviews should not ask too many questions. Keep the current three-question model plus confidence. The value is in connecting effort data to process change.

### 24.5 Calendar UX

Do not auto-schedule by default. Offer:

- "Start now"
- "Schedule"
- "I'll do it later"

After the user repeatedly schedules actions, offer auto-scheduling.

## 25. Simplicity And Trade-Off Review

Keep:

- Modular monolith.
- Postgres as source of truth.
- BAML for prompt ownership.
- Calendar as external projection.
- One-action-at-a-time product loop.
- Chat as primary UI with structured cards.

Add only where necessary:

- `task_proposals` because chat needs stable current action state.
- `work_sessions` because chat needs timer/resume/active session behavior.
- Idempotency because chat UIs cause repeated submissions.
- Outbox because calendar/notification side effects are unreliable.
- Review checkpoints because useful coaching requires timely reflection.

Do not add yet:

- Full project management hierarchy.
- Dependencies between tasks.
- Team collaboration.
- Social features.
- General chatbot memory.
- Embeddings/RAG.
- Complex analytics dashboards.

## 26. Robustness Gate

### Risk 1: Cross-User Data Leak

Most likely cause:

- Fetching resources by `goal_id` without scoping by `user_id`.

Mitigation:

- Add `GetByIDForUser`.
- Enforce ownership in business layer.
- Add integration tests for every endpoint.
- Return `404` for resources not owned by user.

### Risk 2: Duplicate Or Corrupt Events From Chat Retries

Most likely cause:

- User double-clicks a button.
- Chat app retries after timeout.
- Concurrent tabs issue overlapping commands.

Mitigation:

- Require idempotency keys.
- Lock goal row during event append.
- Enforce one open proposal per goal and one active session per user.
- Return cached idempotent responses.

### Risk 3: External Dependencies Break The Core Loop

Most likely cause:

- LLM rate limits.
- Calendar token expiry.
- Calendar provider outage.
- NATS publish failure.

Mitigation:

- Keep manual work sessions available without calendar.
- Use outbox for calendar and notifications.
- Surface degraded calendar state in UI.
- Make projections rebuildable from Postgres events.
- Track LLM usage and return graceful errors.

## 27. Definition Of "Most Useful"

Overdo is most useful when a user can open the chat app and immediately know:

1. Which goal deserves attention.
2. What the next concrete action is.
3. How long it should take.
4. Whether it is scheduled.
5. How to start or complete it.
6. Whether their effort is turning into progress.
7. What to change when it is not.

Everything added to the system should serve that loop. Anything that turns Overdo into a generic task manager, generic chatbot, or analytics product should be deferred until the loop is consistently valuable.

## 28. Concrete Integration With `/home/j/code/stawilabs/chat`

This section supersedes the generic chat integration notes above wherever they differ.

### 28.1 Existing Chat Capabilities To Reuse

The chat application already provides most of the frontend and delivery infrastructure Overdo needs.

Reuse these backend capabilities:

- `ChatService.CreateRoom` for creating an Overdo bot room or per-goal room.
- `ChatService.SendEvent` for user messages, bot replies, forms, and form submission results.
- `ChatService.GetHistory` for rendering Overdo thread history.
- `GatewayService.Stream` for device realtime delivery.
- Room subscriptions for membership and notification routing.
- Room metadata for marking rooms as Overdo-owned.
- Existing room-event outbox for durable delivery.
- Existing replay support for reconnecting devices.
- Existing authorization middleware for room access.
- Existing `PayloadConverter` and payload validation.

Reuse these Flutter capabilities:

- Existing room list and room screen.
- Existing message bubble renderer.
- Existing `FormMessageCard`.
- Existing form draft persistence.
- Existing form validation and review UI.
- Existing stream/replay/offline sync infrastructure.

Add only the minimum Overdo-specific UI:

- Overdo bot room badges.
- Overdo-specific form schemas and labels.
- Optional Overdo action-card renderer later if form UI is too generic.
- Optional Overdo home/dashboard tab later.

### 28.2 Recommended Chat Room Model

Use `ROOM_TYPE_BOT` rooms for Overdo.

There are two viable room patterns.

#### Option A: One Overdo Room Per User

Room:

```text
overdo:user:{profile_id}
```

Metadata:

```json
{
  "integration": "overdo",
  "overdo_room_type": "home",
  "overdo_version": "v1",
  "owner_profile_id": "profile_123"
}
```

Pros:

- Simple onboarding.
- One place for all Overdo interactions.
- Best initial launch path.
- Lower chat room clutter.

Cons:

- Multiple goals share one message timeline.
- User may need goal selection when commands are ambiguous.

Use this for v1.

#### Option B: One Overdo Room Per Goal

Room:

```text
overdo:goal:{goal_id}
```

Metadata:

```json
{
  "integration": "overdo",
  "overdo_room_type": "goal",
  "overdo_version": "v1",
  "owner_profile_id": "profile_123",
  "goal_id": "goal_123"
}
```

Pros:

- Clean goal-specific history.
- Fewer ambiguous commands.
- Easier to reconstruct timeline.

Cons:

- More rooms.
- Harder cross-goal triage.

Use this after the one-room v1 proves useful, or for power users.

### 28.3 Recommended Initial Room Strategy

Start with one Overdo bot room per user.

Then add goal-specific deep links inside that room:

- `goal_id` in message/form metadata.
- `proposal_id` in form metadata.
- `session_id` in form metadata.
- `review_checkpoint_id` in form metadata.

This preserves a simple chat UX while keeping Overdo actions unambiguous.

### 28.4 Overdo Bot Identity

Create a service/bot subscription for Overdo in each Overdo room.

Bot identity:

```text
profile_id: svc_overdo
contact_id: svc_overdo
role: ROLE_SERVICE
```

The bot subscription should be allowed to:

- Send text messages.
- Send form requests.
- Send form submission result messages.
- Read room messages only for rooms marked `integration = overdo`.

The bot must not be able to read arbitrary user rooms.

### 28.5 Chat To Overdo Event Flow

Use this flow for user messages:

```text
Flutter user sends message
  -> ChatService.SendEvent
  -> Chat persists RoomEvent and room_outbox row atomically
  -> Chat OutboxRelay emits delivery event
  -> Chat gateway streams message to devices
  -> Overdo bridge sees durable RoomEvent
  -> Bridge validates room metadata says integration=overdo
  -> Bridge loads Overdo user/goal state
  -> Bridge interprets command
  -> Bridge calls Overdo domain service/API
  -> Bridge sends one or more bot RoomEvents through ChatService.SendEvent
```

The bridge should process only persisted Chat events. Do not trigger Overdo from the Flutter client before the Chat event is durably saved, or the conversation transcript and domain state can diverge.

### 28.6 How The Bridge Should Receive Chat Events

There are three implementation options.

#### Option A: Add A Chat Event Consumer In The Chat Default Service

Add a handler in `stawilabs/chat/apps/default/service/events` that receives a durable room event link after outbox persistence, checks whether the room is an Overdo room, and publishes a compact event to an Overdo queue.

Pros:

- Efficient.
- Reuses Chat's existing event pipeline.
- No polling.

Cons:

- Requires changes in the chat backend.
- Couples Chat to a named integration event.

Recommended for production.

#### Option B: Add An Overdo Bridge Worker That Polls Chat History

Worker keeps a cursor per Overdo room and calls `ChatService.GetHistory`.

Pros:

- No Chat backend changes required.
- Easy to prototype.

Cons:

- Polling delay.
- More API load.
- Needs cursor state and careful duplicate handling.

Recommended for first spike only.

#### Option C: Bridge Connects As A Bot Device To `GatewayService.Stream`

The bridge opens a stream as the Overdo bot and receives events in real time.

Pros:

- Uses public Chat realtime API.
- Low latency.

Cons:

- Stream lifecycle and reconnect handling are more complex.
- Service identity must be carefully scoped.
- The bridge still needs durable replay on downtime.

Useful later, but not the first implementation.

### 28.7 Bridge State

Add bridge state in Overdo, not Chat:

```sql
CREATE TABLE chat_room_links (
    id                     VARCHAR(50) PRIMARY KEY,
    tenant_id              VARCHAR(50) NOT NULL,
    user_id                VARCHAR(50) NOT NULL,
    chat_profile_id         VARCHAR(50) NOT NULL,
    chat_room_id            VARCHAR(50) NOT NULL,
    room_type               VARCHAR(50) NOT NULL DEFAULT 'home',
    goal_id                 VARCHAR(50),
    bot_subscription_id     VARCHAR(50) NOT NULL DEFAULT '',
    user_subscription_id    VARCHAR(50) NOT NULL DEFAULT '',
    last_processed_event_id VARCHAR(50) NOT NULL DEFAULT '',
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at              TIMESTAMPTZ,
    version                 BIGINT NOT NULL DEFAULT 1
);

CREATE UNIQUE INDEX idx_chat_room_links_room
    ON chat_room_links(chat_room_id)
    WHERE deleted_at IS NULL;

CREATE UNIQUE INDEX idx_chat_room_links_user_home
    ON chat_room_links(user_id, room_type)
    WHERE room_type = 'home' AND deleted_at IS NULL;
```

If goal rooms are added:

```sql
CREATE UNIQUE INDEX idx_chat_room_links_goal
    ON chat_room_links(goal_id)
    WHERE goal_id IS NOT NULL AND deleted_at IS NULL;
```

### 28.8 Chat Event Deduplication

The bridge must never process a Chat room event twice.

Add:

```sql
CREATE TABLE processed_chat_events (
    id              VARCHAR(50) PRIMARY KEY,
    tenant_id       VARCHAR(50) NOT NULL,
    chat_room_id     VARCHAR(50) NOT NULL,
    chat_event_id    VARCHAR(50) NOT NULL,
    overdo_event_id  VARCHAR(50),
    status          VARCHAR(50) NOT NULL,
    error_code      VARCHAR(100) NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(chat_room_id, chat_event_id)
);
```

Processing rule:

1. Insert `(chat_room_id, chat_event_id, status='processing')`.
2. If duplicate key, stop.
3. Execute Overdo command.
4. Mark `processed`.
5. Store resulting Overdo event id when available.

This is separate from Overdo HTTP idempotency because the bridge is consuming Chat events, not direct HTTP requests.

### 28.9 Chat Payload Mapping

Use existing Chat payloads.

| Overdo UI need | Chat event type | Chat payload type | Notes |
|---|---|---|---|
| User natural language message | `ROOM_EVENT_TYPE_MESSAGE` | `PAYLOAD_TYPE_TEXT` | Existing message composer |
| Bot text response | `ROOM_EVENT_TYPE_MESSAGE` | `PAYLOAD_TYPE_TEXT` | Keep concise |
| Goal intake form | `ROOM_EVENT_TYPE_FORM_REQUEST` | `PAYLOAD_TYPE_FORM_REQUEST` | Optional after simple text onboarding |
| Proposal action card | `ROOM_EVENT_TYPE_FORM_REQUEST` | `PAYLOAD_TYPE_FORM_REQUEST` | Accept/edit/reject/schedule buttons as fields |
| Session completion | `ROOM_EVENT_TYPE_FORM_REQUEST` | `PAYLOAD_TYPE_FORM_REQUEST` | Duration, notes, task completed |
| Blocker report | `ROOM_EVENT_TYPE_FORM_REQUEST` | `PAYLOAD_TYPE_FORM_REQUEST` | Description, category |
| Review | `ROOM_EVENT_TYPE_FORM_REQUEST` | `PAYLOAD_TYPE_FORM_REQUEST` | Three questions plus confidence |
| Submitted form result | `ROOM_EVENT_TYPE_FORM_SUBMISSION_RESULT` | `PAYLOAD_TYPE_FORM_SUBMISSION_RESULT` | Existing form flow |
| Calendar connected notice | `ROOM_EVENT_TYPE_MESSAGE` | `PAYLOAD_TYPE_TEXT` | Link/button can be form if action needed |
| System state change | `ROOM_EVENT_TYPE_SYSTEM` | `PAYLOAD_TYPE_ROOM_CHANGE` or text | Use sparingly |

Do not add a new Chat protobuf payload type for Overdo v1. The existing form payload is flexible enough and already rendered by Flutter.

### 28.10 Overdo Form Schemas

All Overdo form requests should set:

```json
{
  "workflow_metadata": {
    "integration": "overdo",
    "command": "accept_proposal",
    "goal_id": "goal_123",
    "proposal_id": "proposal_123",
    "idempotency_key": "chat:{room_id}:{event_id}:{command}"
  }
}
```

Also set `workflow_context` on `FormRequestContent`:

```json
{
  "overdo": {
    "goal_id": "goal_123",
    "proposal_id": "proposal_123",
    "source": "overdo_bridge",
    "schema": "overdo.proposal.v1"
  }
}
```

#### Proposal Form

Use a form request for the proposal. The form should have one required radio/select field:

Fields:

- `decision`: radio, required, options `accept`, `edit`, `reject`, `schedule`.
- `edited_description`: multiline, visible only when `decision=edit`.
- `duration_minutes`: number, visible for `accept`, `edit`, or `schedule`.
- `reject_reason`: multiline, visible only when `decision=reject`.

Form title:

```text
Next action
```

Form description:

```text
Draft a 5 bullet outline for the first article. Estimated time: 20 minutes.
```

On submission:

- `accept` calls Overdo accept proposal.
- `edit` calls Overdo edit proposal, then accept or re-render depending on UX choice.
- `reject` calls Overdo reject proposal.
- `schedule` calls Overdo accept if needed, then schedule proposal.

#### Session Completion Form

Fields:

- `duration_minutes`: number, required, min 1, max 480.
- `task_completed`: boolean, required.
- `notes`: multiline, optional.

On submission:

- Complete active session if present.
- If no active session exists, create a session with inferred start/end only if the user confirms.

#### Blocker Form

Fields:

- `description`: multiline, required.
- `category`: select, optional, options:
  - `unclear_next_step`
  - `missing_information`
  - `technical_issue`
  - `time`
  - `energy`
  - `motivation`
  - `dependency`
  - `other`

On submission:

- Emit `blocked.reported`.
- Increment effort projection retry count.
- Optionally trigger a smaller next-action proposal.

#### Review Form

Fields:

- `what_went_well`: multiline, required.
- `what_was_hard`: multiline, required.
- `what_to_change`: multiline, required.
- `confidence`: number or select, required, min 1, max 5.

On submission:

- Emit `review.completed`.
- Call BAML `ReviewAndImprove`.
- Emit `review.improvement_proposed`.
- Emit `task.proposed`.
- Send a new proposal form into Chat.

### 28.11 Handling Chat Form Submissions

The Flutter form controller sends a `FORM_SUBMISSION_RESULT` child event. The bridge should process that event, not rely on local Flutter callbacks.

Processing flow:

```text
User submits FormMessageCard
  -> Chat sends RoomEvent(type=FORM_SUBMISSION_RESULT, parent_id=form_event_id)
  -> Chat persists and delivers it
  -> Overdo bridge receives submission event
  -> Bridge loads parent form event if needed
  -> Bridge reads workflow_context/metadata
  -> Bridge executes Overdo command
  -> Bridge sends bot result message/form
```

This keeps command execution server-side and durable.

### 28.12 Room Metadata Contract

Every Overdo room should include metadata:

```json
{
  "integration": "overdo",
  "overdo_version": "v1",
  "overdo_room_type": "home",
  "owner_profile_id": "profile_123",
  "overdo_user_id": "profile_123"
}
```

For goal-specific rooms:

```json
{
  "integration": "overdo",
  "overdo_version": "v1",
  "overdo_room_type": "goal",
  "owner_profile_id": "profile_123",
  "overdo_user_id": "profile_123",
  "goal_id": "goal_123"
}
```

The bridge should ignore rooms without `integration=overdo`.

### 28.13 Chat Room Creation Flow

Add an Overdo onboarding command that can be called after login or from an "Overdo" entry point in the Flutter app.

Flow:

```text
Flutter opens Overdo entry point
  -> Chat app asks backend for existing Overdo room or creates one
  -> ChatService.CreateRoom(type=BOT, metadata.integration=overdo)
  -> Add user subscription as owner/member
  -> Add Overdo bot subscription as service
  -> Overdo stores chat_room_links row
  -> Chat opens room
  -> Overdo bot sends welcome text and first goal prompt
```

Implementation can live in either:

- Overdo service, using Chat service client, preferred if Overdo owns onboarding.
- Chat service, as a specialized room creation helper, preferred if platform wants all room lifecycle in Chat.

Recommended:

- Add Overdo endpoint `POST /api/v1/chat/bootstrap`.
- It calls Chat `CreateRoom` through a generated client.
- It stores `chat_room_links`.
- It sends the initial bot event.

### 28.14 Sending Bot Messages

Overdo should not write directly into Chat database tables. It should call `ChatService.SendEvent`.

Bot text event:

```json
{
  "room_id": "room_123",
  "subscription_id": "svc_overdo_subscription",
  "type": "ROOM_EVENT_TYPE_MESSAGE",
  "payload": {
    "type": "PAYLOAD_TYPE_TEXT",
    "text": {
      "body": "I created your goal. Here is the first small action.",
      "format": "plain"
    }
  }
}
```

Bot form event:

```json
{
  "room_id": "room_123",
  "subscription_id": "svc_overdo_subscription",
  "type": "ROOM_EVENT_TYPE_FORM_REQUEST",
  "payload": {
    "type": "PAYLOAD_TYPE_FORM_REQUEST",
    "form_request": {
      "form_instance_id": "overdo_proposal_123",
      "schema_id": "overdo.proposal",
      "schema_version": 1,
      "title": "Next action",
      "description": "Draft a 5 bullet outline for the first article.",
      "state": "FORM_MESSAGE_STATE_OPEN",
      "review_required": false,
      "workflow_context": {
        "overdo": {
          "command": "proposal_decision",
          "goal_id": "goal_123",
          "proposal_id": "proposal_123"
        }
      }
    }
  }
}
```

### 28.15 Service-To-Service Auth

Overdo bridge needs service access to Chat.

Required:

- Service account for Overdo.
- Permission to create/manage only Overdo bot rooms.
- Permission to send events only as the Overdo bot subscription.
- Permission to read history only for rooms linked in `chat_room_links`.
- Audit log for every bot event sent.

Do not give Overdo blanket `room_view` or `event_view` across all Chat rooms.

### 28.16 Authorization Mapping

Identity mapping:

```text
Chat profile_id == Overdo user_id
```

If this is not true in production, add a mapping table:

```sql
CREATE TABLE user_identity_links (
    id              VARCHAR(50) PRIMARY KEY,
    tenant_id       VARCHAR(50) NOT NULL,
    overdo_user_id   VARCHAR(50) NOT NULL,
    chat_profile_id  VARCHAR(50) NOT NULL,
    provider        VARCHAR(50) NOT NULL DEFAULT 'stawi',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(overdo_user_id),
    UNIQUE(chat_profile_id)
);
```

The bridge must never infer the Overdo user only from a user-supplied message field. It should use:

- Chat room subscription.
- Chat authenticated sender profile.
- Stored `chat_room_links`.
- Overdo ownership checks.

### 28.17 Flutter Integration Points

Add a feature module in the chat UI:

```text
ui/lib/features/overdo/
  data/
    overdo_room_service.dart
    overdo_metadata.dart
  domain/
    overdo_action.dart
    overdo_goal_summary.dart
  ui/
    overdo_entry_tile.dart
    overdo_room_header.dart
    overdo_message_decorators.dart
```

Initial Flutter changes:

- Add an "Overdo" entry point in drawer or room list.
- Bootstrap/open the user's Overdo room.
- Show a distinct room header for Overdo bot rooms.
- Render existing Overdo form requests using `FormMessageCard`.
- Add optional metadata-aware labels for Overdo forms.

Avoid large custom UI at first. The existing chat room and form renderer should carry v1.

### 28.18 Chat Backend Integration Points

Potential changes in `stawilabs/chat`:

1. Add a room metadata convention for integrations.
2. Add optional event hook for integration consumers.
3. Add service permission scoping for integration bots.
4. Add tests that `FORM_REQUEST` and `FORM_SUBMISSION_RESULT` payloads round-trip for Overdo metadata.
5. Add deployment config for Overdo service account.

Do not put Overdo domain logic into Chat's `messageBusiness`. Chat should remain a messaging platform.

### 28.19 Overdo Bridge Package Layout

Add to Overdo:

```text
pkg/chat/
  provider.go                # Chat client interface
  stawi_chat.go              # Connect client adapter
  payloads.go                # Builders for Text/Form RoomEvents

apps/default/service/business/
  chat_bridge_service.go     # Interprets Chat events and calls Overdo services
  chat_bootstrap_service.go  # Creates/links Overdo bot rooms

apps/default/service/repository/
  chat_room_link_repo.go
  processed_chat_event_repo.go

apps/default/service/models/
  chat_room_link.go
  processed_chat_event.go
```

Bridge interface:

```go
type ChatProvider interface {
    CreateBotRoom(ctx context.Context, req *CreateBotRoomRequest) (*ChatRoom, error)
    SendText(ctx context.Context, roomID, botSubscriptionID, text string, metadata map[string]any) (string, error)
    SendForm(ctx context.Context, roomID, botSubscriptionID string, form *ChatForm) (string, error)
    GetEvent(ctx context.Context, roomID, eventID string) (*ChatEvent, error)
    GetHistory(ctx context.Context, roomID, afterEventID string, limit int) ([]*ChatEvent, error)
}
```

### 28.20 Bridge Command Processing

Algorithm:

```text
ProcessChatEvent(event):
  if event.room_id not linked to Overdo:
    ignore
  if event.sender_id == overdo bot subscription:
    ignore
  if event already processed:
    ignore
  mark processing
  if payload is TEXT:
    plan = InterpretChatCommand(event.text, room/goal context)
  else if payload is FORM_SUBMISSION_RESULT:
    plan = CommandFromFormWorkflowContext(event)
  else:
    send text "I can only handle text and Overdo forms here."
    mark processed
    return
  if plan requires clarification:
    send clarification text/form
    mark processed
    return
  result = ExecuteOverdoCommand(plan)
  send response events to Chat
  mark processed
```

The command plan should include:

- `command`
- `goal_id`
- `proposal_id`
- `session_id`
- `arguments`
- `confidence`
- `requires_confirmation`
- `source_chat_event_id`
- `idempotency_key`

### 28.21 Chat Event IDs As Idempotency Keys

Use Chat event IDs to derive Overdo idempotency keys:

```text
chat:{chat_room_id}:{chat_event_id}:{command}
```

For form submission events:

```text
chat_form:{chat_room_id}:{form_event_id}:{submission_event_id}:{command}
```

This lets users retry sending a Chat event or reconnect a device without duplicating Overdo domain events.

### 28.22 How To Represent Overdo Messages In Chat History

A user-visible Overdo exchange should look like normal chat:

1. User text: "I want to launch my personal blog."
2. Bot text: "I created that goal."
3. Bot form: proposal card.
4. User form submission: accept.
5. Bot text: "Accepted. Start now or schedule it?"
6. Bot form: schedule/start form.

The domain source of truth remains Overdo events. The Chat transcript is a user-facing record and delivery mechanism.

### 28.23 Avoiding Feedback Loops

The bridge must ignore:

- Bot messages sent by Overdo.
- Form submission result events created by the bot itself.
- Room change/system events unless explicitly needed.
- Typing/read/delivery events.

Add a sender check:

```text
if event.subscription_id == chat_room_link.bot_subscription_id:
    ignore
```

Add metadata check on bot messages:

```json
{
  "source": "overdo_bridge"
}
```

### 28.24 Notifications

Use Chat as the notification surface.

Reminder flow:

```text
Overdo review/session reminder job fires
  -> Overdo bridge sends Chat bot RoomEvent
  -> Chat outbox/gateway delivers to devices
  -> Existing Chat notification settings determine alert behavior
```

Do not build a separate Overdo push notification path until Chat's notification path is insufficient.

### 28.25 Calendar OAuth Flow In Chat

Calendar OAuth callbacks still terminate at Overdo:

```text
Chat room form/button
  -> opens Overdo calendar connect URL
  -> user completes Google/Microsoft OAuth
  -> Overdo stores encrypted tokens
  -> Overdo sends Chat bot message: "Calendar connected"
```

The Chat room should carry the connect prompt. Overdo owns tokens and provider calls.

### 28.26 What To Add To Chat Proto

For v1, add nothing if possible.

Existing payloads are enough:

- `TEXT` for bot narration.
- `FORM_REQUEST` for proposal/review/session/blocker controls.
- `FORM_SUBMISSION_RESULT` for user responses.

Potential later addition:

```proto
PAYLOAD_TYPE_APP_CARD = 32;
```

Only add this later if the form system cannot express Overdo's action cards cleanly. If added, it should be generic for all app integrations, not Overdo-specific.

### 28.27 What To Add To Chat UI

Minimal v1:

- Ensure `MessageBubble` routes `RoomEventType.formRequest` to `FormMessageCard` in all paths.
- Ensure `RoomEventType.formSubmissionResult` has a readable compact renderer.
- Add Overdo room header based on room metadata.
- Add Overdo entry point.
- Add tests for Overdo form rendering using existing form model.

Potential v2:

- Custom Overdo proposal card.
- Custom session timer card.
- Goal summary side panel.
- Calendar status chip.

### 28.28 Concrete Sequence: Create First Goal

```text
1. User opens Overdo entry point in Flutter.
2. Flutter requests/open Overdo room.
3. If no room exists, Overdo bootstrap creates Chat bot room.
4. Flutter sends text: "I want to launch a blog."
5. Chat stores text RoomEvent.
6. Bridge processes text event.
7. Bridge calls Overdo CreateGoal.
8. Overdo appends goal.created.
9. Bridge calls Overdo ProposeNextAction.
10. Overdo appends task.proposed and creates task_proposals row.
11. Bridge sends bot text confirmation.
12. Bridge sends proposal form request.
13. Chat streams both events to Flutter.
```

### 28.29 Concrete Sequence: Accept Proposal

```text
1. User taps Accept in FormMessageCard.
2. Flutter sends FORM_SUBMISSION_RESULT with parent_id = proposal form event id.
3. Chat stores submission event.
4. Bridge processes submission.
5. Bridge reads workflow_context command=proposal_decision.
6. Bridge calls Overdo AcceptProposal with idempotency key from chat event.
7. Overdo appends task.accepted and updates task_proposals.
8. If auto_schedule is false, bridge sends bot form with Start now / Schedule / Later.
9. If auto_schedule is true, Overdo enqueues calendar schedule job and bridge reports pending schedule.
```

### 28.30 Concrete Sequence: Complete Session

```text
1. User submits session completion form.
2. Chat stores FORM_SUBMISSION_RESULT.
3. Bridge calls Overdo CompleteSession.
4. Overdo appends session.completed.
5. If task_completed=true, Overdo appends task.completed.
6. Projection updater updates effort/progress.
7. Bridge sends concise acknowledgement.
8. Bridge may send "Get next action" proposal prompt.
```

### 28.31 Concrete Sequence: Review

```text
1. Review scheduler marks checkpoint due.
2. Bridge sends review FORM_REQUEST to the Overdo room.
3. User submits answers.
4. Bridge calls Overdo SubmitReview.
5. Overdo appends review.completed.
6. Overdo calls BAML ReviewAndImprove.
7. Overdo appends review.improvement_proposed and task.proposed.
8. Bridge sends process-change text and proposal form.
```

### 28.32 Required Tests Across Both Repos

In Overdo:

- Bootstrap creates Chat room link idempotently.
- Bridge ignores non-Overdo rooms.
- Bridge ignores Overdo bot's own messages.
- Text message creates goal when no goal exists.
- Ambiguous text sends clarification instead of mutating.
- Proposal form submission accepts proposal once.
- Duplicate Chat event does not duplicate Overdo event.
- Review form submission creates improvement proposal.

In Chat:

- Overdo room metadata survives create/search/get.
- `FORM_REQUEST` with Overdo workflow metadata round-trips.
- `FORM_SUBMISSION_RESULT` with parent id is persisted and delivered.
- Overdo bot service account cannot read non-Overdo rooms.
- Flutter renders Overdo forms through existing `FormMessageCard`.

End-to-end:

- Create Overdo room.
- Send goal text.
- Receive proposal form over gateway stream.
- Submit accept form.
- Receive accepted acknowledgement.
- Complete session.
- Receive updated next-step prompt.

### 28.33 Deployment Topology

Recommended services:

```text
chat-default
chat-gateway
overdo-web
overdo-worker
```

Where:

- `chat-default` owns rooms/events/history.
- `chat-gateway` owns realtime device streams.
- `overdo-web` owns Overdo HTTP/Connect APIs.
- `overdo-worker` owns bridge processing, review scheduler, outbox jobs, projection rebuild jobs.

The bridge can live in `overdo-worker`. It should not run in Flutter and should not be embedded deeply inside Chat's message path.

### 28.34 Configuration For Bridge

Add Overdo env vars:

```text
CHAT_API_URL=https://chat.stawi.dev
CHAT_GATEWAY_URL=https://chat-gateway.stawi.dev
CHAT_SERVICE_ACCOUNT_ID=svc_overdo
CHAT_SERVICE_ACCOUNT_TOKEN=...
CHAT_OVERDO_BOT_PROFILE_ID=svc_overdo
CHAT_BRIDGE_ENABLED=true
CHAT_BRIDGE_POLL_INTERVAL=2s
CHAT_BRIDGE_BATCH_SIZE=50
```

If using queue/event integration instead of polling:

```text
CHAT_OVERDO_EVENTS_QUEUE_URL=nats://...
CHAT_OVERDO_EVENTS_QUEUE_NAME=overdo-chat-events
```

### 28.35 Migration From Generic Plan To Concrete Chat Plan

Do not implement these generic-plan pieces as originally written:

- Overdo-owned `conversation_threads`.
- Overdo-owned `conversation_messages`.
- Direct Flutter-to-Overdo chat message endpoint as the primary path.
- New Overdo realtime channel for chat updates.

Implement these instead:

- `chat_room_links`.
- `processed_chat_events`.
- Overdo bridge worker.
- Chat bot room bootstrap.
- Chat `FORM_REQUEST` payload builders.
- Chat service client in Overdo.

### 28.36 First Implementation Slice

The smallest useful integration slice is:

1. Add Overdo `chat_room_links`.
2. Add Overdo `processed_chat_events`.
3. Add Overdo Chat client wrapper for `CreateRoom`, `SendEvent`, `GetHistory`.
4. Add `POST /api/v1/chat/bootstrap`.
5. Add bridge polling for one Overdo room per user.
6. Interpret text only for:
   - create goal
   - propose next action
   - complete session with explicit minutes
7. Send bot text replies.
8. Send proposal as `FORM_REQUEST`.
9. Process proposal `FORM_SUBMISSION_RESULT` for accept/reject.
10. Add Flutter entry point that opens the Overdo bot room.

This slice proves the product loop without adding new Chat protobufs or custom Flutter cards.
