# Overdo Chat Coach Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** People use Overdo entirely inside Stawi chat: one "Overdo" button opens a private bot room where they set
goals, agree steps, get Trustage-scheduled check-ins and book calendar time, at million-user scale.

**Architecture:** Chat routes messages from a service's bot room to that service's NATS queue (one small chat
change). Overdo consumes them on N stateless replicas, interprets each (fast path, else one LLM call), applies it
through its existing business services with exactly-once effects, and replies through chat's service `SendEvent`.
Check-ins are rows created on domain events and delivered by a Trustage cron; calendar writes go through a
rate-limited async queue.

**Tech Stack:** Go 1.26, Frame v3.0.9 (datastore, queue, HTTP client), Postgres (portable GORM), NATS JetStream,
openai-go v3, Connect (chat's generated client `buf.build/gen/go/stawi/chat`), Trustage
(`github.com/antinvestor/service-trustage/client/workflows`), Flutter (chat app), Flux/colony chart.

**Spec:** `docs/superpowers/specs/2026-12-18-overdo-chat-coach-design.md`

**Repos:** Overdo `/home/j/code/stawilabs/overdo`; chat `/home/j/code/stawilabs/chat`; tenancy
`/home/j/code/antinvestor/service-authentication/apps/tenancy`; GitOps `/home/j/code/stawi.org/deployment.manifests`.
Each repo's work goes on its own branch and PR. Execution order is the part order below.

## Global Constraints

- Frame v3.0.9 abstractions only: `frame.WithDatastore`, `WithRegisterPublisher/Subscriber`, Frame HTTP clients with
  the timeout set at construction, `util.Log(ctx)`. No `context.WithTimeout` around peer calls, no `WithoutCancel`.
- No database locks (`FOR UPDATE`, `SKIP LOCKED`, advisory locks); coordination by unique constraints, conditional
  updates (`RowsAffected == 1`) and version columns. Portable GORM only.
- No goroutine schedulers, tickers or `WithBackgroundConsumer` timers; periodic work is Trustage calling Overdo.
- Workflows register only on the setup path (`frame.ShouldRunSetup`), beside migrations.
- Models embed `data.BaseModel`; repositories use `datastore.BaseRepository`; migrations are new files in
  `apps/default/migrations/0001/` (Frame globs `*.sql`).
- Fixed values from the spec: room name and app entry label **"Overdo"**; proactive cap **3/day**; message window
  **08:00–20:00 local, every day**; stalled check-in **3 days** after last activity; follow-up **30 min** after block
  end; nudge cron **every 5 min, batch 200**; per-user jitter **0–4 min**; inbound limit **20 messages / 10 min**;
  chat LLM daily quota default **30**; retention **30 days**; conversation context **last 8 turns**; calendar
  **≤4 Overdo events/user/day**, **≥1 s** between a user's provider calls, backoff **base 2 s, cap 5 min, full
  jitter**; calendar start link **single-use, 10 min**; Google scopes `calendar.events calendar.freebusy`; Microsoft
  `Calendars.ReadWrite offline_access`.
- Every PR: `golangci-lint run` 0 issues and `go test -race ./...` green (chat: also `flutter test` for UI changes).
- Never log message text at info level.

## Review Focus

1. **Redelivery after the effect was applied** (crash between applying and replying): the user expects one session
   logged and one reply. Test: Task 3.5 `TestRedeliveredTurnAppliesOnce`.
2. **A fact whose room or sender is not that user's Overdo channel** (another bot room, a forged profile): nothing
   happens. Test: Task 3.5 `TestForeignRoomIsDropped`.
3. **Message window across DST and unknown timezone**: a check-in never lands at 03:00 local, including on a DST
   change day; with no timezone, nothing proactive is sent until one is known. Test: Task 4.2
   `TestWindowAcrossDST`, `TestNoTimezoneDefersNudge`.
4. **`Retry-After` as seconds and as HTTP-date, or absent**: the op waits at least that long, else backs off. Test:
   Task 5.1 `TestRetryAfterForms`.
5. **"stop" while check-ins are pending**: none is sent; replies to the user's own messages still are. Test: Task 4.2
   `TestStoppedChannelSkipsNudges`.

---

## Part 1 — Chat: route bot-room messages to the owning service

### Task 1.1: `BOT_ROOM_ROUTES` config

**Files:**
- Modify: `chat/apps/default/config/config.go` (fields beside `QueueRoomEventPublished*`, `validateDeployedQueues`)
- Test: `chat/apps/default/config/config_test.go`

**Interfaces:**
- Produces: `ChatConfig.BotRoomRoutes string` (env `BOT_ROOM_ROUTES`, default `""`);
  `func (c *ChatConfig) BotRoutes() (map[string]string, error)` — owner profile id → queue URI. Queue name for a
  route: `"bot.room." + ownerProfileID`.

- [ ] **Step 1: Write failing tests** `TestBotRoutesParse` (`"a=nats://x,b=nats://y"` → 2 entries; `""` → empty;
  `"a"` and `"a=b=c"` → error; duplicate owner → error) and `TestBotRoutesRefuseMemInProduction`
  (`SERVICE_ENVIRONMENT=production`, `BOT_ROOM_ROUTES=a=mem://q` → validation error naming `BOT_ROOM_ROUTES[a]`;
  same with `DoSetup=true` → no error).
- [ ] **Step 2:** `go test ./apps/default/config/ -run BotRoutes` → FAIL (undefined).
- [ ] **Step 3:** Implement `BotRoutes()`; owner ids must match the profile-id pattern `^[0-9a-v]{20}$`; add each
  route URI to the `validateDeployedQueues` map and to `validateQueueURI` checks.
- [ ] **Step 4:** Test → PASS.
- [ ] **Step 5:** Commit `feat(config): BOT_ROOM_ROUTES maps a bot owner to its queue`.

### Task 1.2: Publish bot-room facts to the owner's route

**Files:**
- Modify: `chat/apps/default/service/events/room_event_published.go`, `chat/apps/default/cmd/main.go`
- Test: `chat/apps/default/service/events/room_event_published_test.go`

**Interfaces:**
- Consumes: `BotRoutes()` (1.1); `models.BotKey` / room `DirectKey` `bot:<owner profile id>`.
- Produces: `NewRoomEventFactPublisher(roomRepo, eventRepo, queueMan, queueName string, botRoutes map[string]string)`.
  For a `ROOM_TYPE_BOT` room whose owner has a route, publishes the same `RoomEventPublishedFact` JSON (`group_id`
  empty) on queue `"bot.room."+owner`. Group-room behaviour unchanged.

- [ ] **Step 1: Write failing tests:**
  `TestBotRoomTextIsRoutedToOwner` (person's TEXT in bot room of owner `o1` with route → one publish on
  `bot.room.o1`, fact `profile_id` = person, `room_id` set, `payload` contains the text);
  `TestBotOwnersOwnPostIsNotRouted` (sender subscription is the owner → no publish);
  `TestBotRoomWithoutRouteIsSilent`; `TestEncryptedBotMessageIsSkipped`.
- [ ] **Step 2:** Run → FAIL.
- [ ] **Step 3:** In `Publish`, load the room once; branch: bot room → owner from `strings.CutPrefix(room.DirectKey,
  "bot:")`, skip if event sender's profile is the owner, publish to the route's topic (lazily resolved per queue
  name, like the existing `topicOnce`, keyed map); else existing group path. In `main.go` register
  `frame.WithRegisterPublisher("bot.room."+owner, uri)` per route before building the publisher.
- [ ] **Step 4:** Run tests + `go test -race ./apps/default/service/events/` → PASS.
- [ ] **Step 5:** Commit `feat(events): route bot-room messages to the owning service`.

### Task 1.3: People can write in a bot room; "Overdo" entry in the app

**Files:**
- Test (server): `chat/apps/default/service/business/personal_rooms_test.go` (or the existing bot-room test file)
- Modify (if the test fails): the member send authz for `RoomTypeBot` in `business/message_business.go` / `authz`
- Modify (app): `chat/ui/lib/features/rooms/` new-chat sheet or menu; new `ui/lib/features/overdo/overdo_entry.dart`
- Test (app): `chat/ui/test/unit/features/overdo/overdo_entry_test.dart`

**Interfaces:**
- Produces (app): `Future<String> startOverdo({required String timezone})` → `POST {OVERDO_API}/api/v1/chat/start`
  body `{"timezone": "<IANA>"}` with the user's bearer token, returns `room_id`, then navigates to that room.
  `OVERDO_API` defaults to `https://api.stawi.org/overdo` (build-time config like other service URLs).

- [ ] **Step 1: Write failing server test** `TestPersonCanSendTextInBotRoom`: a service resolves its bot room with
  person P; P's `SendEvent` TEXT into it is acked without error.
- [ ] **Step 2:** Run. If it passes, keep the test and skip Step 3.
- [ ] **Step 3:** Allow the person member (not only the owner) to send TEXT in a bot room; keep membership changes
  refused (`refuseIfDirect`).
- [ ] **Step 4: Write failing app test** `startOverdo posts timezone and opens returned room` (mock HTTP returns
  `{"room_id":"r1"}`; expects the body timezone equals the device's and navigation to `r1`); add a widget test that
  the composer is enabled in a room of type `bot`.
- [ ] **Step 5:** Implement the entry labelled **"Overdo"**; timezone from `flutter_timezone` (or the package the app
  already uses for device tz).
- [ ] **Step 6:** `flutter test` + `go test -race ./...` → PASS.
- [ ] **Step 7:** Commit `feat: Overdo entry point and person messages in bot rooms`; open the chat PR (1.1–1.3),
  release after merge.

---

## Part 2 — Overdo core: three additive changes

### Task 2.1: Idempotency key on appends

**Files:**
- Create: `apps/default/migrations/0001/0002_event_idempotency_key.sql`
- Modify: `apps/default/service/models/event.go`, `apps/default/service/repository/event_repo.go`,
  `apps/default/service/repository/errors.go`, `apps/default/service/business/event_append.go`
- Create: `apps/default/service/business/turn_key.go`
- Test: `apps/default/service/business/integration_test.go`

**Interfaces:**
- Produces: `func WithTurnKey(ctx context.Context, key string) context.Context`;
  `Event.IdempotencyKey *string` (`gorm:"column:idempotency_key"`); unique index
  `events_goal_idempotency_key_uq ON events (goal_id, idempotency_key) WHERE idempotency_key IS NOT NULL`;
  `EventRepository.GetByIdempotencyKey(ctx, goalID, key string) (*models.Event, error)`;
  `repository.IsUniqueViolationOn(err error, constraint string) bool`.
  `appendGoalEvent` sets key `<turn>:<eventType>:<n>` (n counts appends of that type within the turn, from a counter
  stored in the ctx value) when a turn key is present; on a violation of `events_goal_idempotency_key_uq` it returns
  the existing event and no error; seq violations keep the retry loop.

- [ ] **Step 1: Write failing test** `TestTurnKeyMakesAppendsIdempotent`: with `ctx = WithTurnKey(ctx, "t1")`, call
  `CompleteSession(ctx, "alice", goal, 30, "x", true)` twice (each call with a fresh `WithTurnKey(ctx,"t1")`) →
  dashboard `Effort.WorkSessions == 1`, `Progress.CompletedTasks == 1`; without a key, two calls → 2 sessions.
- [ ] **Step 2:** `go test ./apps/default/service/business/ -run TurnKey` → FAIL.
- [ ] **Step 3:** Migration (`ALTER TABLE events ADD COLUMN idempotency_key text;` + partial unique index), model
  field, repo method, `IsUniqueViolationOn` (compare `pgErr.ConstraintName`), helper and append change.
- [ ] **Step 4:** Test → PASS; full suite green.
- [ ] **Step 5:** Commit `feat: idempotent goal events under a turn key`.

### Task 2.2: Activity observer on appended events

**Files:**
- Create: `apps/default/service/repository/observed_event_repo.go`
- Modify: `apps/default/cmd/main.go` (wrap `repos.Event` when the observer exists)
- Test: `apps/default/service/repository/observed_event_repo_internal_test.go` (or business integration test)

**Interfaces:**
- Produces: `type ActivityObserver interface { OnAppended(ctx context.Context, event *models.Event) }`;
  `func NewObservedEventRepository(inner EventRepository, observer ActivityObserver) EventRepository` — calls the
  observer after a successful `Append` only (not on errors, not on idempotent duplicates).

- [ ] **Step 1: Write failing test** `TestObserverSeesSuccessfulAppendsOnly`: fake inner returns nil then a unique
  violation → observer called once with the first event.
- [ ] **Step 2:** Run → FAIL. **Step 3:** Implement (embed `EventRepository`, override `Append`).
- [ ] **Step 4:** PASS. **Step 5:** Commit `feat: activity observer on goal events`.

### Task 2.3: Agreed time on accept

**Files:**
- Modify: `apps/default/service/business/coach_service.go` (`AcceptProposal`),
  `apps/default/service/models/event.go` (`TaskAcceptedPayload`), `apps/default/service/handlers/coach_handler.go`
- Test: `apps/default/service/business/integration_test.go`, `apps/default/service/handlers/http_internal_test.go`

**Interfaces:**
- Produces: `func (s *CoachService) AcceptProposal(ctx context.Context, userID, goalID string, durationMinutes int,
  scheduledAt *time.Time) (*AcceptResult, error)`; `TaskAcceptedPayload.ScheduledAt *time.Time
  json:"scheduled_at,omitempty"`; REST body field `scheduled_at` (RFC 3339, optional; in the past → 400).
  `AcceptResult.ScheduledAt *time.Time`.

- [ ] **Step 1: Write failing tests** `TestAcceptStoresScheduledAt` (accept with t → latest `task.accepted` payload
  `scheduled_at == t`) and handler test `scheduled_at in the past is 400`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement; update existing callers to pass `nil`.
- [ ] **Step 4:** PASS. **Step 5:** Commit `feat: accept a proposal at an agreed time`.

---

## Part 3 — Overdo chat channel

### Task 3.1: Config and chat client

**Files:**
- Modify: `apps/default/config/config.go`, `.env.example`, `go.mod`
- Create: `pkg/chatclient/client.go`, `pkg/chatclient/fake.go`
- Test: `pkg/chatclient/client_internal_test.go`

**Interfaces:**
- Config: `CHAT_CHANNEL_ENABLED` (bool, default false), `CHAT_SERVICE_URI` (chat drone base URL),
  `CHAT_HTTP_TIMEOUT` (default 10s), `QUEUE_CHAT_INBOUND_URI` (default `mem://overdo.chat.inbound`, refused as
  `mem://` when `SERVICE_ENVIRONMENT` is staging/production), `CHAT_INBOUND_LIMIT` (20) and
  `CHAT_INBOUND_WINDOW` (10m), `CHAT_LLM_DAILY_CALLS_PER_USER` (30). Validation: enabled ⇒ URI set.
- Produces: `type Chat interface { ResolveBotRoom(ctx context.Context, profileID string) (string, error);
  SendText(ctx context.Context, roomID, eventID, text string) error }`; `func New(ctx context.Context, baseURL
  string, httpClient *http.Client) Chat` using chat's generated Connect client (`CreateRoom` with
  `ROOM_TYPE_BOT`, member = profileID, name "Overdo"; `SendEvent` with one TEXT MESSAGE event, id = eventID);
  `type Fake struct` recording calls (`Sent []SentText`, `Rooms map[string]string`).
  The HTTP client comes from Frame with the service's OAuth2 client credentials (chart `oauth2` block) and
  `client.WithHTTPTimeout(cfg.ChatHTTPTimeout)`.

- [ ] **Step 1: Write failing test** `TestSendTextBuildsServiceEvent` against an `httptest` Connect server: request
  is `SendEvent` with one event, `type MESSAGE`, payload TEXT, given id and room; `TestResolveBotRoomRequest`
  (type BOT, one member, name "Overdo").
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS.
- [ ] **Step 5:** Commit `feat: chat client and chat channel config`.

### Task 3.2: Channel, turn and conversation storage

**Files:**
- Create: `apps/default/migrations/0001/0003_chat_channel.sql`, `apps/default/service/models/chat.go`,
  `apps/default/service/repository/chat_repo.go`
- Modify: `apps/default/service/repository/repositories.go`
- Test: `apps/default/service/business/integration_test.go` (repository behaviour through the suite)

**Interfaces:**
- Models: `ChatChannel{UserID (unique), RoomID (unique), Status "active"|"paused", PausedUntil *time.Time}`;
  `ChatTurn{ChatEventID (unique), UserID, Status "received"|"applied"|"replied"|"dropped"|"deferred", Intent,
  ReplyEventID, ReplyText}` index `(user_id, created_at)`; `ConversationState{UserID (unique), FocusGoalID,
  Awaiting, Turns datatypes.JSON, Version int64}`.
- Repos: `ChatChannelRepository{GetByUser, GetByRoom, Upsert}`; `ChatTurnRepository{Insert (returns
  existing on unique violation, created bool), MarkApplied(ctx, id, intent, replyEventID, replyText),
  MarkStatus, CountSince(ctx, userID, since time.Time) (int64, error)}`;
  `ConversationRepository{Get(ctx, userID) (*ConversationState, error), Save(ctx, s *ConversationState) error}`
  where `Save` is `UPDATE … SET …, version = version+1 WHERE user_id = ? AND version = ?` and returns
  `ErrConflict` when `RowsAffected == 0` (insert when absent).

- [ ] **Step 1: Write failing tests** `TestTurnInsertIsIdempotent` (second insert of same chat event id → created
  false, same row) and `TestConversationSaveDetectsConcurrentWrite` (two loads, two saves → second `ErrConflict`).
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: chat channel storage`.

### Task 3.3: Start a conversation

**Files:**
- Create: `apps/default/service/chat/channel.go`, `apps/default/service/handlers/chat_handler.go`
- Modify: `apps/default/cmd/main.go`
- Test: `apps/default/service/business/integration_test.go` (or `service/chat/channel_test.go` with the suite)

**Interfaces:**
- Produces: `func (c *Channel) Start(ctx context.Context, userID, timezone string) (roomID string, err error)` —
  idempotent; resolves the bot room, upserts the channel, sets the timezone preference when valid and not yet set,
  sends the welcome once (event id stored, so a repeat Start does not re-send). `POST /api/v1/chat/start`
  `{"timezone"?}` → `200 {"room_id"}`; 404 when the channel is disabled.
  Welcome copy: with timezone — "Hi! I'm Overdo. What's one goal you want real progress on?"; without — the same
  plus "Where are you? I'll keep reminders to your daytime."

- [ ] **Step 1: Write failing tests** `TestStartIsIdempotent` (two Starts → one room, one welcome in `Fake.Sent`,
  timezone saved) and `TestStartWithoutTimezoneAsks` (welcome contains "Where are you?", conversation awaiting
  `timezone`).
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: start an Overdo chat`.

### Task 3.4: Interpreter

**Files:**
- Create: `apps/default/service/chat/fastpath.go`, `apps/default/service/chat/intent.go`
- Modify: `pkg/llm/coach.go` (new method), `apps/default/service/business/coach_service.go` interface `Coach`
- Test: `apps/default/service/chat/fastpath_internal_test.go`, `pkg/llm/coach_internal_test.go`

**Interfaces:**
- Produces: `type Intent struct { Kind string; GoalRef, Title, Description, Reason, Category, Text, Field string;
  Minutes int; Completed bool; Until *time.Time; Timezone string; Confidence float64; Question string }` with
  `Kind` ∈ {create_goal, accept, reject, log_session, blocked, propose, encourage, review_answer, status, pause,
  resume, stop, help, connect_calendar, disconnect_calendar, set_preferences, set_timezone, smalltalk, unclear};
  `func FastPath(text, awaiting string) (Intent, bool)`;
  `Coach.Interpret(ctx context.Context, in *InterpretInput) (*Intent, error)` (JSON mode; closed schema in the
  prompt; `InterpretInput{Text, Awaiting string; Goals []GoalRef; Recent []Turn; Now time.Time; Timezone string}`).
  Intents with `Confidence < 0.6` that would write data become `unclear`.

- [ ] **Step 1: Write failing table test** `TestFastPath`: `"yes"/"ok"/"sure"` while awaiting `accept` → accept;
  `"done"` → log_session completed; `"done 50"`/`"done, 50 min"` → minutes 50; `"45"` while awaiting `minutes` →
  minutes 45; `"stop"` → stop; `"resume"` → resume; `"help"` → help; `"yes"` while awaiting `none` → not matched;
  free text → not matched.
- [ ] **Step 2:** Write failing `TestInterpretParsesIntent` (fake OpenAI server returns
  `{"kind":"create_goal","title":"Finish thesis","confidence":0.9}`) and `TestInterpretLowConfidenceWriteIsUnclear`.
- [ ] **Step 3:** FAIL. **Step 4:** Implement. **Step 5:** PASS. **Step 6:** Commit `feat: chat interpreter`.

### Task 3.5: Turn processor and replies

**Files:**
- Create: `apps/default/service/chat/inbound.go` (queue worker), `apps/default/service/chat/dispatch.go`,
  `apps/default/service/chat/compose.go`
- Test: `apps/default/service/chat/inbound_test.go` (Frame suite with Postgres, `chatclient.Fake`, fake coach)

**Interfaces:**
- Consumes: 2.1 `WithTurnKey`, 2.3 `AcceptProposal`, 3.1 `Chat`, 3.2 repos, 3.4 `FastPath`/`Interpret`.
- Produces: `func NewInboundHandler(deps InboundDeps) queue.SubscribeWorker` whose `Handle(ctx, headers, payload)`
  runs the spec's steps (5.3 inbound 1–5): parse `RoomEventPublishedFact` (only `payload_type` TEXT; others ack),
  verify `room_id` and `profile_id` match a `ChatChannel`, insert turn, rate-limit
  (`CHAT_INBOUND_LIMIT`/`CHAT_INBOUND_WINDOW`, one "You're sending a lot — give me a moment." per window), interpret,
  dispatch with `WithTurnKey(ctx, chatEventID)`, store reply + pre-generated `util.IDString()` reply id, send, mark
  `replied`. Returns an error (redelivery) only before `applied` or when the send fails. Conversation saves retry on
  `ErrConflict` by returning the error. When the model is unavailable: reply "I couldn't think that through just
  now — try again in a minute." and mark `deferred`.
  `dispatch.go`: one function per intent kind calling exactly one business method; `compose.go`: one template per
  outcome (proposal shows next action, minutes and the suggested time from 5.4; accept confirms the time;
  session shows weekly count and next step; blocked offers a smaller step; review asks the next of 3 questions).
  Suggested time: first free calendar slot when connected (through the limiter, Part 5), else the start of the next
  working window in the user's timezone.

- [ ] **Step 1: Write failing tests:**
  `TestConversationHappyPath` (start → "Finish my thesis by March" creates goal and replies with a proposal →
  "yes" accepts with the suggested `scheduled_at` → "done 50, outline drafted" logs 50 min; replies in order);
  `TestRedeliveredTurnAppliesOnce` (process the same fact twice, and once with the send failing then redelivered →
  one session event, one reply sent with the same event id);
  `TestForeignRoomIsDropped` (fact for another room or with another profile id → no business call, turn `dropped`
  or absent, ack);
  `TestInboundRateLimit` (21st message in 10 min → single slow-down reply, no LLM call);
  `TestModelDownDefers` (coach returns `ErrUnavailable` → deferred reply, ack, no redelivery);
  `TestAmbiguousGoalAsks` (two goals, "done" with no focus → asks which).
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS (`-race`).
- [ ] **Step 5:** Commit `feat: chat turn processing`.

### Task 3.6: Wire the channel into the runtime

**Files:**
- Modify: `apps/default/cmd/main.go`, `README.md`
- Test: `apps/default/config/config_internal_test.go`

**Interfaces:**
- When `CHAT_CHANNEL_ENABLED`: build the chat client, register
  `frame.WithRegisterSubscriber("overdo.chat.inbound", cfg.QueueChatInboundURI, chat.NewInboundHandler(...))`,
  mount `/api/v1/chat/start`. Disabled: nothing registered, route 404.

- [ ] **Step 1: Failing test** `TestChatEnabledRequiresServiceURI` and `TestMemQueueRefusedInProduction`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement; README API table and env list. **Step 4:** PASS; `go build`,
  lint, race suite.
- [ ] **Step 5:** Commit `feat: run the chat channel`; open Overdo PR for Parts 2–3.

---

## Part 4 — Check-ins through Trustage

### Task 4.1: Nudge rows planned from activity

**Files:**
- Create: `apps/default/migrations/0001/0004_nudges.sql`, `apps/default/service/models/nudge.go`,
  `apps/default/service/repository/nudge_repo.go`, `apps/default/service/chat/planner.go`
- Test: `apps/default/service/chat/planner_test.go`

**Interfaces:**
- Model: `Nudge{UserID, GoalID, Kind, DueAt, Status "pending"|"claimed"|"sent"|"skipped"|"cancelled",
  ClaimedUntil *time.Time, ChatEventID, SlotKey}`; unique `(user_id, goal_id, kind, slot_key)`; index
  `(status, due_at)`. Kinds: `block_start`, `block_followup`, `review_due`, `stalled_checkin`, `resume_goal`.
- Repo: `Upsert(ctx, n *Nudge)` (pending row for the key is replaced: due time updated), `CancelPending(ctx, userID,
  goalID string, kinds ...string)`, `Claim(ctx, now time.Time, limit int) ([]*Nudge, error)` (select due pending or
  expired-claim ids ordered by `due_at`, then conditional update to `claimed`, return the rows actually claimed),
  `Mark(ctx, id, status, chatEventID string)`, `SentToday(ctx, userID string, dayStart time.Time) (int64, error)`.
- Produces: `type Planner struct` implementing `repository.ActivityObserver` (2.2), mapping events per spec 5.5:
  `task.accepted` with `scheduled_at` → `block_start` at it (slot key = task event id); `session.completed` →
  cancel `block_followup` for that task; `goal.created`/`review.completed` → `review_due` at the next review per
  `ReviewCadence`; any goal event → `stalled_checkin` at last activity + 3 days (slot key `"stalled"`);
  `goal.completed`/`goal.abandoned` → cancel all for the goal. `func (p *Planner) PlanResume(ctx, userID, goalID
  string, at time.Time) error` upserts `resume_goal`; this task also changes the chat `pause` intent dispatch (3.5)
  to call `TransitionGoal(paused)` then `PlanResume` when the user named an end date.
  Due times get the per-user jitter `fnv32(userID) % 240` seconds (not for `block_start`/`resume_goal`).

- [ ] **Step 1: Failing tests** `TestAcceptPlansBlockStart`, `TestPauseUntilPlansResume`, `TestActivityReschedulesStalled` (two activities →
  one pending stalled row at second + 3 days + jitter), `TestCompletedGoalCancelsNudges`,
  `TestClaimIsExclusive` (two concurrent `Claim` calls over 5 due rows → 5 distinct rows total).
- [ ] **Step 2:** FAIL. **Step 3:** Implement; wire the planner as the observer in `main.go` when chat is enabled.
- [ ] **Step 4:** PASS. **Step 5:** Commit `feat: plan check-ins from goal activity`.

### Task 4.2: Delivery and retention job endpoints

**Files:**
- Create: `apps/default/service/chat/deliver.go`, `apps/default/service/handlers/jobs_handler.go`
- Modify: `apps/default/cmd/main.go`, `apps/default/config/config.go` (`JOB_CALLERS`, default `service_trustage`)
- Test: `apps/default/service/chat/deliver_test.go`, `apps/default/service/handlers/http_internal_test.go`

**Interfaces:**
- Produces: `func (d *Deliverer) DeliverDue(ctx context.Context, batchSize int) (processed int, more bool, err
  error)`; `func (d *Deliverer) Retain(ctx context.Context, batchSize int) (deleted int, more bool, err error)`
  (deletes `chat_turns` and finished `nudges` older than 30 days). Routes `POST /internal/jobs/nudges` and
  `POST /internal/jobs/retention`, body `{"batch_size":N}` (default 200 / 1000, max 1000), response
  `{"processed":k,"more":bool}`; allowed only when the token's `service_name` is in `JOB_CALLERS` (403 otherwise,
  including user tokens). Per claimed nudge: skip if channel stopped/paused (`resume_goal` still resumes the goal
  but sends only when the channel is active), goal not active (except `resume_goal`), task no longer open; outside
  the 08:00–20:00 window in the user's timezone → reschedule to the next window start; no timezone → reschedule +24h;
  `SentToday >= 3` → reschedule to next day's window start; else compose, send with a stored event id, mark sent.

