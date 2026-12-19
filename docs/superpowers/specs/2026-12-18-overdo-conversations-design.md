# Overdo as a conversational coach over the notification service

Status: design, revision 2.1 (direction approved; coherence review folded in). Date: 2026-12-18.

Revision 2 replaces revision 1's direct chat calls with the notification service, so any channel works. It also
replaces the five-minute check-in sweep with event-driven Trustage timers.

## 1. Intent

Overdo should simply work wherever a person already talks. In Stawi chat, they tap **"Overdo"** and get a private
room named "Overdo". There they set a goal, agree the next step, get reminded, report what happened and review. They
never open another app, configure anything or link accounts.

Overdo talks only through the notification service. So the same conversation can run on any channel notification
can carry, without Overdo changing: chat now, and WhatsApp, SMS or email once those integrations route replies.

The user asked for:
- minimal change to chat and Overdo's core, with Overdo using the notification service for messaging;
- scheduling through Trustage, event-driven, so nothing wakes up periodically to look for work;
- every calendar provider limit and safety rule respected, always;
- ultra scalability and coherence from day one.

### What a user sees

```
[taps "Overdo" in chat]
Overdo   Hi! I'm Overdo. What's one goal you want real progress on?
You      Finish my thesis by March
Overdo   Let's start small: outline chapter 2, about 45 min.
         Tomorrow 9:00 works — shall I hold it?      (with a calendar: "Tomorrow 9:00 is free. Book it?")
You      yes
  … 9:00 next day (a Trustage timer fires; chat pushes the message) …
Overdo   Your thesis block starts now: outline chapter 2. Tell me how it went.
You      done, 50 min, outline drafted
Overdo   Nice — 3 sessions this week. Next: draft section 2.1 (40 min)?
You      pause the thesis until Monday, exams
Overdo   Paused until Monday. Good luck with the exams.
```

## 2. Goals, non-goals, anti-goals

Goals
- **G1 One tap to start**, with no account linking. Notification and chat identify people by profile id, which is
  Overdo's user id (the token `sub`).
- **G2 Channel independence:** Overdo sends and receives only through the notification service.
- **G3 Natural language** in, short replies out, mapped onto Overdo's existing actions.
- **G4 Event-driven check-ins:** each one is a Trustage timer created when something happens. Nothing polls.
- **G5 Calendar booking** within every provider limit, by construction.
- **G6 Horizontal scale** from day one in every hop: chat, notification, Overdo and Trustage.

Non-goals (this design)
- Making WhatsApp, SMS or email replies reach Overdo. Outbound on those channels works through notification's
  existing routing, but their integrations still need a per-route inbound target, which is a later notification
  change. Chat is the launch channel, end to end.
- Buttons or forms, group coaching, voice and attachments.

Anti-goals
- Any periodic sweep over users or check-ins.
- Nagging: going past the daily cap, writing outside the message window, or continuing after "stop".
- Acting twice on one message, creating duplicate calendar events, or breaching any provider quota.
- Coupling Overdo to a channel: no chat client, room ids or channel APIs in Overdo.
- Trusting anything beyond the sender identity the channel authenticated.

## 3. What exists (verified in code)

### Chat (`stawilabs/chat`)
- **Bot rooms.** A service principal's `CreateRoom` with `ROOM_TYPE_BOT` resolves its private room with one person
  (key `bot:<service profile id>:<person profile id>`, `chat/apps/default/service/models/models.go:43`). This needs `stawi_room_resolve`, `room_create` and `room_view` on `service_chat`.
  `SendEvent` posts TEXT into the room and needs `event_send` and `stawi_card_post`. Event ids are client-chosen
  xids and saves are `ON CONFLICT DO NOTHING`, so a retried send is a no-op.
- **Room facts.** The outbox relay calls `RoomEventFactPublisher.Publish` for every delivered event, in order, at
  least once. Today it publishes only for rooms tagged `stawi.group_id`. Facts carry the authenticated sender's
  profile id and the verbatim payload (up to 64 KiB). Encrypted and ephemeral events are skipped.
