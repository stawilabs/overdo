# Overdo in Stawi chat: the coach bot

Status: design, for approval. Date: 2026-12-18.

## 1. Intent

Overdo should simply work for anyone who uses Stawi chat. A person taps one button, gets a private room with the
Overdo coach and does everything there: set a goal, agree the next step, get reminded, report what happened, review.
They never open another app, configure anything or link accounts. Overdo remains a backend; chat is its main interface.

The user asked for:
- minimal change to chat and to Overdo's core;
- scheduling through Trustage wherever scheduling is needed;
- every calendar provider safety rule and app limit respected, always;
- scale to millions of users from day one.

### What a user sees

```
[taps "Coach me" in chat]
Overdo   Hi! What's one goal you want real progress on?
You      Finish my thesis by March
Overdo   Let's start small: outline chapter 2, about 45 min.
         Want me to remind you tomorrow at 9:00?        (or: "Tomorrow 9:00 is free in your calendar. Book it?")
You      yes
  … 9:00 next day, push notification from chat …
Overdo   Your thesis block starts now: outline chapter 2. Tell me how it went.
You      done, 50 min, outline drafted
Overdo   Nice, that's 3 sessions this week. Next: draft section 2.1 (40 min)?
You      can't this week, exams
Overdo   Understood. I'll pause the thesis until Monday. Want a 15-minute version instead?
  … Sunday …
Overdo   Weekly review for your thesis: what went well this week?
```

## 2. Goals, non-goals, anti-goals

Goals
- G1 One-tap start; no account linking (chat profile id == Overdo user id == token `sub`).
- G2 Natural language in, short helpful replies out, mapped onto Overdo's existing actions.
- G3 Proactive check-ins (block starting, how did it go, review due, gone quiet), scheduled by Trustage, inside the
  user's working hours, capped per day, and stoppable with "stop".
- G4 Calendar booking from chat with every provider limit enforced by construction.
- G5 Horizontal scale from day one: stateless replicas, durable queues, no scans, no locks.

Non-goals (this design)
- Group coaching rooms, multiple coaches, voice, attachments.
- Interactive buttons/forms. Services may post only TEXT and FINANCE_CARD today; text replies cover the flow. Allowing
  FORM_REQUEST from services is a later, separate chat change.
- Replacing Overdo's REST API: it stays for app clients; chat is one more channel over the same business layer.

Anti-goals (failure even if it works)
- Nagging: more than the daily cap, messages outside working hours, or ignoring "stop".
- Acting twice on one message (double-logged sessions, duplicate calendar events).
- Any calendar write the user did not explicitly agree to, or any breach of a provider quota or policy.
- A design whose cost grows per user per day without bound (LLM on every trivial reply, full-table scans).
- Overdo trusting anything in chat beyond the sender identity chat authenticated.

## 3. What exists (verified in code)

Chat (stawilabs/chat v1.0.32):
- Bot rooms: `CreateRoom` with `ROOM_TYPE_BOT` by a service principal resolves (or creates) the service's private room
  with one person, keyed `bot:<service profile id>`, the service as owner (`business/personal_rooms.go`, permission
  `stawi_room_resolve` on namespace `service_chat`). Default name "Stawi notices"; the request may set the name.
- Service posting: `SendEvent` from a service principal holding `stawi_card_post` posts TEXT (as MESSAGE) or
  FINANCE_CARD into a personal room it owns (`business/stawi_service_cards.go`). Event ids are client-chosen xids and
  saves are `ON CONFLICT DO NOTHING`, so a retried send with the same id is a no-op.
- Offline push: every room message already reaches offline devices through chat's delivery queues.
- Room facts: the outbox relay calls `RoomEventFactPublisher.Publish` for every delivered event, in outbox order, at
  least once. Today it publishes only when the room's metadata has `stawi.group_id` (`groupOf`), skips ephemeral and
  encrypted events, and carries sender subscription/profile id, payload type and the verbatim payload (≤64 KiB).
- The app sends unencrypted by default (`message_sending_service.dart`, `encrypt = false`), so replies are readable.

Overdo (v0.1.1): REST API, Frame v3, Postgres, event-sourced goals (`events` with per-goal `seq`), coach via an
OpenAI-compatible endpoint (in-cluster gateway, model `stawi-chat`), per-user daily LLM quota, calendar service with an
authenticated OAuth callback, one replica, no queues, no outbound service calls.