- [ ] **Step 1: Failing tests** `TestDeliverSendsDueNudge`, `TestWindowAcrossDST` (Europe/London, DST start day,
  nudge due 01:30 UTC → rescheduled to 08:00 local), `TestNoTimezoneDefersNudge`, `TestDailyCap` (4th due today →
  rescheduled), `TestStoppedChannelSkipsNudges`, `TestResumeGoalResumes`, `TestJobsRequireTrustage` (user token →
  403; `service_trustage` → 200), `TestRetentionDeletesOldRows`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: deliver check-ins`.

### Task 4.3: Trustage workflows in setup

**Files:**
- Create: `workflows/overdo_deliver_nudges.json`, `workflows/overdo_retention.json`, `pkg/trustage/sync.go`
- Modify: `apps/default/cmd/main.go` (setup step `workflows`), `Dockerfile` (copy `workflows/` to `/workflows`),
  `go.mod`
- Test: `pkg/trustage/sync_internal_test.go`

**Interfaces:**
- Workflows follow `service-fintech/products/stawi/workflows/stawi_close_due_periods.json`, with an `http` step
  instead of `connect.call`: `POST ${SERVICE_ENDPOINT}/internal/jobs/nudges` body `{"batch_size":200}`,
  `auth: {mode: "service"}`, cron `*/5 * * * *` UTC, repeat while `vars.batch.more == true`, retry 3 (10 s, ×2, max
  2 m), `owner: "overdo"`; retention daily `17 3 * * *` with `{"batch_size":1000}`.
- `pkg/trustage`: `func Sync(ctx context.Context, cfg Config) error` — reuse
  `github.com/antinvestor/service-trustage/client/workflows` (`SyncFromFS`) the way
  `service-fintech/pkg/trustage/sync.go` does; endpoint placeholder replaced with `TRUSTAGE_CALLBACK_ENDPOINT` or
  the resource audience. Registered with `svc.Setup().RegisterFunc("workflows", …)`; never on the runtime path.

- [ ] **Step 1: Failing test** `TestWorkflowsLoadAndSubstituteEndpoint` (load `workflows/` with the DSL loader, both
  valid; `${SERVICE_ENDPOINT}` replaced).
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: register check-in
  schedules with Trustage`; open Overdo PR for Part 4.