- The app sends unencrypted by default, and offline devices get pushes.

### Notification (`antinvestor/service-notification`)
- **Send.** `Send` queues outbound notifications to a recipient (`ContactLink`, by profile or contact). The content
  is rendered from a template or given pre-rendered in `data`; `auto_release` delivers at once. A notification with
  a `route_id` uses that route. Otherwise notification picks a route by mode, channel type and partition, with
  fallback between channels.
- **Routes.** The `routes` table has `route_type`, `mode` (tx, rx or trx) and `uri` (a queue URI). Integrations
  (whatsapp, emailsmtp, africastalking, smpp) consume their route's queue and report status with `StatusUpdate`;
  setting `fallback_channel` asks notification to retry on another channel.
- **Inbound.** An integration calls `Receive` with a deterministic id, the sender in `source`, the channel `type`,
  the text in `data`, and a `route_id`. Notification resolves the profile. When `route_id` is set, it publishes the
  notification (public proto encoding plus tenancy and route headers) to that route's `uri`.
- **Provisioning.** Routes are created by GitOps bootstrap Jobs
  (`domains/notifications/bootstrap/notification-routes.yaml`, `whatsapp-routes.yaml`).

### Trustage (`antinvestor/service-trustage`)
- **Triggered workflows.** A workflow's `triggers` (`event_type`, optional `filter` and `key`) start one instance per
  ingested event: `EventService.IngestEvent{event_type, source, idempotency_key, payload}`, which needs permission
  `event_ingest`.
- **Steps.** `delay` steps wait durably (`"until": "timestamp(payload.due_at)"`). `call` steps use `connect.call` or
  `http`, with `auth: {mode: service}`. Each step has its own retries.
- **Precedent.** `chain_timer` creates one instance per due item, waits, calls once, and the service reschedules by
  ingesting a new event: "nothing polls".
- Cron schedules exist too. This design uses one only for daily retention.

### Overdo (v0.1.1)
REST API on Frame v3 and Postgres, with event-sourced goals (`events`, per-goal `seq`), an OpenAI-compatible coach, a
per-user LLM quota, and calendar sync with an authenticated callback. One replica, no queues.

### Platform NATS
One account per domain. A publish-only user (`scripts/new-nats-user.sh`) lets another domain publish one literal
subject into a domain's stream, with the JetStream ack returned.

## 4. Approaches considered

### Messaging
1. **Overdo talks to notification, and chat becomes a notification channel (chosen).** Overdo depends only on
   notification. Chat gains a bot-room forwarding hook, and notification gains a chat integration alongside the
   WhatsApp one. New channels plug in at notification without touching Overdo.
2. **Overdo talks to chat directly (revision 1).** Fewer hops, but Overdo is tied to chat, and every future channel
   would be a new Overdo integration. Rejected by the user.
3. **Notification without chat.** One-way, paid per message at scale, and not the conversation the user wants.

### Check-in scheduling
1. **One Trustage timer per check-in, created by an event (chosen).** Cost grows with check-ins, not with users or
   time. Rescheduling creates a new timer, and stale timers fire and do nothing.
2. **A cron sweep every five minutes (revision 1).** It polls regardless of activity. Rejected by the user.

## 5. Architecture

```
 person ── chat app ── chat drone ──(bot-room route, NATS)──► notification chat integration (overdo identity)
                          ▲                                            │ Receive(route_id = overdo-in)
                          │ SendEvent TEXT                             ▼
                          └──────────── chat integration ◄── notification core ──(route overdo-in, NATS)──┐
                                       (tx route overdo-chat)        ▲ Send(route overdo-chat)              │
                                                                     │                                      ▼
                                                   Overdo (N replicas): inbound worker → interpreter → business
                                                   services → reply via Send │ check-in planner → Trustage
                                                   IngestEvent │ calendar ops queue (rate-limited) → providers
                                                                     ▲
                                  Trustage: overdo_checkin (trigger → delay until due_at → POST /internal/checkins/fire)
```