Platform:
- Trustage: workflows as JSON in the image, registered on the setup path (`SyncFromFS`, see
  `antinvestor/service-fintech pkg/trustage/sync.go`); a cron schedule runs a step that calls the service and repeats
  while the response says `more`. The `http` connector supports `auth: {mode: service}` (Trustage attaches its own
  token), as already used for opportunities' admin endpoints.
- NATS: one account per domain (communications, platform, ...). A publish-only user (`scripts/new-nats-user.sh`,
  Secret `natsuser-<domain>-<name>`) lets another domain publish one literal subject into the domain's stream, with the
  JetStream ack returned (used today for the WhatsApp and email routes).

## 4. Approaches considered

1. **Coach bot over chat's bot rooms (chosen).** Overdo posts with existing chat permissions; chat makes one small
   change so messages in a service's bot room are routed to that service's queue. Overdo adds a chat channel module.
   Scales by adding Overdo replicas; chat's delivery path is already sharded.
2. **Overdo as a full chat client** over the gateway's bidirectional stream. No chat server change, but one long-lived
   connection carries every conversation (a choke point, hard to shard), and the gateway's impersonation guard (H2)
   is built to refuse exactly this kind of service sign-in.
3. **Notification service only** (email/SMS/WhatsApp reminders with links to a web app). No chat change, but one-way,
   paid per message at scale, and not a conversation.

The user chose approach 1 and asked that it scale to millions from day one.

## 5. Architecture

```
            chat app (person)                                   Trustage
                 │  text in bot room                               │ cron (http, service auth)
                 ▼                                                 ▼
   chat drone ── outbox relay ── bot-room route ──► NATS PLATFORM stream svc_overdo
        ▲                                               │ subject svc.overdo.chat.inbound
        │ SendEvent (TEXT, service token)               ▼
        │                                   ┌────────── Overdo (N replicas) ──────────┐
        │                                   │ chat channel: inbound consumer          │
        └───────────────────────────────────┤   → interpreter (fast path / LLM)       │
                                            │   → existing business services          │
                                            │   → reply composer → chat client        │
                                            │ nudges: job endpoint (Trustage)         │
                                            │ calendar: ops consumer (rate-limited)   │──► Google / Microsoft
                                            └──────────────── Postgres ───────────────┘
```

### 5.1 Chat change (the only server change in chat)

Route bot-room events to the owning service. In `RoomEventFactPublisher` (or a sibling publisher driven by the same
relay call):