---

## Part 5 — Calendar from chat, within every limit

### Task 5.1: Limiter, throttling and breaker

**Files:**
- Create: `pkg/calendar/limit.go`
- Modify: `apps/default/config/config.go` (`GOOGLE_CALENDAR_QPS`, `MICROSOFT_CALENDAR_QPS`, `MAX_REPLICAS`,
  `CALENDAR_USER_MIN_INTERVAL` default 1s), migration `0005_calendar_limits.sql` (`oauth_tokens.status`,
  `oauth_tokens.next_allowed_at`)
- Test: `pkg/calendar/limit_internal_test.go`

**Interfaces:**
- Produces: `type Limiter struct` with `func NewLimiter(qps float64, maxReplicas int) *Limiter` (per-replica
  `rate.Limiter` of `qps/maxReplicas`, burst 1; `golang.org/x/time/rate`), `Wait(ctx) error`;
  `type ThrottledError struct{ RetryAfter time.Duration }`; `ErrRevoked`;
  `func RetryAfter(h http.Header, now time.Time) (time.Duration, bool)` (seconds or HTTP-date);
  `func Backoff(attempt int) time.Duration` (full jitter, base 2 s, cap 5 min);
  `type Breaker struct` (opens after 5 consecutive throttles/5xx within 1 min, half-open after 1 min).
  Per-user spacing: `OAuthTokenRepository.ReserveCall(ctx, userID, provider string, now time.Time, minInterval
  time.Duration) (bool, error)` = conditional update `next_allowed_at <= now`.

