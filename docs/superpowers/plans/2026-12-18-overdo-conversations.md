# Overdo Conversations Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** People use Overdo by conversation: one "Overdo" tap in Stawi chat opens a room where they set goals,
agree steps, get event-driven Trustage check-ins and book calendar time, with Overdo talking only through the
notification service, at million-user scale.

**Architecture:** Chat forwards bot-room messages to a new notification chat integration, which turns them into
inbound notifications routed (`overdo-in`) to Overdo's queue, and posts Overdo's outbound notifications (`overdo-chat`
route) into the person's "Overdo" bot room. Overdo interprets each message (fast path, else one LLM call), applies it
exactly once through its business services, and replies via `NotificationService.Send`. Check-ins are Trustage
timers created by events (trigger → delay until → one call). Calendar writes run on a rate-limited async queue.

**Tech Stack:** Go 1.26, Frame v3.0.9, Postgres (portable GORM), NATS JetStream, openai-go v3, Connect generated
clients (notification `buf.build/gen/go/antinvestor/notification`, chat `buf.build/gen/go/stawi/chat`, trustage
`buf.build/gen/go/antinvestor/workflow` / event), Trustage DSL, Flutter, Flux + colony chart.

**Spec:** `docs/superpowers/specs/2026-12-18-overdo-conversations-design.md`

**Repos:** chat `/home/j/code/stawilabs/chat`; notification `/home/j/code/antinvestor/service-notification`;
Overdo `/home/j/code/stawilabs/overdo`; tenancy `/home/j/code/antinvestor/service-authentication/apps/tenancy`;
GitOps `/home/j/code/stawi.org/deployment.manifests`. One branch and PR per part per repo; parts run in order, except
Parts 1, 2 and 3 are independent of each other.

## Global Constraints

- Frame v3.0.9 abstractions only (datastore, queue publishers/subscribers, Frame HTTP clients with the timeout set at
  construction, `util.Log(ctx)`); no per-call `context.WithTimeout` around peers, no `WithoutCancel`.
- No database locks; coordination by unique constraints, conditional updates (`RowsAffected == 1`) and version
  columns; portable GORM.
- No goroutine schedulers, tickers or background timers. Timed work is a Trustage timer (event trigger + delay);
  the only cron is daily retention.
- Workflows register only on the setup path, beside migrations.
- Overdo contains no chat-specific code: it talks to people only through `NotificationService`.
- Models embed `data.BaseModel`; repositories use `datastore.BaseRepository`; Overdo migrations are new files in
  `apps/default/migrations/0001/`.
- Fixed values: room name and app entry **"Overdo"**; routes **`overdo-chat`** (type `chat`, tx) and **`overdo-in`**
  (type `chat`, rx; never `any`); conversations run in the Stawi tenant `9bsv0s0hijjg02z5lbjg` / partition
  `9bsv0s0hijjg02qk7l1g`; inbound `ack_wait` **5 min**, turn lease **3 min**; Trustage event **`overdo.checkin.scheduled`**, workflow **`overdo_checkin`**; message window
  **08:00–20:00 local, daily**; **3** check-ins/day; stalled **3 days**; follow-up **30 min** after block end; jitter
  **`fnv32(user_id) % 240` s**; next-window offset **`fnv32(user_id) % 3600` s** after 08:00; inbound limit **20 / 10 min**; conversation LLM quota **30/day**; retention **30
  days**, maintenance **hourly**, **5,000** rows per table per run; stuck-ingest threshold **10 min**; re-plan
  look-back **2 h**; context **8 turns**; confidence threshold **0.6**; calendar **≤4
  events/user/day**, **≥1 s** per-user spacing, backoff **2 s base / 5 min cap, full jitter**; start link **single
  use, 10 min**; Google scopes `calendar.events calendar.freebusy`; Microsoft `Calendars.ReadWrite offline_access`.
- Every PR: `golangci-lint run` 0 issues; `go test -race ./...` green; Flutter changes `flutter test` green.
- Never log message text at info level.
- Trustage `call` steps use action `http.request`; workflows cannot loop (the DSL rejects cycles).

## Review Focus

1. **A message redelivered after its effect was applied** → one effect, one reply. Test: 4.5
   `TestRedeliveredTurnAppliesOnce`.
2. **An inbound notification that is outbound, lacks a profile id, or comes from a tenancy not in
   `CONVERSATION_PARTITIONS`** → ignored, acked. Test: 4.5 `TestNonInboundOrForeignIsDropped`.
3. **A superseded or cancelled check-in timer firing** → nothing sent. Test: 5.3 `TestStaleTimerIsNoop`.
4. **Message window on a DST day, and no timezone yet** → never sent at night; deferred until known. Test: 5.3
   `TestWindowAcrossDST`, `TestNoTimezoneReschedules`.
5. **`Retry-After` as seconds, HTTP-date, or absent** → waits at least that, else backs off. Test: 6.1
   `TestRetryAfterForms`.

---

## Part 1 — Chat: forward bot-room messages; "Overdo" entry

### Task 1.1: `BOT_ROOM_ROUTES` config

**Files:** Modify `chat/apps/default/config/config.go`; Test `chat/apps/default/config/config_test.go`

**Interfaces:**
- Produces: `ChatConfig.BotRoomRoutes string` (env `BOT_ROOM_ROUTES`, default `""`);
  `func (c *ChatConfig) BotRoutes() (map[string]string, error)` (owner profile id → URI); queue name per route
  `"bot.room." + owner`.

- [ ] **Step 1: Failing tests** `TestBotRoutesParse` (`"a…=nats://x,b…=nats://y"` → 2; `""` → empty; malformed or
  duplicate owner → error; owner must match `^[0-9a-v]{20}$`) and `TestBotRoutesRefuseMemInProduction`
  (`SERVICE_ENVIRONMENT=production`, mem route → error naming `BOT_ROOM_ROUTES[<owner>]`; with `DoSetup` → ok).