- If the room is `ROOM_TYPE_BOT`, take the owner's profile id from the room key (`bot:<profile id>`).
- Skip events sent by the owner itself (the bot's own posts), ephemeral and encrypted events (as today).
- Look the owner up in a new config map `BOT_ROOM_ROUTES` (`<service profile id>=<queue URI>`, comma-separated). No
  entry: publish nothing. Each route gets its own registered publisher at start.
- Publish the existing `RoomEventPublishedFact` JSON (group_id empty), same ordering and at-least-once semantics.
- `validateDeployedQueues` refuses `mem://` route URIs in staging/production, like the other queues.

Size: one gate, one config field, a publisher per route, tests. No API or client change in chat's server.

Chat app (client) change: one entry point, "Coach me" (menu or new-chat sheet), that calls Overdo
`POST /overdo/api/v1/chat/start` with the user's token and then opens the returned room id. Bot rooms already render
(`room_type_wire.dart`). **Builder must verify** a member can send TEXT in a bot room (server authz and composer UI);
if either refuses, allowing it for the person member is part of this change.

### 5.2 Wiring and identity

- Tenancy: a new service account and Hydra client `service-overdo` (private_key_jwt, like `service-billing`) whose
  recipients include chat's audience; Keto grants `stawi_room_resolve` and `stawi_card_post` on `service_chat`.
  Trustage's client gains the recipient `https://${API_HOST}/overdo`.
- Overdo calls chat with a Frame/common Connect client built once with a client-level timeout and the service token
  (colony chart `oauth2` block, as billing does).
- NATS: Overdo joins the PLATFORM account (`nats-credentials` in `${ENV}-platform`). Stream `svc_overdo`, subjects
  `svc.overdo.>`, workqueue retention, file storage, an entry in `stream-limits.yaml`. A publish-only user
  `platform.chat-overdo` (publish `svc.overdo.chat.inbound`) is given to chat (communications) as its route URI.
- Identity: the fact's `profile_id` is the person chat authenticated. Overdo accepts a fact only if the room is the
  person's Overdo bot room recorded in `chat_channels` (room id and user id both match); otherwise it drops it. The
  NATS subject is writable only by chat's publish-only user, so the stream itself is the trust boundary.

### 5.3 Overdo modules

Core business services keep their behaviour; they gain three small, additive changes, all needed so REST and chat
behave the same:
- **Agreed time.** `AcceptProposal` takes an optional `scheduled_at`; it is stored in the `task.accepted` payload.
  The coach suggests it (5.4: first free calendar slot, or the start of the user's next working window without a
  calendar) and the user's "yes" accepts that exact time; a user may also name a time ("tomorrow 7am").
- **Observer hook.** `GoalService`, `CoachService` and `ReviewService` call an optional `ActivityObserver` after each
  successful append (goal created, task accepted, session logged, blocked, review submitted, goal status changed).
  The nudge planner (5.5) is that observer, so activity through the REST API creates and cancels nudges exactly like
  activity in chat.
- **Idempotency key** on appends (5.6).

New package `apps/default/service/chat` (names are suggestions):

- `channel` — `Start(userID)`: resolve the bot room (`CreateRoom` BOT, name "Overdo coach"), upsert `chat_channels`,
  send the welcome. Idempotent: an existing active channel returns its room.
- `inbound` — Frame queue subscriber on `svc.overdo.chat.inbound`. Per message:
  1. Parse the fact; verify sender/room against `chat_channels` (drop otherwise, ack).
  2. Insert `chat_turns(chat_event_id)` (unique). Already present and `replied`: ack. Present and `applied`: go to 5.
  3. Per-user inbound rate limit (e.g. 20 messages / 10 min, counted from `chat_turns`): over the limit → one
     "slow down" reply per window, then ack and drop.
  4. Interpret (5.4) and apply via existing business services with `idempotency_key = chat_event_id` (5.6). Store
     outcome, reply text and a pre-generated reply xid in the turn row; status `applied`.
  5. Send the reply with that xid (idempotent in chat); status `replied`; ack.
  Errors before `applied` return an error (redelivered with backoff); chat being down after `applied` also redelivers,
  and step 2 resumes at 5. No step holds a transaction across a network call.
- `interpreter` — turns text + conversation state into one intent (5.4).
- `composer` — templates for every reply; uses the coach's existing outputs (proposal, rationale, encouragement,
  review improvement) as content. No second LLM call just to phrase a reply.
- `nudges` — creates nudge rows when domain events happen and delivers due nudges when Trustage calls (5.5).
- `chatclient` — thin wrapper over chat's generated Connect client: `ResolveBotRoom`, `SendText(roomID, xid, text)`.

### 5.4 Conversation and interpretation

State per user (`conversation_state`, optimistic `version`): focus goal, what the coach is waiting for
(`none | goal_title | accept | session_report | review_q1..q3 | when`), the last N (=8) turns for context.

Interpretation, cheapest first:
1. **Fast path (no LLM):** exact/fuzzy small vocabulary in the user's language: yes/no/ok/skip, done (+ optional
   minutes), stop/pause/resume, help, a bare number while awaiting minutes. Covers most replies to a question.
2. **LLM path:** one JSON-mode call to the configured OpenAI-compatible model with a closed intent schema:
   `create_goal{title,description}`, `accept`, `reject{reason}`, `log_session{minutes,notes,completed}`,
   `blocked{reason,category}`, `propose`, `encourage`, `review_answer{field,text}`, `status`, `pause{until}`,
   `resume`, `connect_calendar`, `disconnect_calendar`, `set_preferences{timezone,hours,days}`, `smalltalk`,
   `unclear{question}`, plus `goal_ref` (title fragment) and `confidence`. Low confidence or `unclear` → ask the
   question; never act on a guess that writes data.