- [ ] **Step 1: Failing tests** `TestLimiterShareNeverExceedsQuota` (qps 10, replicas 5 → 2/s per replica),
  `TestRetryAfterForms` (`"7"` → 7 s; HTTP-date 30 s ahead → ~30 s; absent → false), `TestBackoffBounds`
  (attempts 1..20 within [0, cap]), `TestBreakerOpensAndRecovers`, `TestReserveCallSpacing` (two reserves within 1 s
  → second false).
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: calendar rate limits`.

### Task 5.2: Provider idempotency, scopes and error mapping

**Files:**
- Modify: `pkg/calendar/google.go`, `pkg/calendar/microsoft.go`, `pkg/calendar/provider.go`
- Test: `pkg/calendar/provider_internal_test.go`

**Interfaces:**
- `Event` gains `IdempotencyKey string` (the task event id). Google create sends `id` = lowercase base32hex of the
  key (no padding); a 409 duplicate is success (fetch and return that id). Microsoft create sets `transactionId` =
  key. Scopes per Global Constraints. 429/403-rate-limit → `*ThrottledError`; `invalid_grant`/401 after refresh →
  `ErrRevoked`. All calls go through `Limiter.Wait` and `Breaker`.

- [ ] **Step 1: Failing tests** (`httptest`): `TestGoogleCreateUsesDeterministicID`, `TestGoogleDuplicateIsSuccess`,
  `TestMicrosoftCreateSetsTransactionID`, `TestThrottleMapsRetryAfter`, `TestInvalidGrantIsRevoked`, `TestScopes`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: idempotent, throttle-aware
  calendar providers`.