- [ ] **Step 2:** `go test ./apps/default/config/ -run BotRoutes` → FAIL.
- [ ] **Step 3:** Implement; add routes to `validateDeployedQueues` and `validateQueueURI`.
- [ ] **Step 4:** PASS. **Step 5:** Commit `feat(config): BOT_ROOM_ROUTES`.

### Task 1.2: Publish bot-room facts to the owner's route

**Files:** Modify `chat/apps/default/service/events/room_event_published.go`, `chat/apps/default/cmd/main.go`;
Test `chat/apps/default/service/events/room_event_published_test.go`

**Interfaces:**
- Consumes: 1.1 `BotRoutes()`; room `DirectKey` `bot:<owner>:<person>` (`apps/default/service/models/models.go:43`).
- Produces: `NewRoomEventFactPublisher(roomRepo, eventRepo, queueMan, queueName string, botRoutes map[string]string)`;
  bot-room facts published as the existing `RoomEventPublishedFact` JSON on `"bot.room."+owner`.

- [ ] **Step 1: Failing tests** `TestBotRoomTextIsRoutedToOwner` (fact has person's `profile_id`, `room_id`,
  `payload` with the text), `TestBotOwnersOwnPostIsNotRouted`, `TestBotRoomWithoutRouteIsSilent`,
  `TestEncryptedBotMessageIsSkipped`, `TestGroupRoomBehaviourUnchanged`.
- [ ] **Step 2:** FAIL. **Step 3:** Load the room once in `Publish`; bot branch with owner = the middle
  field of `room.DirectKey` (`bot:<owner>:<person>`; reuse the parser near `stawi_service_cards.go:260` if one exists), skip when sender profile == owner, publish to a lazily resolved
  per-route topic; register `frame.WithRegisterPublisher("bot.room."+owner, uri)` per route in `main.go`.
- [ ] **Step 4:** PASS (`-race`). **Step 5:** Commit `feat(events): route bot-room messages to their owner`.

### Task 1.3: People write in bot rooms; "Overdo" entry

**Files:** Test (server) the bot-room test file in `chat/apps/default/service/business/`; modify member-send authz
only if the test fails; App: create `chat/ui/lib/features/overdo/overdo_entry.dart`, hook into the new-chat sheet;
Test `chat/ui/test/unit/features/overdo/overdo_entry_test.dart`