3. Each intent maps to exactly one existing business call (`GoalService`, `CoachService`, `ReviewService`,
   `PreferencesService`, `CalendarService`) under the user's identity; LLM-backed coach calls keep the existing
   metering and daily quota. When the model is unavailable the turn replies "I couldn't think that through just now,
   try again in a minute" and is applied as `deferred` (no redelivery storm).

Multiple goals: `goal_ref` matches titles; otherwise the focus goal; ambiguity → ask which.

Pause and stop:
- "pause <goal> until X" sets the goal's existing `paused` status and creates a `resume_goal` nudge due at X; when
  delivered, it resumes the goal and tells the user. No new workflow: the nudge job delivers it.
- "stop" silences all proactive messages (`chat_channels.status = paused`, no end date) until "resume"; the coach
  still answers anything the user writes. "pause messages until X" sets `paused_until`.

Timezone and hours, without setup:
- `POST /api/v1/chat/start` accepts an optional IANA `timezone`; the chat app sends the device's. If none is known,
  the welcome asks once ("Where are you? I'll keep reminders to your daytime") and the answer sets preferences.
- Calendar booking uses the user's working hours and days (default 09:00–17:00, Mon–Fri). Proactive messages use a
  separate, wider **message window**: 08:00–20:00 local, every day, so weekend reviews still arrive.

### 5.5 Proactive check-ins (Trustage)

Nudge rows are created by Overdo when something happens, never by scanning users:

| Trigger (in Overdo) | Nudge | Due |
|---|---|---|
| Proposal accepted (`scheduled_at`, from a booked slot or the agreed time) | `block_start` | `scheduled_at` |
| `block_start` sent | `block_followup` ("how did it go?") | block end + 30 min, cancelled if a session is logged |
| Goal created / review submitted | `review_due` | next review per the user's cadence |
| Any activity on a goal | `stalled_checkin` | last activity + 3 days (rescheduled on each activity) |
| Goal paused until X | `resume_goal` | X |
| User says "pause messages until X" | (all) | suppressed until X |

Table `nudges(id, user_id, goal_id, kind, due_at, status, claimed_until, chat_event_id, slot_key)`, unique
`(user_id, goal_id, kind, slot_key)`, index `(status, due_at)`. Rescheduling replaces the pending row (upsert).

Delivery: one Trustage workflow `overdo_deliver_nudges`, cron every 5 minutes, `http` step
`POST ${SERVICE_ENDPOINT}/internal/jobs/nudges {"batch_size": 200}` with `auth: {mode: service}`, repeated while
`more`. Overdo:
1. Claims up to `batch_size` due rows (select ids `status='pending' AND due_at <= now() ORDER BY due_at LIMIT n`,
   then `UPDATE … SET status='claimed', claimed_until=now()+5m WHERE id IN … AND status='pending'`; rows whose claim
   expired are claimable again). No locks.
2. For each: still relevant (task open, goal active, channel active)? inside the message window (5.4) in the
   user's timezone (`block_start` and `resume_goal` are exempt: they fire at the time the user agreed)? under the daily proactive cap (3/day, counted from `nudges` sent today)? Otherwise reschedule to the next
   allowed window or mark `skipped`.
3. Sends with the stored xid; marks `sent`. Returns `{"processed":k,"more":claimed==batch_size}`.

Jitter: due times are spread by a deterministic per-user offset (0–4 min) so 09:00 does not arrive as one spike.

Retention: workflow `overdo_retention`, daily, `POST /internal/jobs/retention {"batch_size":1000}` repeated while
`more`: deletes `chat_turns` older than 30 days and finished `nudges` older than 30 days in batches.

The job routes accept only tokens whose `service_name` is `service_trustage` (config `JOB_CALLERS`); user tokens get
403. Workflows are registered in Overdo's setup Job (`svc.Setup().RegisterFunc("workflows", …)` with
`SyncFromFS`), never at runtime.

### 5.6 Exactly-once effects on top of at-least-once delivery

- `events` gains a nullable `idempotency_key` with a unique index on `(goal_id, idempotency_key)`. One turn can append
  several events to a goal (a completed session writes 2, a review 3, an accept with booking 2), so the key is
  `<chat_event_id>:<event type>[:<n>]`, built in the append helper from the turn key the business call receives.
  Before writing, the business call checks whether the turn's first key exists; if so it returns the stored outcome
  without writing (the turn was already applied). A unique violation on a later key is treated the same way. REST
  callers are unchanged (no key).