### Task 5.3: Asynchronous booking of the agreed slot

**Files:**
- Create: `apps/default/service/business/calendar_ops.go` (op payload + consumer)
- Modify: `apps/default/service/business/calendar_service.go`, `coach_service.go` (enqueue instead of booking
  inline), `apps/default/service/handlers/coach_handler.go` (`scheduling: "pending"`), `cmd/main.go`
  (`QUEUE_CALENDAR_OPS_URI`, default `mem://overdo.calendar.ops`, refused as mem in production)
- Test: `apps/default/service/business/integration_test.go`

**Interfaces:**
- Produces: `CalendarService.SuggestSlot(ctx, userID string, minutes int) (*time.Time, error)` (free/busy through
  the limiter; nil when not connected); op `{user_id, goal_id, task_event_id, start, minutes}` published on
  `overdo.calendar.ops`; consumer books exactly `start` if free, inside working hours and under 4 Overdo events that
  day; slot taken → books nothing, appends `calendar.sync_failed{reason:"slot_taken", next_slot}` and, when the user
  has a chat channel, posts "That time just filled up — how about <next>?" (awaiting `accept_slot`); throttled →
  returns an error so the op is redelivered after `RetryAfter`/`Backoff`; revoked → marks the connection revoked,
  deletes tokens, posts a reconnect offer. Successful booking posts the confirmation to chat when a channel exists.
  REST `accept` response: `{"task_event_id", "scheduled_at", "scheduling":"pending"|"none"}`.