**Interfaces:**
- Produces (app): `Future<void> openOverdo()` — if a local `bot` room whose owner is `OVERDO_BOT_PROFILE_ID` (env
  config; never matched by name) exists, open it; else `POST {OVERDO_API}/api/v1/conversations/start` body `{"timezone": <device IANA>, "channel": "chat"}` with a
  token carrying audience `https://api.stawi.org/overdo` (add it to the app's requested audiences), show "Starting
  Overdo…", and open the room when sync delivers it (timeout 15 s → "Overdo is taking a
  moment — it will appear in your chats."). `OVERDO_API` default `https://api.stawi.org/overdo`.

- [ ] **Step 1: Failing server test** `TestPersonCanSendTextInBotRoom`. **Step 2:** If it fails, allow the person
  member to send TEXT in a bot room (membership changes stay refused); else keep the test.
- [ ] **Step 3: Failing app tests** `opens existing Overdo room without calling start`, `ignores another service's
  bot room named Overdo`, `starts and opens when room
  arrives`, `posts device timezone`, composer enabled in a `bot` room.
- [ ] **Step 4:** Implement. **Step 5:** `flutter test`, `go test -race ./...` → PASS.
- [ ] **Step 6:** Commit; open chat PR (1.1–1.3); release after merge.

---

## Part 2 — Notification: chat integration

### Task 2.1: Integration app skeleton and config

**Files:** Create `service-notification/apps/integrations/chat/{cmd/main.go,config/config.go,Dockerfile,README.md}`;
Test `apps/integrations/chat/config/config_test.go`

**Interfaces:**
- Config: `CHAT_SERVICE_URI`, `CHAT_HTTP_TIMEOUT` (10s), `NOTIFICATION_SERVICE_URI`, `TX_ROUTE_ID` (e.g.
  `overdo-chat`), `TX_QUEUE_URI` (the route's queue), `RX_ROUTE_ID` (e.g. `overdo-in`), `INBOUND_QUEUE_URI` (bot-room
  subject), `BOT_ROOM_NAME` ("Overdo"), `ROOM_CACHE_SIZE` (100000). `mem://` refused in staging/production.
- Follows `apps/integrations/whatsapp` for service setup, OAuth2 client credentials and Connect clients.

- [ ] **Step 1:** Failing `TestConfigValidation` (missing ids/URIs → errors; mem in production → error).
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat(chat): integration skeleton`.

### Task 2.2: Outbound — post notifications into the bot room

**Files:** Create `apps/integrations/chat/service/outbound.go`, `service/rooms.go`; Test `service/outbound_test.go`

**Interfaces:**
- Produces: `queue.SubscribeWorker` on `TX_QUEUE_URI`; `type RoomResolver struct` (LRU of profile → room id over chat
  `CreateRoom{type BOT, members [profile], name BOT_ROOM_NAME}`; `Evict(profileID)`); per notification: resolve
  room, `SendEvent` one TEXT MESSAGE, id = `xidFrom(notificationID)` (deterministic xid; same input → same id),
  then `StatusUpdate` delivered; errors → `StatusUpdate` failed and the message redelivers; chat send
  not-found → evict, re-resolve once. No automatic channel fallback (resolve succeeds for any existing profile).

- [ ] **Step 1: Failing tests** (fake chat + fake notification Connect servers): `TestSendsTextToResolvedRoom`,
  `TestRedeliveredNotificationReusesEventID`, `TestRoomCacheAvoidsSecondResolve`, `TestUnknownProfileIsFailed`,
  `TestStaleRoomIsReResolved`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat(chat): outbound delivery`.

### Task 2.3: Inbound — bot-room messages become inbound notifications

**Files:** Create `apps/integrations/chat/service/inbound.go`; Test `service/inbound_test.go`

**Interfaces:**
- Consumes: chat's `RoomEventPublishedFact` JSON (from 1.2).
- Produces: `queue.SubscribeWorker` on `INBOUND_QUEUE_URI`; TEXT facts → `Receive{Data: [Notification{Id:
  DeterministicID("chat", event_id), Source: {ProfileId}, Type: "chat", Data: text, RouteId: RX_ROUTE_ID}]}`
  (notification drops extras on the way to consumers); non-TEXT → ack.

- [ ] **Step 1: Failing tests** `TestTextFactBecomesInboundNotification`, `TestNonTextIsIgnored`,
  `TestReceiveErrorRedelivers`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat(chat): inbound messages`.

### Task 2.4: Notification core accepts chat inbound and the `chat` route type

**Files:** Test `service-notification/apps/default/service/business/notification_test.go` (or the Receive test file);
modify core only if a test fails

- [ ] **Step 1: Failing/guard tests** `TestReceiveWithProfileOnlySource` (inbound with `source.profile_id`, route
  `overdo-in` rx → published to that route's URI with tenancy/route headers) and `TestSendWithChatRoute` (outbound
  with `route_id = overdo-chat`, type `chat` → published to that route).
- [ ] **Step 2:** Run. **Step 3:** If either fails, make the minimal core change. **Step 4:** PASS.
- [ ] **Step 5:** Commit `fix: chat inbound and route type` (or `test:` if no change was needed).

### Task 2.5: Retention for ephemeral routes

**Files:** Create a migration adding `routes.ephemeral boolean default false`; create the retention job handler and
Trustage workflow following notification's existing setup/workflow conventions (or add them if absent, per
golang-patterns rule 12); Test in the business/repository suite

**Interfaces:**
- Produces: hourly bounded batch (5,000) deleting delivered notifications and their statuses older than 30 days on
  routes with `ephemeral = true`; the bootstrap marks `overdo-chat` and `overdo-in` ephemeral.

- [ ] **Step 1:** Failing `TestEphemeralRouteRetention` (old delivered rows on an ephemeral route deleted; others and
  recent rows kept). **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS.
- [ ] **Step 5:** Commit; open notification PR (2.1–2.5); release after merge.

---

## Part 3 — Overdo core: three additive changes

### Task 3.1: Idempotency key on appends

**Files:** Create `apps/default/migrations/0001/0002_event_idempotency_key.sql`,
`apps/default/service/business/turn_key.go`; Modify `models/event.go`, `repository/event_repo.go`,
`repository/errors.go`, `business/event_append.go`; Test `business/integration_test.go`

**Interfaces:**
- Produces: `func WithTurnKey(ctx context.Context, key string) context.Context`; `Event.IdempotencyKey *string`;
  index `events_user_idempotency_key_uq ON events (user_id, idempotency_key) WHERE idempotency_key IS NOT NULL`;
  `EventRepository.GetByIdempotencyKey(ctx, userID, key string) (*models.Event, error)`;
  `func TurnKeyFrom(ctx) (string, bool)`; `func NextTurnKey(ctx, eventType string) (string, bool)` (the next
  `<turn>:<eventType>:<n>`, without consuming it);
  `repository.IsUniqueViolationOn(err error, constraint string) bool`. `appendGoalEvent` sets
  `<turn>:<eventType>:<n>` (per-type counter held in the ctx value); on a violation of that index returns the
  stored event, nil error; seq violations keep the retry loop. Replay before work: `CreateGoal` checks
  `NextTurnKey(ctx, "goal.created")` and returns the stored goal; `ProposeNextAction` checks `task.proposed` and
  returns the stored proposal without calling the LLM; other methods rely on the append replay.

- [ ] **Step 1: Failing tests** `TestTurnKeyMakesAppendsIdempotent` (same turn key twice on `CompleteSession(…, 30,
  "x", true)` → 1 work session, 1 completed task; without a key → 2 sessions), `TestCreateGoalReplaysUnderTurnKey`
  (same goal returned, no conflict), `TestProposeReplaysWithoutLLM` (fake coach called once).
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: idempotent events under a
  turn key`.

### Task 3.2: Activity observer

**Files:** Create `apps/default/service/repository/observed_event_repo.go`; Test
`repository/observed_event_repo_internal_test.go`

**Interfaces:**
- Produces: `type ActivityObserver interface { OnAppended(ctx context.Context, event *models.Event) }`;
  `func NewObservedEventRepository(inner EventRepository, observer ActivityObserver) EventRepository` (observer after
  successful `Append` only; it returns nothing and never fails the append; planner failures are logged and repaired
  by maintenance, 5.3).

- [ ] **Step 1:** Failing `TestObserverSeesSuccessfulAppendsOnly`. **Step 2:** FAIL. **Step 3:** Implement.
  **Step 4:** PASS. **Step 5:** Commit `feat: activity observer on goal events`.

### Task 3.3: Agreed time on accept

**Files:** Modify `business/coach_service.go`, `models/event.go`, `handlers/coach_handler.go`; Test
`business/integration_test.go`, `handlers/http_internal_test.go`

**Interfaces:**
- Produces: `AcceptProposal(ctx, userID, goalID string, durationMinutes int, scheduledAt *time.Time)
  (*AcceptResult, error)`; `TaskAcceptedPayload.ScheduledAt *time.Time json:"scheduled_at,omitempty"`;
  `AcceptResult.ScheduledAt`; REST body `scheduled_at` (RFC 3339, optional; past → 400).

- [ ] **Step 1:** Failing `TestAcceptStoresScheduledAt` and handler test `scheduled_at in the past is 400`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement; existing callers pass `nil`. **Step 4:** PASS.
- [ ] **Step 5:** Commit `feat: accept at an agreed time`.

---

## Part 4 — Overdo conversations

### Task 4.1: Config and messenger

**Files:** Modify `apps/default/config/config.go`, `.env.example`, `go.mod`; Create
`apps/default/service/conversation/messenger.go`, `conversation/fake_notifier_test.go`; Test
`conversation/messenger_internal_test.go`

**Interfaces:**
- Config: `CONVERSATIONS_ENABLED` (false), `NOTIFICATION_SERVICE_URI`, `NOTIFICATION_HTTP_TIMEOUT` (10s),
  `CHANNEL_ROUTES` (`chat=overdo-chat`), `DEFAULT_CHANNEL` (`chat`), `QUEUE_CONVERSATION_INBOUND_URI` (default
  `mem://overdo.conversation.inbound`; mem refused in staging/production), `CONVERSATION_INBOUND_LIMIT` (20),
  `CONVERSATION_INBOUND_WINDOW` (10m), `CONVERSATION_PARTITIONS` (`<tenant>/<partition>` list; launch: the Stawi
  pair), `LLM_DAILY_CALLS_PER_USER` (30 when conversations are on).
- Produces: `type Messenger interface { Send(ctx context.Context, userID, channel, messageID, text string) error }`;
  `func NewMessenger(client notificationv1connect.NotificationServiceClient, routes map[string]string) Messenger`
  (one `Send` with recipient `ProfileId = userID`, `RouteId = routes[channel]`, `Type = channel`, `Data = text`,
  `Id = messageID`, `AutoRelease = true`; unknown channel → default channel). Notification client built with Frame
  OAuth2 client credentials and `client.WithHTTPTimeout`.

- [ ] **Step 1:** Failing `TestMessengerBuildsNotification` (httptest Connect server asserts fields) and
  `TestUnknownChannelUsesDefault`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: messenger over notification`.

### Task 4.2: Conversation storage

**Files:** Create `migrations/0001/0003_conversations.sql`, `models/conversation.go`,
`repository/conversation_repo.go`; Modify `repository/repositories.go`; Test via `business/integration_test.go`

**Interfaces:**
- Models: `Conversation{UserID unique, Channel, Status "active"|"stopped", PausedUntil *time.Time,
  WelcomeMessageID}`; `Turn{MessageID unique, UserID, Channel, Status "received"|"applied"|"replied"|"dropped"|
  "deferred", LeasedUntil time.Time, Intent, ReplyMessageID, ReplyText}` index `(user_id, created_at)`;
  `LLMUsage{UserID, Day date, Calls int}` unique `(user_id, day)`; `ConversationState{UserID unique,
  FocusGoalID, Awaiting, Turns datatypes.JSON, Version int64}`.
- Repos: `ConversationRepository{Get, Upsert, SetChannel, SetStatus}`; `TurnRepository{Insert(ctx, t) (existing
  *Turn, created bool, err error), TakeLease(ctx, messageID string, now time.Time, lease time.Duration) (bool,
  error)` (conditional on `status = received AND leased_until < now`), MarkApplied(ctx, messageID, intent, replyID, replyText string) error,
  MarkStatus(ctx, messageID, status string) error, CountSince(ctx, userID string, since time.Time) (int64, error)}`;
  `StateRepository{Get(ctx, userID) (*ConversationState, error), Save(ctx, s *ConversationState) error}` (`UPDATE …
  WHERE user_id = ? AND version = ?`, `ErrConflict` when `RowsAffected == 0`; insert when absent).

- `LLMUsageRepository.Reserve(ctx, userID string, day time.Time, quota int) (bool, error)` (insert or conditional
  increment `calls < quota`). The coach service uses it for every LLM call, the interpreter included, replacing the
  metered-event count in `coach_service.go`.

- [ ] **Step 1:** Failing `TestTurnInsertIsIdempotent`, `TestLeaseIsExclusiveUntilExpiry`,
  `TestStateSaveDetectsConcurrentWrite`, `TestLLMUsageReserveStopsAtQuota` (concurrent reserves never exceed it).
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: conversation storage`.

### Task 4.3: Start a conversation

**Files:** Create `conversation/start.go`, `handlers/conversation_handler.go`; Modify `cmd/main.go`; Test
`conversation/start_test.go`

**Interfaces:**
- Produces: `func (s *Starter) Start(ctx context.Context, userID, timezone, channel string) error` (idempotent;
  stores `WelcomeMessageID` before sending so a repeat never re-sends); `POST /api/v1/conversations/start`
  `{"timezone"?, "channel"?}` → `200 {"status":"started"}`; 404 when disabled. Copy: "Hi! I'm Overdo. What's one goal
  you want real progress on?"; without timezone append "Where are you? I'll keep reminders to your daytime." and set
  awaiting `timezone`.

- [ ] **Step 1:** Failing `TestStartIsIdempotent` (two starts → one welcome sent, timezone saved),
  `TestStartWithoutTimezoneAsks`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: start a conversation`.

### Task 4.4: Interpreter

**Files:** Create `conversation/fastpath.go`, `conversation/intent.go`; Modify `pkg/llm/coach.go`,
`business/coach_service.go` (`Coach` interface); Test `conversation/fastpath_internal_test.go`,
`pkg/llm/coach_internal_test.go`

**Interfaces:**
- Produces: `type Intent struct { Kind, GoalRef, Title, Description, Reason, Category, Text, Field, Timezone,
  Channel, Question string; Minutes int; Completed bool; Until *time.Time; Confidence float64 }` (kinds per spec
  5.5); `func FastPath(text, awaiting string) (Intent, bool)`; `Coach.Interpret(ctx, in *InterpretInput) (*Intent,
  error)` (JSON mode, closed schema; `InterpretInput{Text, Awaiting, Timezone string; Goals []GoalRef; Recent
  []TurnSummary; Now time.Time}`); writes with `Confidence < 0.6` → `unclear`.

- [ ] **Step 1:** Failing table `TestFastPath` (`yes/ok/sure` awaiting `accept` → accept; `done` → log_session
  completed; `done 50` / `done, 50 min` → minutes 50; `45` awaiting `minutes` → 45; `stop`, `resume`, `help`; `yes`
  awaiting `none` → no match; free text → no match).
- [ ] **Step 2:** Failing `TestInterpretParsesIntent` (fake OpenAI returns create_goal 0.9) and
  `TestInterpretLowConfidenceWriteIsUnclear`.
- [ ] **Step 3:** FAIL. **Step 4:** Implement. **Step 5:** PASS. **Step 6:** Commit `feat: interpreter`.

### Task 4.5: Inbound turn processing

**Files:** Create `conversation/inbound.go`, `conversation/dispatch.go`, `conversation/compose.go`; Test
`conversation/inbound_test.go` (Frame suite + Postgres + fake notifier + fake coach)

**Interfaces:**
- Consumes: 3.1 `WithTurnKey`, 3.3 `AcceptProposal`, 4.1 `Messenger`, 4.2 repos, 4.4 `FastPath`/`Interpret`.
- Produces: `func NewInboundHandler(deps InboundDeps) queue.SubscribeWorker`; `Handle` decodes the notification
  proto (public encoding), reads tenancy from the message headers (drop unless in `CONVERSATION_PARTITIONS`),
  builds claims (subject = source profile id, that tenancy), runs spec 5.4 steps 1–5 including the lease and
  state-conflict redelivery, records the inbound channel as the conversation channel.
  `dispatch.go`: one function per intent → one business call; `pause` with goal + until → `TransitionGoal(paused)`
  and (after Part 5) `Planner.PlanResume`; `stop`/`resume`/`pause messages` update the conversation.
  `compose.go`: one template per outcome; proposals include the suggested time: `CalendarService.SuggestSlot` when
  connected (Part 6; until then nil), else the next working-window start in the user's timezone.

- [ ] **Step 1: Failing tests** `TestConversationHappyPath` (start → goal text creates a goal and replies with a
  proposal and time → "yes" accepts with that `scheduled_at` → "done 50, outline drafted" logs 50 min; replies in
  order); `TestRedeliveredTurnAppliesOnce` (same message twice, and once with send failing then redelivered → one
  session, one reply id); `TestNonInboundOrForeignIsDropped`; `TestLeasedTurnIsNotProcessedTwice` (two concurrent
  deliveries → one interpretation); `TestConcurrentTurnsSameUserBothApply` (state conflict → redelivered, both
  applied in order); `TestRestAndConversationShareGoals` (a REST-created goal is visible to the conversation); `TestInboundRateLimit` (21st in 10 min → one
  slow-down reply, no LLM); `TestModelDownDefers`; `TestAmbiguousGoalAsks`; `TestReplyOnInboundChannel`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS (`-race`). **Step 5:** Commit `feat: conversation
  turns`.

### Task 4.6: Wire conversations into the runtime

**Files:** Modify `cmd/main.go`, `README.md`; Test `config/config_internal_test.go`

- [ ] **Step 1:** Failing `TestConversationsRequireNotificationURI`, `TestMemInboundRefusedInProduction`.
- [ ] **Step 2:** FAIL. **Step 3:** When enabled: build the notification client and messenger, register
  `frame.WithRegisterSubscriber("overdo.conversation.inbound", cfg.QueueConversationInboundURI, …)`, mount start;
  README (API, env). **Step 4:** PASS; build, lint, race.
- [ ] **Step 5:** Commit; open Overdo PR (Parts 3–4).

---

## Part 5 — Check-ins as Trustage timers

### Task 5.1: Check-in rows and planner

**Files:** Create `migrations/0001/0004_checkins.sql`, `models/checkin.go`, `repository/checkin_repo.go`,
`conversation/planner.go`; Modify `cmd/main.go` (wrap `repos.Event` with the observer when enabled); Test
`conversation/planner_test.go`

**Interfaces:**
- Model: `Checkin{UserID, GoalID, Kind, SlotKey, DueAt, Version int64, Status "scheduled"|"sent"|"cancelled",
  IngestStatus "pending"|"done", MessageID}` (tenancy from `BaseModel`, copied from the event); unique `(user_id, goal_id, kind, slot_key)`; index
  `(ingest_status, modified_at)`.
- Repo: `Schedule(ctx, c *Checkin) (*Checkin, error)` (upsert, `version = version + 1`, status scheduled, ingest
  pending; returns new version), `Cancel(ctx, userID, goalID string, kinds ...string) error`, `Get(ctx, id)`,
  `MarkIngested(ctx, id string, version int64)`, `MarkSent(ctx, id string, version int64, messageID string) (bool,
  error)` (conditional on version and status), `SentSince(ctx, userID string, since time.Time) (int64, error)`,
  `StuckIngests(ctx, olderThan time.Time, limit int) ([]*Checkin, error)`.
- Produces: `type Planner struct` implementing `repository.ActivityObserver` per the spec 5.6 table, with lazy
  re-arming (activity never moves a live stalled or review timer; a timer moves only to an earlier due time);
  `func (p *Planner) PlanGoal(ctx, goalID string) error` (idempotent: ensures each kind the goal should have);
  `func (p *Planner) PlanResume(ctx, userID, goalID string, at time.Time) error`; after `Schedule`, publishes
  `{checkin_id, version, due_at}` to queue `overdo.checkins.ingest`.

- [ ] **Step 1: Failing tests** `TestAcceptPlansBlockStart`, `TestActivityDoesNotReingestStalled` (ten goal
  events → one stalled row, version 1, one publish), `TestEarlierDueMovesTimer`, `TestCompletedGoalCancels`, `TestPauseUntilPlansResume`,
  `TestSessionCancelsFollowup`, `TestEachScheduleBumpsVersionAndPublishes`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: plan check-ins`.

### Task 5.2: Ingest consumer (Overdo → Trustage)

**Files:** Create `conversation/ingest.go`, `pkg/trustage/events.go`; Modify `config/config.go`
(`TRUSTAGE_SERVICE_URI`, `TRUSTAGE_HTTP_TIMEOUT` 10s, `QUEUE_CHECKIN_INGEST_URI`); Test
`conversation/ingest_test.go`

**Interfaces:**
- Produces: `type EventIngester interface { Ingest(ctx context.Context, eventType, idempotencyKey string, payload
  map[string]any) error }` over Trustage `EventService.IngestEvent` (source `"overdo"`); queue worker on
  `overdo.checkins.ingest`: skip when the row's version moved on or status not scheduled; else
  `Ingest("overdo.checkin.scheduled", "<id>:<version>", {checkin_id, version, due_at RFC 3339})`, then
  `MarkIngested`; errors redeliver.

- [ ] **Step 1:** Failing `TestIngestSendsIdempotencyKey`, `TestIngestSkipsSuperseded`, `TestIngestErrorRedelivers`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: hand check-ins to Trustage`.

### Task 5.3: Fire endpoint, job auth and retention

**Files:** Create `conversation/fire.go`, `conversation/retention.go`, `handlers/jobs_handler.go`; Modify
`config/config.go` (`JOB_CALLERS`, default `service_trustage`), `cmd/main.go`; Test `conversation/fire_test.go`,
`handlers/http_internal_test.go`

**Interfaces:**
- Produces: `func (f *Firer) Fire(ctx context.Context, checkinID string, version int64) (result string, err error)`
  → `"stale"|"cancelled"|"rescheduled"|"sent"` per spec 5.6, running under the row's tenancy; a stalled timer whose
  goal had activity in the last 3 days re-arms at last activity + 3 days; next-window reschedules add the 3600 s
  offset; sends use notification templates (`overdo_block_start`, `overdo_block_followup`, `overdo_review_due`,
  `overdo_stalled`, `overdo_resumed`). `func (m *Maintainer) Run(ctx context.Context) (Report, error)` (one bounded
  pass: delete turns and sent/cancelled check-ins older than 30 days, 5,000 each; re-publish stuck ingests older than
  10 min; `PlanGoal` for goals with events in the last 2 h; records `overdo_retention_backlog`). Routes `POST
  /internal/checkins/fire {"checkin_id","version"}` → `{"result"}` and `POST /internal/jobs/maintenance` →
  `{"deleted","republished","replanned"}`; only
  `service_name` ∈ `JOB_CALLERS` (else 403).

- [ ] **Step 1: Failing tests** `TestFireSendsDueCheckin`, `TestStaleTimerIsNoop` (old version and cancelled →
  nothing sent), `TestWindowAcrossDST` (Europe/London, DST start, due 01:30 UTC → rescheduled to 08:00 local, new
  version published), `TestNoTimezoneReschedules`, `TestDailyCap` (4th → next day), `TestStoppedConversationReschedules`,
  `TestBlockStartIgnoresWindow`, `TestResumeGoalResumes`, `TestStalledRearmsLazily`, `TestMorningOffsetSpreads`, `TestJobsRequireTrustage`,
  `TestMaintenanceRepublishesStuck`, `TestMaintenanceReplansMissingCheckins`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: fire check-ins`.

### Task 5.4: Workflows and templates registered in setup

**Files:** Create `workflows/overdo_checkin.json`, `workflows/overdo_maintenance.json`, `pkg/trustage/sync.go`,
`templates/*.json` and the template sync (following notification's template API as other services' setup steps do);
Modify `cmd/main.go` (setup steps `workflows`, `templates`; the setup Job gets the `service-overdo` OAuth client), `Dockerfile` (copy `workflows/` to `/workflows`); Test
`pkg/trustage/sync_internal_test.go`

**Interfaces:**
- `overdo_checkin`: modelled on `service-trustage/dsl/testdata/stawi/chain_timer.json`: trigger
  `overdo.checkin.scheduled`; step `delay` `"until": "timestamp(payload.due_at)"`; step `call` action `http.request`
  `POST ${SERVICE_ENDPOINT}/internal/checkins/fire` body `{"checkin_id": "{{ payload.checkin_id }}", "version": "{{
  payload.version }}"}`, `auth: {mode: "service"}`, retry 5 (5 s, ×2, max 5 m); `terminal_states: ["stalled"]`;
  `owner: "overdo"`.
- `overdo_maintenance`: cron `17 * * * *`, one `call` `http.request` `POST ${SERVICE_ENDPOINT}/internal/jobs/maintenance`,
  `auth: {mode: "service"}`; no loop.
- `pkg/trustage.Sync(ctx, cfg) error`: reuse `service-trustage/client/workflows` (`SyncFromFS`) as
  `service-fintech/pkg/trustage/sync.go` does; replace `${SERVICE_ENDPOINT}` with `TRUSTAGE_CALLBACK_ENDPOINT` or
  the resource audience. Setup path only.

- [ ] **Step 1:** Failing `TestWorkflowsValidateAndSubstitute` (both load and validate with the trustage DSL
  validator; placeholder replaced) and `TestTemplatesCoverCheckinKinds`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit; open Overdo PR (Part 5).

---

## Part 6 — Calendar from conversations, within every limit

### Task 6.1: Limiter, throttling, breaker

**Files:** Create `pkg/calendar/limit.go`, `migrations/0001/0005_calendar_limits.sql` (`oauth_tokens.status`,
`next_allowed_at`); Modify `config/config.go` (`GOOGLE_CALENDAR_QPS`, `MICROSOFT_CALENDAR_QPS`, `MAX_REPLICAS`,
`CALENDAR_USER_MIN_INTERVAL` 1s), `repository/oauth_token_repo.go`; Test `pkg/calendar/limit_internal_test.go`

**Interfaces:**
- Produces: `NewLimiter(qps float64, maxReplicas int) *Limiter` (`golang.org/x/time/rate`, `qps/maxReplicas`,
  burst 1) with `Wait(ctx) error`; `type ThrottledError struct{ RetryAfter time.Duration }`; `ErrRevoked`;
  `RetryAfter(h http.Header, now time.Time) (time.Duration, bool)`; `Backoff(attempt int) time.Duration`;
  `type Breaker` (opens after 5 consecutive throttles/5xx within 1 min; half-open after 1 min);
  `OAuthTokenRepository.ReserveCall(ctx, userID, provider string, now time.Time, minInterval time.Duration) (bool,
  error)` (conditional update).

- [ ] **Step 1: Failing tests** `TestLimiterShareNeverExceedsQuota` (10 qps, 5 replicas → 2/s),
  `TestRetryAfterForms` (`"7"` → 7 s; HTTP-date +30 s → ≈30 s; absent → false), `TestBackoffBounds`,
  `TestBreakerOpensAndRecovers`, `TestReserveCallSpacing`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: calendar limits`.

### Task 6.2: Idempotent, throttle-aware providers

**Files:** Modify `pkg/calendar/google.go`, `microsoft.go`, `provider.go`; Test `pkg/calendar/provider_internal_test.go`

**Interfaces:**
- `Event.IdempotencyKey` (task event id). Google create `id` = lowercase base32hex(key), 409 → success (return that
  id); Microsoft `transactionId` = key. Scopes per Global Constraints. 429 / 403 rate-limit → `*ThrottledError`;
  `invalid_grant` / 401 after refresh → `ErrRevoked`. Every call passes `Limiter.Wait` and `Breaker`.

- [ ] **Step 1: Failing tests** `TestGoogleCreateUsesDeterministicID`, `TestGoogleDuplicateIsSuccess`,
  `TestMicrosoftCreateSetsTransactionID`, `TestThrottleMapsRetryAfter`, `TestInvalidGrantIsRevoked`, `TestScopes`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: idempotent providers`.

### Task 6.3: Asynchronous booking of the agreed slot

**Files:** Create `business/calendar_ops.go`; Modify `business/calendar_service.go`, `business/coach_service.go`,
`handlers/coach_handler.go`, `cmd/main.go` (`QUEUE_CALENDAR_OPS_URI`, mem refused in production); Test
`business/integration_test.go`

**Interfaces:**
- Produces: `CalendarService.SuggestSlot(ctx, userID string, minutes int) (*time.Time, error)` (free/busy via the
  limiter; nil when not connected); op `{user_id, goal_id, task_event_id, start, minutes}` on `overdo.calendar.ops`;
  consumer books exactly `start` if free, inside working hours and under 4 events that day; taken → no event,
  `calendar.sync_failed{reason:"slot_taken", next_slot}`, conversation message "That time just filled up — how about
  <next>?" (awaiting `accept_slot`); throttled → error (redelivered after `RetryAfter`/`Backoff`); revoked → mark,
  delete tokens, conversation reconnect offer; success → confirmation via `Messenger` when a conversation exists.
  REST accept response `{"task_event_id","scheduled_at","scheduling":"pending"|"none"}`.

- [ ] **Step 1: Failing tests** `TestAcceptEnqueuesExactSlot`, `TestTakenSlotOffersNext`, `TestDailyEventCap`,
  `TestThrottledOpRedelivers`, `TestRevokedConnection`; update `TestCalendarConnectScheduleCancel` to async.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit `feat: async calendar booking`.

### Task 6.4: Connect a calendar from a conversation

**Files:** Create `migrations/0001/0006_calendar_start_tokens.sql`, `handlers/calendar_browser.go`; Modify
`business/calendar_service.go`, `business/oauth_state.go` (nonce claim), `cmd/main.go` (only `GET /calendar/start`
and `GET /calendar/callback` outside the JWT middleware); Test `handlers/calendar_browser_internal_test.go`

**Interfaces:**
- Produces: `CalendarService.CreateStartLink(ctx, userID string, provider models.CalendarProvider) (string, error)`
  (32 random bytes, stored SHA-256, 10 min, single use); `GET /calendar/start?t=` sets cookie `overdo_cal` (HttpOnly,
  Secure, SameSite=Lax, Path `/overdo/calendar`, 10 min) with a nonce and redirects with a state carrying it;
  `GET /calendar/callback` requires state + matching cookie nonce + unused token (conditional update), exchanges,
  stores, sends "Connected <account> — reply 'disconnect' if that wasn't you." via `Messenger`; the
  `connect_calendar` intent sends the link.

- [ ] **Step 1: Failing tests** `TestStartLinkIsSingleUse`, `TestCallbackRequiresCookieNonce`,
  `TestExpiredStartLink`, `TestConnectedMessageSent`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS. **Step 5:** Commit; open Overdo PR (Part 6).

---

## Part 7 — Platform wiring, scale and rollout

### Task 7.1: Tenancy accounts and grants

**Files:** Create `service-authentication/apps/tenancy/migrations/0001/20261219_01_overdo_conversations.sql`

**Interfaces:**
- Follows `20261010_02_service_settlement.sql` (account + client), `20261011_03_chat_namespace_stawi_grants.sql`
  (grants) and `20261204_04_trustage_billing_audience.sql` (recipient). Fresh xids.
  - `service_overdo` / client `service-overdo` (private_key_jwt): recipients notification's and Trustage's
    resource audiences; grants `notification_send` (and the template-management permission) on
    `service_notification`; `event_ingest`, `workflow_manage`, `workflow_view` on `service_trustage` (as the fintech
    `*_trustage_jobs.sql` migrations grant).
  - `bot_overdo` / client `bot-overdo` (private_key_jwt), in the Stawi tenant and partition: recipients `https://api.stawi.org/chat-drone` and
    notification's audience; grants on `service_chat` (`room_create`, `room_view`, `stawi_room_resolve`,
    `event_send`, `stawi_card_post`) and on `service_notification` (`notification_send`, plus the status-update
    permission integrations hold).
  - Client `trustage`: recipient `https://api.stawi.org/overdo`.
  - The Stawi chat app clients (`Stawi`, `Stawi Development`): recipient `https://api.stawi.org/overdo`.
  - Bump the affected policies' generation.

- [ ] **Step 1:** Write it. **Step 2:** `go test ./apps/tenancy/...` → PASS. **Step 3:** PR, release, bump in GitOps.

### Task 7.2: GitOps

**Files (deployment.manifests):**
- NATS: Overdo joins the platform account (`nats-credentials` in `${ENV}-platform`); stream `svc_overdo`
  (subjects `svc.overdo.>`, workqueue, file) in `shared/platform/queue/stream-limits.yaml`; publish-only users
  `platform.notification-overdo` (publish `svc.overdo.conversation.inbound`, delivered to `${ENV}-communications`)
  and `communications.chat-bot-overdo` (publish the chat integration's inbound subject, delivered to the chat
  drone's namespace) via `scripts/new-nats-user.sh`.
- `domains/notifications/bootstrap/`: routes Job adds, in the Stawi tenant/partition, `overdo-chat` (chat, tx,
  ephemeral, uri = integration queue) and `overdo-in` (chat, rx, ephemeral, uri = Overdo inbound via
  `platform.notification-overdo`).
- Trustage release: `TRUSTAGE_SERVICE_AUTH_HOSTS` and `TRUSTAGE_URL_TRUSTED_HOST_SUFFIXES` include Overdo's
  Service; `requestedAudiencePaths` adds `/overdo`; network policy egress to Overdo; `EVENT_INGEST_RATE_LIMIT`
  raised (sized from the load test) with `VALKEY_CACHE_URL` set so the limit is shared; `TIMER_BATCH_SIZE` and
  replicas sized for the fire rate.
- `domains/notifications/chat-integration-overdo/`: HelmRelease for the integration (client `bot-overdo`), image
  pinned by digest, 2 replicas, HPA.
- `domains/notifications/chat-drone/release.yaml`: `BOT_ROOM_ROUTES=<bot_overdo profile id>=<route URI>`, image bump.
- `domains/platform/overdo/release.yaml`: image bump; `CONVERSATIONS_ENABLED=true`; `NOTIFICATION_SERVICE_URI`,
  `TRUSTAGE_SERVICE_URI`; queue URIs (`QUEUE_CONVERSATION_INBOUND_URI`, `QUEUE_CHECKIN_INGEST_URI`,
  `QUEUE_CALENDAR_OPS_URI`; durable consumers, explicit ack, `consumer_max_ack_pending` 64, inbound `ack_wait` 5m);
  `CONVERSATION_PARTITIONS`; setup Job gets the `oauth2` client too; `oauth2` block for
  `service-overdo`; `JOB_CALLERS=service_trustage`; `MAX_REPLICAS` = HPA max; replicas 2; HPA (CPU 70 %, min 2,
  max 10); PDB minAvailable 1. HTTPRoute adds `/overdo/calendar` → `/calendar`. Network policies: Overdo →
  notification and Trustage; integration → chat drone and notification.

- [ ] **Step 1:** Make the changes. **Step 2:** `make validate && make check` → pass. **Step 3:** PR, `validate`
  green, merge. **Step 4:** Verify: pods Ready; Trustage lists `overdo_checkin` and `overdo_retention`; tapping
  "Overdo" in the app opens the room with the welcome; a reply gets an answer; an accepted task with a time near now
  fires a check-in at that time.

### Task 7.3: Observability and load test

**Files:** Create `apps/default/service/conversation/metrics.go`; `tests/load/` (script publishing inbound
notifications to the inbound subject) with README; alert rules if the repo carries them for platform apps

**Interfaces:**
- Metrics: `overdo_turns_total{path,intent,status}`, `overdo_reply_seconds`, `overdo_inbound_lag_seconds`,
  `overdo_llm_seconds`, `overdo_checkins_total{kind,result}`, `overdo_checkin_ingest_failures_total`,
  `overdo_calendar_ops_total{provider,outcome}`, `overdo_calendar_throttled_total{provider}`,
  `overdo_calendar_breaker_open{provider}`; integration: `chat_integration_sends_total{outcome}`,
  `chat_integration_room_cache_hits_total`.

- [ ] **Step 1:** Failing `TestTurnMetricsRecorded`. **Step 2:** Implement. **Step 3:** Staging load test: 10k
  fast-path turns/min sustained end to end (chat → notification → Overdo → notification → chat), p95 reply < 2 s,
  zero duplicate effects (events vs turns), 100k check-ins due across one hour all fire within 1 min of due (Trustage sized
  per 7.2), and the morning offset keeps the per-minute peak under 2× the hourly average.
  **Step 4:** Commit; record results in the PR.