- Replies and nudges use xids generated and stored before sending; chat ignores repeats.
- Calendar writes use provider idempotency (5.7).

### 5.7 Calendar: limits and safety, by construction

Booking moves off the request path into Overdo's own queue (`svc.overdo.calendar.ops`), consumed with bounded
concurrency. Proposing reads free/busy (also through the limiter) to suggest a slot; accepting enqueues the booking of
exactly that slot and returns at once. If the slot was taken in between, the op books nothing and the coach offers
the next free slot ("9:00 just filled up; 10:30?"); it never books a different time without a new yes. The result is
posted in the user's chat room when they have one; the REST accept response carries `scheduling: "pending"` and REST
clients read the outcome from `GET /api/v1/calendar/upcoming` (a contract change, acceptable: no app ships yet).

Provider limits (configurable, set below published quotas with margin):
- **Global per provider:** each replica runs a token bucket of `PROVIDER_QPS / MAX_REPLICAS`, where `MAX_REPLICAS`
  is the HPA maximum (same value, one source in the chart values). The sum across replicas can never exceed the
  project quota, with no shared state.
- **Per user:** `calendar_connections.next_allowed_at` is advanced with a conditional update before each call
  (`WHERE next_allowed_at <= now()`); a lost race reschedules the op. Default ≥1 s between a user's calls.
- **Provider signals:** Google 403 `rateLimitExceeded`/`userRateLimitExceeded` and 429, Microsoft 429/503: honour
  `Retry-After` when present, else exponential backoff with full jitter (base 2 s, cap 5 min); the op is redelivered
  with that delay. A per-provider circuit breaker opens after sustained throttling or 5xx and pauses that provider's
  consumer; chat replies say the calendar is busy and the task stays accepted.
- **Revocation:** `invalid_grant` / 401 after refresh → connection `revoked`, tokens deleted, user told in chat with a
  reconnect offer. Never retried.

Safety rules:
- Write only after an explicit "yes" to a specific slot; never more than 4 Overdo events per user per day; only inside
  the user's working hours; never edit or delete events Overdo did not create (tracked by `calendar_entries`).
- Idempotent creates: Google uses a client-supplied event `id` derived from the task event id (base32hex); Microsoft
  uses `transactionId`. A redelivered create is a no-op on the provider.
- Minimal scopes: Google `calendar.events` and `calendar.freebusy` (replace `calendar.readonly`); Microsoft
  `Calendars.ReadWrite offline_access`. Tokens encrypted at rest (as in v0.1.1).
- App limits: Google requires OAuth app verification for these sensitive scopes before more than 100 users can
  connect; Microsoft multi-tenant apps need publisher verification. Launch calendar for testers first; general
  availability waits for verification (operational prerequisite, see 8).

Connecting from chat: the bot sends a one-time link `https://${API_HOST}/overdo/calendar/start?t=<token>` (token:
random, single-use, 10 minutes, bound to the user, stored hashed). Opening it sets an HttpOnly, Secure,
SameSite=Lax cookie with a nonce and redirects to the provider with a state that carries the same nonce. The
provider redirects to `/overdo/calendar/callback`, which requires the signed state, the matching cookie nonce and an
unused token, then exchanges the code and posts "Connected <account> — reply 'disconnect' if that wasn't you" in the
user's bot room. The authenticated `POST /api/v1/calendar/callback` stays for app clients. Residual risk: a user who
forwards their own start link to someone who then consents; the link is single-use, short-lived, delivered only in
the owner's private room, and the confirmation names the account (call by the designer; see 9).

### 5.8 Scale from day one

- Overdo: ≥2 replicas, HPA on CPU and queue lag (max replicas fixed in values, used by 5.7), PDB, stateless.
- Inbound: one durable JetStream consumer shared by all replicas (queue group); `max_ack_pending` bounds in-flight
  work per replica. Correctness under parallelism comes from the unique turn row, the idempotency key and the
  optimistic `conversation_state.version` (conflict → error → redelivery), not from ordering or locks.
- LLM: fast path first; global concurrency limit per replica; per-user daily quota (existing; default lowered to 30
  for chat); model and base URL are configuration, so heavy load can move to a larger pool or hosted model.