- [ ] **Step 1: Failing tests** `TestAcceptEnqueuesExactSlot`, `TestTakenSlotOffersNext` (no event created, offer
  sent), `TestDailyEventCap` (5th booking that day refused), `TestThrottledOpRedelivers`, `TestRevokedConnection`,
  update `TestCalendarConnectScheduleCancel` to the async flow.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: book calendar time
  asynchronously within limits`.

### Task 5.4: Connect a calendar from chat

**Files:**
- Create: `apps/default/migrations/0001/0006_calendar_start_tokens.sql`, `apps/default/service/handlers/calendar_browser.go`
- Modify: `apps/default/service/business/calendar_service.go`, `oauth_state.go` (nonce claim), `cmd/main.go`
  (routes outside the JWT middleware: exactly `GET /calendar/start` and `GET /calendar/callback`)
- Test: `apps/default/service/handlers/calendar_browser_internal_test.go`, business integration test

**Interfaces:**
- Produces: `CalendarService.CreateStartLink(ctx, userID string, provider models.CalendarProvider) (string, error)`
  (random 32-byte token, stored as SHA-256, 10 min, single use; URL `https://${API_HOST}/overdo/calendar/start?t=`);
  `GET /calendar/start?t=` → sets cookie `overdo_cal` (HttpOnly, Secure, SameSite=Lax, Path `/overdo/calendar`,
  10 min) with a nonce, 302 to the provider with state carrying the same nonce;
  `GET /calendar/callback?code&state` → requires valid state, cookie nonce == state nonce, token unused (marked used
  with a conditional update), exchanges, stores, posts "Connected <account> — reply 'disconnect' if that wasn't you"
  to the user's room; renders a minimal no-store page. The intent `connect_calendar` sends the link in chat.