### 5.1 Chat: forward bot-room messages (one small server change, one app entry)

**Server change**
- A new config, `BOT_ROOM_ROUTES` (`<bot profile id>=<queue URI>`, comma-separated). For a `ROOM_TYPE_BOT` room whose
  owner has a route, the relay publishes the existing `RoomEventPublishedFact` JSON (with an empty group id) to that
  route.
- Events sent by the owner, ephemeral events and encrypted events are skipped. A room with no route publishes
  nothing. Route URIs are refused as `mem://` in staging and production. Group rooms behave as before.
- The route for the Overdo bot identity points at the chat integration's inbound subject (5.2).
- The owner is the middle field of the room key (`bot:<owner>:<person>`); the route lookup uses it.
- **Builder verifies** that a person can send TEXT in a bot room (server permissions and the app's composer). If not,
  allowing it for the person member is part of this change.

**App entry**
- An **"Overdo"** entry. If the person already has a bot room whose owner is Overdo's bot profile id (app config
  `OVERDO_BOT_PROFILE_ID`, never matched by name), the app opens it.
- The chat app's sign-in client gains the recipient `https://api.stawi.org/overdo`, and the app requests that audience
  for this call, so Overdo accepts its token.
- Otherwise the app calls Overdo `POST /api/v1/conversations/start {"timezone": <device IANA>, "channel": "chat"}`.
  The welcome message creates the room, normally within a second; the app shows "Starting Overdo…" and opens the
  room when it arrives by sync.

### 5.1a Tenancy: one coherent partition per app

Overdo's rows are tenant-scoped, and REST requests take their tenancy from the user's token. Conversations must land
in the same tenancy, or goals made over REST and in conversation would not see each other.
- The Stawi chat app's client lives in tenant `9bsv0s0hijjg02z5lbjg`, partition `9bsv0s0hijjg02qk7l1g` (tenancy
  greenfield seed). Both routes are created in that tenant and partition. Overdo's bot identity (`bot_overdo`) is an
  internal account in the platform's root partition, the only kind of account the platform allows here, like those of
  the other integrations. Its grants cover the Stawi partition only, but its token is more powerful than one of that
  partition's own accounts would be. So
  bot rooms sit beside the person's other rooms and every inbound notification carries that tenancy in its headers.
- Overdo runs each turn under claims built from those tenancy headers plus the sender's profile id as subject. It
  accepts only tenancies listed in `CONVERSATION_PARTITIONS` (launch: the Stawi partition) and drops others.
- Check-in fires and ingests use the tenancy stored on the check-in row, never the Trustage token's.
- Another app later gets its own bot identity and routes in its own partition: the per-identity model of 5.2.

### 5.2 Notification: chat integration

A new app, `apps/integrations/chat`, in service-notification. There is one deployment per sender identity. At launch
that's Overdo, with service account `bot_overdo` and client `bot-overdo`. Each deployment is configured with its tx
route id (`overdo-chat`), its inbound route id (`overdo-in`) and the bot-room route subject it consumes.

**Outbound** (consumes the `overdo-chat` route queue)
1. Take the recipient profile id from the notification and resolve the bot room (`CreateRoom` BOT, name "Overdo").
   Resolution is idempotent. Results are cached per replica (LRU, profile → room id); a send that fails with
   not-found evicts the entry and resolves again.
2. `SendEvent` one TEXT MESSAGE. The event id is derived deterministically from the notification id (in xid form), so
   a redelivered notification posts once.
3. `StatusUpdate` delivered or failed. Resolving creates a room for any existing profile, so chat cannot detect
   "no app installed"; there is no automatic fallback. Overdo picks the channel (the one the person last wrote on).

**Inbound** (consumes the bot-room route subject from 5.1)
- For each TEXT message, build `Notification{id: DeterministicID("chat", chat_event_id), source: {profile_id}, type:
  "chat", data: text, route_id: "overdo-in"}` and call `Receive`. (Notification does not carry `extras` through to consumers; Overdo
  needs only the profile id, text and the deterministic id, which is per chat event.) Other payload
  types are ignored.