- Database: every hot query is indexed (`chat_channels(user_id)`, `chat_turns(chat_event_id)`,
  `nudges(status,due_at)`, `events(goal_id,seq)`); no full scans; retention job keeps transient tables bounded.
  Events table growth: archive plan out of scope, tracked.
- Chat: Overdo's traffic rides chat's existing sharded delivery; the route publisher is one more publish per bot
  message.
- Stream: one subject is ample (JetStream handles far more than expected load); if ever needed, the subject can be
  split by room hash with one consumer group each, without client change.

### 5.9 Observability

Metrics: inbound lag and age, turns by intent and path (fast/LLM), unclear rate, reply latency, LLM latency/errors,
nudges created/sent/skipped by reason, daily-cap hits, calendar ops by outcome, throttles, Retry-After waits, breaker
state, revoked connections. Logs carry user id, goal id, chat event id; never message text at info level.

## 6. Data model changes (Overdo migrations)

- `chat_channels(user_id unique, room_id unique, status active|paused, paused_until, created_at, …)`
- `chat_turns(chat_event_id unique, user_id, status received|applied|replied|dropped|deferred, intent, reply_xid,
  reply_text, created_at)` index `(user_id, created_at)`
- `conversation_state(user_id unique, focus_goal_id, awaiting, turns jsonb, version, updated_at)`
- `nudges(...)` as in 5.5
- `calendar_connections`: add `status`, `next_allowed_at`; `calendar_start_tokens(token_hash unique, user_id,
  provider, expires_at, used_at)`
- `events`: add `idempotency_key` + unique `(goal_id, idempotency_key)` where not null

All models embed Frame's BaseModel; repositories use BaseRepository; portable GORM only.

## 7. API changes (Overdo)

- `POST /api/v1/chat/start` (user token) → `{room_id}`
- `POST /internal/jobs/nudges`, `POST /internal/jobs/retention` (Trustage only)
- `GET /calendar/start?t=…`, `GET /calendar/callback` (browser flow, 5.7); routed on the HTTPRoute
- Existing REST routes unchanged. Calendar accept returns `scheduling: pending` and posts the result.

## 8. Delivery plan (phases)

1. Chat route + Overdo inbound/outbound + interpreter + core intents + `chat/start` + idempotency key. Feature flag
   `CHAT_CHANNEL_ENABLED`. Tenancy client and grants, NATS stream and publish-only user, chat app entry point.
2. Nudges + Trustage workflows + retention + job auth.
3. Calendar from chat: async ops queue, limits, browser connect flow, scope change. Google/Microsoft app verification
   in parallel (operational, owned by the user).
4. Scale hardening: HPA on lag, load test (target: 10k turns/min sustained with the fast path), dashboards and alerts.

## 9. Decisions made by the designer (open to correction)

- Text-only interaction in v1; forms/buttons later.
- Replies composed from templates plus existing coach outputs; one LLM call per non-trivial turn at most.
- Daily proactive cap 3, stalled check-in after 3 days, follow-up 30 min after a block, nudges only in working hours.
- Calendar connect from chat uses the start-link + cookie flow; no email match against profile contacts (work
  calendars often use another email).
- Overdo joins the PLATFORM NATS account; chat publishes through a publish-only user.
- Chat app gets a single "Coach me" entry; no service directory. It sends the device timezone with `chat/start`.
- Core services gain three additive changes (agreed time, activity observer, idempotency key) so REST and chat behave
  the same; their existing behaviour is unchanged.
- The coach suggests the time; a taken slot means a new offer, never a silent move.
- Message window 08:00–20:00 every day for check-ins; working hours only govern calendar booking.
- "pause <goal> until X" uses the goal's paused status plus a `resume_goal` nudge; "stop" silences check-ins until
  "resume".
- Async calendar outcomes are posted to chat when the user has a room; REST clients poll `calendar/upcoming`.

## 10. Left to the builder

- Exact intent vocabulary and templates (English first; structure for translation).
- HPA thresholds, `max_ack_pending`, bucket sizes (from current Google/Microsoft published quotas).
- Verify a person can post in a bot room (server and composer); add if not (5.1).
- Generated Connect client import for chat (buf module `stawi/chat`) and its auth options.