- [ ] **Step 1: Failing tests** `TestStartLinkIsSingleUse`, `TestCallbackRequiresCookieNonce` (missing/mismatched
  cookie → 400, nothing stored), `TestExpiredStartLink`, `TestConnectedMessagePosted`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: connect a calendar from
  chat`; open Overdo PR for Part 5.

---

## Part 6 — Platform wiring, scale and rollout

### Task 6.1: Tenancy service account and grants

**Files:**
- Create: `service-authentication/apps/tenancy/migrations/0001/20261219_01_service_overdo.sql`

**Interfaces:**
- Follows `20261010_02_service_settlement.sql` (new service account + Hydra client) and
  `20261011_03_chat_namespace_stawi_grants.sql` (grants): account `service_overdo`, client `service-overdo`
  (private_key_jwt), recipients `https://api.stawi.org/chat-drone`; grants on `service_chat`, scope
  `partition_tree`: `room_create`, `room_view`, `stawi_room_resolve`, `event_send`, `stawi_card_post`; policy
  generation bump; trustage client gains recipient `https://api.stawi.org/overdo` (pattern of
  `20261204_04_trustage_billing_audience.sql`). New ids are fresh xids.

- [ ] **Step 1:** Write the migration. **Step 2:** Run tenancy's migration test suite (`go test ./apps/tenancy/...`)
  → PASS. **Step 3:** Commit, PR, release tenancy; bump it in GitOps.