- **Builder verifies** that `Receive` accepts a source with only a profile id, and route type "chat" (`route_type` is
  varchar(10)). If not, the minimal change in notification core is part of this work.

**Routes** (a GitOps bootstrap Job, like `whatsapp-routes.yaml`)
- `overdo-chat`: type `chat`, mode `tx`, uri = the chat integration's queue.
- `overdo-in`: type `chat`, mode `rx`, uri = Overdo's inbound queue, through a publish-only user. Never type `any`:
  inbound routing without a route id matches `any` routes too, so an `any` route would capture other apps' traffic.

### 5.3 Overdo core: three additive changes

Existing behaviour is unchanged. These three changes make the REST API and conversations behave the same:
- **Agreed time.** `AcceptProposal` takes an optional `scheduled_at`, stored in `task.accepted`. The coach suggests
  the time (the first free calendar slot, or the start of the next working window), and "yes" accepts exactly that
  time.
- **Activity observer.** A decorator on `EventRepository.Append` calls an `ActivityObserver` after each successful
  append. The check-in planner (5.6) is that observer, so REST activity also plans and cancels check-ins.
- **Idempotency key.** Appends made under a turn key happen exactly once (5.7).

### 5.4 Overdo conversation module

Package `apps/default/service/conversation`. Overdo has no chat-specific code.

**`messenger`:** `Send(ctx, userID, messageID, text)` calls notification `Send` with:
- recipient profile = user id;
- the route for the user's channel (`CHANNEL_ROUTES`; at launch `chat=overdo-chat`);
- `data` = text, and `auto_release`;
- id = `messageID`, pre-generated and stored so a retry reuses it.

**Builder verifies** that notification treats a repeated id as the same notification. If it doesn't, the module
records the notification id it got back and never re-sends a stored message.

**`start`:** `POST /api/v1/conversations/start {timezone?, channel?}` (user token).
- Upserts `conversations` (channel defaults to "chat").
- Sets the timezone preference when it's valid and not already set.
- Sends the welcome once.
- Returns `{"status":"started"}`, and is idempotent.

**`inbound`:** a Frame queue subscriber on Overdo's inbound queue. Each message is a notification (proto) carrying
the profile id, channel type, text and message id. For each message:
1. Accept only `out_bound = false` with a profile id. An unknown profile is acked and dropped.
2. Insert `turns(message_id)` (unique) with a lease (`leased_until = now + 3 min`). If the turn is `replied`, ack.
   If it's `applied`, skip to step 5. If it's `received` with an unexpired lease (another replica is on it), return
   an error so the message comes back after the lease; an expired lease is taken over with a conditional update.
   The inbound consumer's `ack_wait` is 5 minutes, longer than the worst turn (two LLM calls with retries).
3. Apply the per-user inbound limit (20 messages per 10 minutes, counted from `turns`). Over the limit, send one
   "You're sending a lot — give me a moment." per window and ack.
4. Claim the person (a conditional update with an expiry, not a lock), so one message of theirs is handled at a time
   and waiting messages go in arrival order (`turns.seq`). Then interpret the message (5.5) and apply it through the
   business services with `WithTurnKey(ctx, message_id, started_at)`. The queue itself stays unordered and shared.
   Store the intent, reply text and a pre-generated reply id, and set status `applied`. The user's channel becomes
   the channel they wrote on.
5. `messenger.Send` the reply, set `replied`, and ack.

Errors before `applied`, or a failed send, return an error so the message is redelivered with backoff. No
transaction spans a network call.

**`interpreter` and `compose`:** see 5.5.

### 5.5 Interpretation

State per user lives in `conversation_state` with an optimistic `version`: the focus goal, what the coach is waiting
for, and the last 8 turns.

Interpretation goes cheapest first:
1. **Fast path, no LLM:** yes/no/ok/skip, done (with optional minutes), a bare number when the coach is waiting for
   minutes, and stop/resume/help.
2. **Otherwise one JSON-mode call** to the configured model, with a closed intent set: `create_goal`, `accept`,
   `reject`, `log_session`, `blocked`, `propose`, `encourage`, `review_answer`, `status`, `pause{goal_ref?, until?}`,
   `resume`, `stop`, `connect_calendar`, `disconnect_calendar`, `set_preferences`, `set_timezone`, `set_channel`,
   `complete_goal`, `abandon_goal`, `smalltalk` and `unclear{question}`, plus `goal_ref` and `confidence`. Any write below confidence 0.6 becomes a
   question instead.
3. **Each intent maps to a fixed sequence of business calls** under the user's identity (usually one;
   `create_goal` is create then propose). Every LLM call, the interpreter included, is
   counted in `llm_usage(user_id, day, calls)` with a conditional increment (`calls < quota`), replacing the count
   of metered events; the quota is per config (`LLM_DAILY_CALLS_PER_USER`, 30 when conversations are on). If the model is down, the reply is "I couldn't think that
   through just now — try again in a minute.", the turn is marked `deferred`, and the message is acked.
   - `accept` may carry another time ("yes, but at 3pm"). A time that is unreadable, past or ambiguous gets a question,
     and nothing is accepted. The proposed time is never confirmed when the person named another one.
   - `complete_goal` needs a plain statement that the goal itself is done. `abandon_goal` is asked once, then applied.
4. **Replies come from templates** filled with the coach's outputs (proposal, rationale, encouragement, review
   improvement). There's no extra LLM call just to phrase them.

**Pause and stop**
- "pause <goal> until X" sets the goal's `paused` status and schedules a `resume_goal` check-in at X.
- "stop" silences check-ins (`conversations.status = stopped`) until "resume". It works over the message limit too.
- "pause messages until X" sets `paused_until`.
- The coach always answers what the user writes.

**Timezone and hours**
- The app sends the device timezone at start. Without one, the welcome asks once.
- Calendar booking uses working hours and days (default 09:00–17:00, Mon–Fri).
- Check-ins use the **message window**: 08:00–20:00 local, every day.

### 5.6 Check-ins: Trustage timers, event-driven

Table `checkins(id, user_id, goal_id, kind, slot_key, agreed_at, due_at, version, status, ingest_status, message_id)`, unique on
`(user_id, goal_id, kind, slot_key)`. Every kind is created or cancelled by the activity observer:

| Overdo event | Check-in | Due |
|---|---|---|
| `task.accepted` with `scheduled_at` | `block_start` (slot = task id) | `scheduled_at` |
| `block_start` delivered | `block_followup` | block end + 30 min |
| `session.completed` for the block | cancels `block_followup` | — |
| step replaced, rejected, skipped or completed | cancels its `block_start`, and its `block_followup` unless the newer step is only proposed or has no time | — |
| `goal.created`, `review.completed` | `review_due` | next review per cadence |
| goal created or resumed (and no live stalled timer) | `stalled_checkin` (slot `stalled`) | now + 3 days |
| pause until X | `resume_goal` | X |
| `goal.completed` / `goal.abandoned` | cancels all for the goal | — |