### Task 6.2: GitOps: queues, chat route, Overdo runtime

**Files (deployment.manifests):**
- `domains/platform/_shared/nats/` (platform account if absent; else reuse), `shared/platform/queue/stream-limits.yaml`
  (stream `svc_overdo`), publish-only user via `scripts/new-nats-user.sh platform chat-overdo svc.overdo.chat.inbound`
  delivered to `${ENV}-communications`
- `domains/notifications/chat-drone/release.yaml`: `BOT_ROOM_ROUTES=<overdo profile id>=<route URI with the
  publish-only user>`; chat image bump
- `domains/platform/overdo/release.yaml`: image bump; `CHAT_CHANNEL_ENABLED=true`,
  `CHAT_SERVICE_URI=http://service-chat-drone.${ENV}-communications.svc`, `QUEUE_CHAT_INBOUND_URI` and
  `QUEUE_CALENDAR_OPS_URI` (NATS, stream `svc_overdo`, durable consumers `svc_overdo_chat_inbound`,
  `svc_overdo_calendar_ops`, explicit ack, `consumer_max_ack_pending` 64), `oauth2` block for `service-overdo`
  (like billing), `JOB_CALLERS=service_trustage`, `MAX_REPLICAS` equal to the HPA max, replicas 2, HPA (CPU 70 %,
  min 2, max 10), PDB minAvailable 1
- `domains/platform/overdo/httproute.yaml`: add `/overdo/calendar` → `/calendar`
- Network policy: allow Overdo → chat drone, platform → NATS

- [ ] **Step 1:** Make the changes. **Step 2:** `make validate && make check` → pass. **Step 3:** PR; wait for
  `validate`; merge. **Step 4:** Verify: pods Ready, setup Job registered both workflows (Trustage lists them),
  `POST /overdo/api/v1/chat/start` with a real token returns a room, a message in it gets a reply.

### Task 6.3: Observability and load test

**Files:**
- Create: `apps/default/service/chat/metrics.go`; `tests/load/README.md` + script (k6 or Go) that publishes facts
  to the inbound subject
- Modify: deployment alert rules if the repo has them for platform apps

**Interfaces:**
- Metrics (Frame telemetry): `overdo_chat_turns_total{path,intent,status}`, `overdo_chat_reply_seconds`,
  `overdo_inbound_lag_seconds`, `overdo_llm_seconds`, `overdo_nudges_total{kind,outcome}`,
  `overdo_calendar_ops_total{provider,outcome}`, `overdo_calendar_throttled_total{provider}`,
  `overdo_calendar_breaker_open{provider}`.

- [ ] **Step 1:** Failing test `TestTurnMetricsRecorded`. **Step 2:** Implement. **Step 3:** Load test in staging:
  10k fast-path turns/min sustained, p95 reply < 2 s, zero duplicate effects (count events vs turns). **Step 4:**
  Commit and record results in the PR.