**Scheduling a check-in** (creating or moving it):
1. Upsert the row with `version = version + 1`, `status = scheduled` and `ingest_status = pending`.
2. Publish `{checkin_id, version, due_at}` to Overdo's own queue `overdo.checkins.ingest`.
3. That queue's consumer calls Trustage `IngestEvent{event_type: "overdo.checkin.scheduled", source: "overdo",
   idempotency_key: "<checkin_id>:<version>", payload}` and sets `ingest_status = done`. Failures are redelivered,
   which is safe because the key makes the ingest idempotent.

Cancelling only sets `status = cancelled`. Kinds without an agreed time get a per-user jitter of
`fnv32(user_id) % 240` seconds.

**Lazy re-arming keeps timers bounded.** Activity never reschedules a stalled or review timer. When a stalled timer
fires, Overdo reads the goal's last activity: if it was less than 3 days ago, it schedules one new timer at last
activity + 3 days and returns `rescheduled`. A timer is moved earlier only when its new due time is earlier (an
earlier agreed block). So each goal has at most one live timer per kind, and ingests grow with check-ins, not with
activity.

**Spreading reschedules.** A check-in pushed to the next message window lands at 08:00 local plus a per-user offset
of `fnv32(user_id) % 3600` seconds, so a timezone's mornings arrive over an hour, not in one burst.

**Workflow `overdo_checkin`.** One definition, shipped in Overdo's image and registered by the setup Job:
1. Triggered by `overdo.checkin.scheduled`.
2. `delay` until `timestamp(payload.due_at)`.
3. `http` call `POST ${SERVICE_ENDPOINT}/internal/checkins/fire {"checkin_id","version"}` with `auth: {mode:
   service}`, retried 5 times (5 s, doubling, max 5 min).
4. End. There is one instance per (check-in, version), and it never loops.

**Firing** (a Trustage-only route). Overdo loads the row, then:
- **Stale:** the version differs or the status isn't `scheduled` → `{"result":"stale"}`.
- **No longer relevant:** the goal is inactive or the task is done → `cancelled`.
- **Not allowed yet → reschedule.** A new version means a new timer at the next allowed time, and the result is
  `{"result":"rescheduled"}`. This happens when:
  - it's outside the message window (`block_start` is exempt; it fires at the agreed time);
  - 3 check-ins were already sent today, counted per send on the person's local day and claimed before sending.
    `block_start` and `resume_goal` don't count: the person agreed to those times.
- **Nobody to tell now:** while the conversation is stopped or paused, or there is no timezone, the check-in is
  cancelled and planned again when that changes. A goal's pause still ends on time, without a message.
- **How it runs:** Trustage makes one call and does not retry. The route answers `queued`, and the work is done from
  the durable queue `overdo.jobs`, whose retries are Overdo's own.
- **Otherwise:** `messenger.Send` with a stored message id, set `status = sent`, and return `{"result":"sent"}`.
  `resume_goal` also resumes the goal. Check-ins are sent as notification **templates** (`overdo_block_start`,
  `overdo_block_followup`, `overdo_review_due`, `overdo_stalled`, `overdo_resumed`) with payload variables,
  registered in notification by Overdo's setup Job. That way channels that require approved templates for
  proactive messages (WhatsApp outside its 24-hour window) work later without changing Overdo. Conversation replies
  stay free text.

**Safety net without polling a schedule.** The hourly maintenance workflow is the only periodic job. Trustage
workflows cannot loop, so each run works through batches of 5,000 rows within a time budget and reports what remains;
the metric `overdo_retention_backlog` alerts if it doesn't keep up. Each run:
- deletes `turns` and finished `checkins` older than 30 days;
- re-publishes check-ins whose `ingest_status` has been `pending` for more than 10 minutes;
- re-schedules check-ins still `scheduled` more than an hour after they were due (Trustage gave up or never started
  the timer);
- re-plans goals marked in `pending_plans`. The mark is written with the event and removed once planning is done, so a
  planner failure after a committed append is found, at a cost that grows with failures and not with users;
- queues calendar work again that was left queued or in hand for more than 10 minutes.

Job routes accept only tokens whose `service_name` is in `JOB_CALLERS` (default `service_trustage`). User tokens get
403.

### 5.7 Exactly-once effects over at-least-once delivery

- **Events.** `events.idempotency_key` (nullable) with a unique index on `(user_id, idempotency_key)`, so it also
  covers goal creation (a new goal has a new id). Under a turn key, each append gets `<turn>:<event type>:<n>`. A
  single turn can append several events (a completed session writes 2, a review 3, an accept with booking 2).
- **Work before writing.** Under a turn key, a business method first looks up its own first key. If it exists, the
  method returns the stored outcome without doing the work again: `CreateGoal` returns the goal from the stored
  `goal.created`, and `ProposeNextAction` returns the stored proposal without calling the LLM. So a redelivered turn
  replays the same reply.
- **Everything else.** Outbound messages and check-ins use ids stored before sending. Trustage ingest is idempotent
  by key. Chat posts are idempotent by event id. Calendar creates are idempotent at the provider (5.8).

### 5.8 Calendar: limits and safety by construction

Unchanged from revision 1, except that results are delivered through `messenger`.

**Booking is asynchronous.** It runs on Overdo's queue `overdo.calendar.ops`. Work that has to wait for a provider
leaves the queue for a Trustage timer, so one person or provider holds nobody else up, and one person has at most three
pieces of work in hand. Accepting enqueues the exact agreed
slot. If the slot is taken by then, nothing is booked and the coach offers the next one; a booking is never moved
silently.

**Limits**
- **Global, per provider:** each replica's token bucket is `PROVIDER_QPS / MAX_REPLICAS` (all pods that can run at once, those
  shutting down included: 9 for an HPA maximum of 4), so all
  replicas together can never exceed the quota.
- **Per user:** a `next_allowed_at` conditional update keeps a user's calls at least 1 s apart.
- **Throttling:** `Retry-After` is honoured (seconds or HTTP-date); otherwise exponential backoff with full jitter
  (2 s base, 5 min cap). There's a per-provider circuit breaker. `invalid_grant` marks the connection revoked,
  deletes the tokens and tells the user.

**Safety**
- Book only after an explicit yes, at most 4 Overdo events per user per day, and only inside working hours. Never
  touch events Overdo didn't create.
- Creates are idempotent: Google uses a client event id derived from the task id, Microsoft uses `transactionId`.
- Scopes: Google `calendar.events calendar.freebusy`; Microsoft `Calendars.ReadWrite offline_access`.
- Before general availability: Google OAuth verification (these are sensitive scopes; unverified apps are capped at
  100 users) and Microsoft publisher verification.

**Connecting from a conversation**
- Overdo sends a single-use, 10-minute start link. Opening it sets a cookie nonce bound to the signed state.
- The callback checks the state, the nonce and the token, stores the connection, then says in the conversation that a
  calendar was connected. It names the provider only: account names can be chosen by a stranger.
- The authenticated `POST /api/v1/calendar/callback` stays for app clients.

### 5.9 Scale, hop by hop

- **Chat:** bot-room forwarding adds one publish per bot message on the existing sharded outbox relay.
- **Notification:** the core and integrations are stateless and run on NATS queues. The chat integration scales by
  adding replicas, which share durable consumers. Room resolution is cached per replica and idempotent.
- **Overdo**
  - At least 2 stateless replicas, autoscaled on CPU and inbound backlog. The HPA maximum is fixed in values and also
    part of `MAX_REPLICAS`. A PDB keeps one available.
  - Inbound, check-in ingest, jobs and calendar ops are shared durable consumers, each with a bounded
    `max_ack_pending`. Every pod fetches one message at a time: the driver (natspubsub v0.8.6) otherwise holds
    part-filled batches back for up to five minutes. Overdo refuses to start in production without that setting.
  - Correctness under parallelism comes from unique keys, idempotency keys and optimistic versions, never from locks
    or ordering.
  - Hot queries are indexed: `turns(message_id)`, the `checkins` unique key, and `events(goal_id, seq)`.
- **Trustage:** work is per check-in, with lazy re-arming keeping at most one live timer per goal and kind. Two
  Trustage settings must be raised from their defaults and backed by Valkey rather than per-pod memory:
  `EVENT_INGEST_RATE_LIMIT` (default 100/min per tenant and partition) and timer throughput (`TIMER_BATCH_SIZE` 100 per
  5 s sweep per pod, about 20 fires/s/pod); Trustage replicas scale with fires per second. The Trustage deployment
  must also allow calls to Overdo: `TRUSTAGE_SERVICE_AUTH_HOSTS` and `TRUSTAGE_URL_TRUSTED_HOST_SUFFIXES` list
  Overdo's Service, `requestedAudiencePaths` includes `/overdo`, and its network policy admits egress to Overdo.
- **LLM:** fast path first, a per-replica concurrency limit and the per-user quota. The model and endpoint are
  configuration.
- **Database growth:** retention keeps Overdo's transient tables bounded. Notification has no retention today, so
  every turn would become a permanent notification row; the notification work adds retention for routes marked
  ephemeral (the chat routes), deleting delivered notifications and statuses older than 30 days. An Overdo events
  archive is tracked separately. Notification also loads the profile per outbound message; that is its existing cost
  for every channel and is noted, not changed here.

### 5.10 Observability

- **Turns and replies:** turns by path, intent and status; reply latency; inbound backlog; LLM latency and errors.
- **Check-ins:** scheduled, fired, sent, rescheduled and stale, by kind; ingest failures.
- **Calendar:** ops by outcome, throttles, breaker state, revoked connections.
- **Chat integration:** sends, fallbacks, and resolve cache hit rate.
- Logs never carry message text at info level.

## 6. Data model (Overdo migrations)

- `conversations(user_id unique, channel, status active|stopped, paused_until, welcome_message_id)`
- `turns(message_id unique, user_id, channel, status received|applied|replied|refused|dropped|deferred,
  leased_until, seq, intent, reply_message_id, reply_text)`, index `(user_id, created_at)`
- `llm_usage(user_id, day, calls)`, unique `(user_id, day)`
- `conversation_state(user_id unique, focus_goal_id, awaiting, turns jsonb, version)`
- `checkins(...)` as in 5.6 plus the turn's tenancy, index `(ingest_status, modified_at)` for the safety net
- `oauth_tokens`: add `status` and `next_allowed_at`
- `calendar_start_tokens(token_hash unique, user_id, provider, expires_at, used_at)`
- `events.idempotency_key` plus a partial unique index on `(user_id, idempotency_key)`

## 7. API (Overdo)

- `POST /api/v1/conversations/start` (user token)
- `POST /internal/checkins/fire`, `POST /internal/jobs/maintenance` (Trustage only)
- `GET /calendar/start`, `GET /calendar/callback` (browser flow)
- The REST accept gains an optional `scheduled_at`; its response gains `scheduling: "pending"|"none"`.

## 8. Phases

1. Chat forwarding and the app entry; the notification chat integration and routes; the Overdo core changes; the
   conversation module (start, inbound, interpreter, messenger). Behind the feature flag `CONVERSATIONS_ENABLED`.
2. Check-ins: the planner, the ingest queue, the `overdo_checkin` workflow, the fire endpoint, templates and hourly
   maintenance.
3. Calendar from conversations: limits, idempotent providers, async booking, and start-link connect.
4. Platform: tenancy accounts and grants, NATS streams and users, routes, HPA, dashboards and a load test.

## 9. Decisions made by the designer (open to correction)

- One chat-integration deployment per sender identity, the way each WhatsApp route has one number.
- Replies go out on the channel the person last wrote from, defaulting to chat. "Use WhatsApp" switches it (outbound
  only, until that integration routes replies).
- The app opens the Overdo room when it arrives by sync, instead of Overdo returning a room id. This keeps Overdo
  channel-agnostic.
- Check-ins are Trustage timers fed through Overdo's own ingest queue for reliability, re-armed lazily, with an
  hourly bounded maintenance run as the safety net. There's no other periodic work.
- Conversations run in the Stawi partition, the chat app's; bot identity and routes live there.
- Proactive check-ins are notification templates; replies are free text.
- Text only; message window 08:00–20:00 daily; at most 3 check-ins a day; stalled check-in after 3 days; follow-up
  30 min after a block; templates rather than LLM phrasing; calendar connect through a start link and cookie.

## 10. Left to the builder

- Intent vocabulary and copy (English first, translatable).
- HPA thresholds, `max_ack_pending`, and bucket sizes from current provider quotas.
- The checks marked "Builder verifies" in 5.1, 5.2 and 5.4.
