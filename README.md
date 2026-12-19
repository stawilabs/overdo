# Overdo

A goal coach API: it proposes one next action at a time, books it on the user's calendar and tracks real effort.
Go 1.26, [Frame](https://github.com/pitabwire/frame) v3, Postgres, any OpenAI-compatible LLM.

## Run locally

```sh
docker compose up -d postgres
cp .env.example .env            # set LLM_*; leave calendar settings empty to run without calendar sync
go run ./apps/default/cmd setup # migrations, and with conversations on: templates and workflows
go run ./apps/default/cmd
```

Every `/api/v1` request needs a JWT that the configured OIDC issuer signed for `OAUTH2_RESOURCE_AUDIENCE`.

## Test

```sh
make tests  # go test -race ./...; the business tests start Postgres with testcontainers (Docker required)
make lint
```

How well a model understands what people write is checked by hand, as it costs model calls. This sends about 30 made-up
sentences and prints what came back for each. Name the model that reads messages, `LLM_FAST_MODEL` or else `LLM_MODEL`;
without a URL and a model it does nothing:

```sh
MODEL_CHECK_URL=https://llm.example.org/v1 MODEL_CHECK_MODEL=small MODEL_CHECK_API_KEY=... \
  go test ./pkg/llm -run TestModelUnderstands -count=1 -v
```

## Release and deploy

Publishing a `v*.*.*` tag builds `ghcr.io/stawilabs/overdo` (`.github/workflows/release.yaml`). Production runs from
`stawi-org/deployment.manifests` (`domains/platform/overdo`); bump the image tag and digest there.

## API

| Method and path | Purpose |
|---|---|
| `POST /api/v1/goals`, `GET /api/v1/goals`, `GET`/`PUT /api/v1/goals/{id}` | Create, list, read and update goals |
| `POST /api/v1/goals/{id}/{pause,resume,complete,abandon}` | Goal lifecycle |
| `GET /api/v1/goals/{id}/dashboard` | Progress, effort, signals and the current task |
| `POST /api/v1/goals/{id}/propose` | Ask the coach for the next action (LLM) |
| `POST /api/v1/goals/{id}/{accept,reject}` | Accept the open proposal, optionally for a time (`scheduled_at`), or reject it |
| `POST /api/v1/goals/{id}/sessions/complete`, `POST /api/v1/goals/{id}/blocked` | Log work or a blocker |
| `GET /api/v1/goals/{id}/encourage` | Coach encouragement (LLM) |
| `POST /api/v1/goals/{id}/reviews/{start,submit}` | Periodic review (LLM) |
| `GET`/`PUT /api/v1/preferences` | Timezone, working hours and days, review cadence |
| `POST /api/v1/calendar/{connect,disconnect}`, `GET /api/v1/calendar/upcoming` | Calendar (when configured) |
| `POST /api/v1/calendar/callback` | Finish connecting: `{provider, code, state}` |
| `POST /api/v1/conversations/start` | Open the caller's conversation: `{timezone?, channel?}` (when enabled) |

Connecting a calendar: `connect` returns the provider's `auth_url`. The provider redirects the browser to
`GOOGLE_REDIRECT_URI` / `MICROSOFT_REDIRECT_URI`, a page of the client app, which posts the `code` and `state`
from that URL to `/api/v1/calendar/callback` with the same user's token. A state started by another user is
refused, so a shared link cannot attach someone's calendar to another account.

A step that is accepted for a time is booked in the person's calendar shortly after: the answer says `"scheduling":
"pending"`, or `"none"` when there is no calendar or no time. Overdo books exactly that time, or nothing: not when
something else is there by then, outside the person's working hours, or as the fifth block of a day. A time can be agreed for up to 90 days ahead.
When the provider refuses the calendar for good, the person is told, and nothing is tried again until they accept a
time again. Accepting the step for another time moves the event.
After switching between Google and Microsoft, a new time first removes the old event from the old calendar, so it is
booked in the new one only once the old provider has answered. When the step is rejected, replaced or done, or its goal ends, its event is removed.
Without conversations, a `503` on accept, on reject, on completing a step or on ending a goal means that the calendar work
could not be queued: send the same request again.

Calls to Google and Microsoft stay within their limits whatever the number of replicas:

| Variable | Purpose |
|---|---|
| `GOOGLE_CALENDAR_QPS`, `MICROSOFT_CALENDAR_QPS` | Requests a second to the provider from all replicas together (`10`). Google allows a project 10,000 a minute |
| `MAX_REPLICAS` | The most replicas that ever run at once (`5`): the autoscaler's maximum **plus** the surge of a rolling update **plus** the pods that are still shutting down, which finish their calls and which Kubernetes does not count; twice the autoscaler's maximum plus the surge is enough unless one rollout follows another before the old pods are gone. Each replica takes that share of the quota, so a number that is too low breaks the limit |
| `CALENDAR_USER_MIN_INTERVAL` | The least time between two calls for one person (`1s`, which is also the minimum) |
| `CALENDAR_HTTP_TIMEOUT` | Timeout of each call (`15s`, at most that) |
| `QUEUE_CALENDAR_OPS_URI` | Overdo's own queue of bookings to make and remove, which it publishes to and consumes; same rules as the inbound queue below |
| `CALENDAR_PUBLIC_URL` | Where browsers reach `/calendar`, like `https://api.example.org/overdo/calendar`. With conversations on, people can then say "connect my calendar" |

### Upgrading from v0.1.1

- Run `setup` first. The migrations only add.
- `POST /api/v1/goals/{id}/accept` answers with `scheduled_at` and `scheduling` (`pending` or `none`) instead of `scheduled`
  and `schedule_error`. It books the time given in `scheduled_at`, and no longer picks the first free one by itself: without
  a time nothing is booked.
- Add no calendar provider keys before `QUEUE_CALENDAR_OPS_URI` names a queue that lasts. It is in memory by default, which
  loses waiting bookings on a restart, and staging and production refuse to start with that.
- Without conversations and provider keys, no queue has to be configured.

### Going back to v0.1.1

`v0.1.1` does not know `oauth_tokens.status`, nor the limits above. It takes every row for a connection, also those that a
person ended or a provider refused, which are kept without tokens now: accepting a step then answers that it could not be
added to the calendar, until the person connects again. Before going back, hide those rows:

```sql
UPDATE oauth_tokens SET deleted_at = NOW() WHERE refresh_token = '' AND deleted_at IS NULL;
```

When it stores new tokens in a row, it leaves `status` as it was. If the rows were not hidden, do this after upgrading again,
or those people count as not connected:

```sql
UPDATE oauth_tokens SET status = 'active' WHERE refresh_token <> '' AND status <> 'active' AND deleted_at IS NULL;
```

## Conversations

With `CONVERSATIONS_ENABLED=true`, people can also use Overdo by writing to it. Overdo sends and receives only through
the notification service, so it is the same on every channel. `start` sends a welcome; after that each message arrives
on the inbound queue, is applied to the same goals the API serves, and gets one reply.

| Variable | Purpose |
|---|---|
| `NOTIFICATION_SERVICE_URI` | Notification service address (required) |
| `OAUTH2_SERVICE_CLIENT_ID`, `OAUTH2_AUDIENCE_BASE_URL` | Overdo's own client id, and the base URL of the audience it asks for (required) |
| `OAUTH2_TOKEN_ENDPOINT_AUTH_METHOD` | How Overdo proves who it is: `private_key_jwt` in production; `client_secret_basic` (default) or `client_secret_post` elsewhere |
| `OAUTH2_PRIVATE_JWT_KEY` | With `private_key_jwt`: where the signing key is, as JSON, such as `{"source":"workload_api"}`. No secret is needed |
| `OAUTH2_SERVICE_CLIENT_SECRET` | Only with the two `client_secret` methods |
| `NOTIFICATION_HTTP_TIMEOUT` | Timeout of each call to it (`10s`) |
| `CHANNEL_ROUTES`, `DEFAULT_CHANNEL` | Notification route per channel (`chat=overdo-chat`), and the fallback channel (`chat`) |
| `QUEUE_CONVERSATION_INBOUND_URI` | Queue that the `overdo-in` route publishes to; see below; `mem://` is refused in staging and production |
| `TRUSTAGE_SERVICE_URI` | Address of Trustage, which keeps the time of check-ins (required) |
| `TRUSTAGE_HTTP_TIMEOUT` | Timeout of each call to it (`10s`) |
| `TRUSTAGE_CALLBACK_ENDPOINT` | For `setup`: the address Trustage calls Overdo at. Defaults to `OAUTH2_RESOURCE_AUDIENCE` when that is an address |
| `QUEUE_CHECKIN_INGEST_URI` | Overdo's own queue of check-ins to hand to Trustage, which it publishes to and consumes; same rules as the inbound queue |
| `QUEUE_JOBS_URI` | Overdo's own queue of work to do, such as check-ins to fire, which it publishes to and consumes; see below |
| `JOB_CALLERS` | Service names whose tokens may call `/internal/checkins/fire` and `/internal/jobs/maintenance` (`service_trustage`); everyone else gets 403 |
| `CONVERSATION_PARTITIONS` | `<tenant>/<partition>` pairs messages are accepted from; others are dropped |
| `CONVERSATION_INBOUND_LIMIT`, `CONVERSATION_INBOUND_WINDOW` | Messages per person per window (`20` per `10m`) |
| `LLM_DAILY_CALLS_PER_USER` | Model calls per person per day, shared with the API (`30` when conversations are on) |

A complete inbound queue URI for NATS:

```text
nats://nats:4222?jetstream=true&subject=overdo.conversation.inbound&stream_name=OVERDO_CONVERSATION&stream_subjects=overdo.conversation.inbound&stream_retention=workqueue&consumer_durable_name=overdo_conversation_inbound&consumer_filter_subject=overdo.conversation.inbound&consumer_ack_policy=explicit&consumer_deliver_policy=all&consumer_backoff=5m&consumer_max_deliver=-1&consumer_max_ack_pending=256&receive_batch_max_batch_size=1&receive_batch_max_handlers=1
```

Overdo itself retries a message for about 30 seconds, which covers short problems. After that the queue brings it back
every 5 minutes.

`consumer_max_ack_pending` is how many messages all replicas together have in hand, and those that wait for another try
count too: 256 of them stop the queue for everyone until the first comes back. That is why there are many places and
short waits: after an outage the queue goes on within 5 minutes. For the same reason a message that still fails 6 hours after
Overdo first saw it is given up, and the person is asked to send it again if they can be reached. An outage that long
costs at most the messages in hand; the others are still in the queue and are answered afterwards.

NATS takes `ack_wait` from the first `consumer_backoff` step. In staging and production a `nats://` URI is refused
unless it has `jetstream=true`, explicit acks (the default), a `consumer_durable_name`, `consumer_backoff` steps of 5
minutes or more, `consumer_max_deliver=-1`, `receive_batch_max_batch_size=1` and `receive_batch_max_handlers=1`.
The last two keep messages from being held back. Without them, the driver holds a batch until it is full or five minutes
are over, unless nothing was left in the queue. A batch that may grow stops the queue when it asks for more than
`consumer_max_ack_pending`, and with several replicas it leaves messages lying when another replica took the rest.

Each person's messages are worked on one at a time. If one is cut short, the person's next message finishes it first, up to
10 minutes later.
An old message that comes back after a newer one was applied is not applied; the person is told so and can send it again.

Messages that wait are taken in the order they arrived. Three of a person's messages may wait at a time. More are closed
without being applied, so that nobody fills the queue: the person is told, once a minute at most, and asked to send them
again. A "stop" or "resume" always waits, and then replaces those that wait right before it: the last one counts.

A reply that the notification service refuses as invalid is logged as an error and not sent again. Every other failure,
a missing route or permission included, is retried.

Overdo plans check-ins from what happens to a goal: the start of an agreed work block, the next review, a goal gone
quiet, the end of a pause. Each one is a row, and its time is kept by Trustage, which gets it as the event
`overdo.checkin.scheduled` through this queue:

```text
nats://nats:4222?jetstream=true&subject=overdo.checkins.ingest&stream_name=OVERDO_CHECKINS&stream_subjects=overdo.checkins.ingest&stream_retention=workqueue&consumer_durable_name=overdo_checkins_ingest&consumer_filter_subject=overdo.checkins.ingest&consumer_ack_policy=explicit&consumer_deliver_policy=all&consumer_backoff=5m,15m,1h&consumer_max_deliver=-1&receive_batch_max_batch_size=1&receive_batch_max_handlers=1
```

When the time has come, Trustage calls `POST /internal/checkins/fire`. Trustage calls once and does not act on a workflow's
`retry`, so Overdo only puts the check-in on a queue of its own and answers `{"result":"queued"}`:

```text
nats://nats:4222?jetstream=true&subject=overdo.jobs&stream_name=OVERDO_JOBS&stream_subjects=overdo.jobs&stream_retention=workqueue&consumer_durable_name=overdo_jobs&consumer_filter_subject=overdo.jobs&consumer_ack_policy=explicit&consumer_deliver_policy=all&consumer_backoff=1m,5m,15m,1h&consumer_max_deliver=-1&receive_batch_max_batch_size=1&receive_batch_max_handlers=1
```

This queue follows the rules of the inbound queue, but its `consumer_backoff` steps may be as short as a minute: one
delivery goes on for at most 50 seconds, which is also why `NOTIFICATION_HTTP_TIMEOUT` may not exceed 15 seconds.

From there Overdo sends the message, sets a later timer, or drops it:

- It writes first only between 8:00 and 20:00 where the person is, and at most three times a day. What comes outside those
  hours waits for the morning.
- The start of an agreed block comes at the time the person chose, whatever the hour, and is skipped when it could only be
  said more than 15 minutes late. How the block went is asked either way.
- A paused goal is active again at the time the person gave. They are told then or, outside the hours above, in the morning.
- Someone who said "stop", whose timezone is unknown, or who never opened a conversation gets nothing, and their timers
  end. "resume", "quiet until Monday", setting the timezone or opening the conversation plans new ones.

Once an hour Trustage calls `POST /internal/jobs/maintenance`, which queues maintenance: it hands on check-ins that got
lost, plans those that could not be planned, queues calendar work that was left behind, and deletes messages, finished check-ins and usage counts older than 30 days.
Each job does one batch of each, in at most 45 seconds, and queues the next one while there is more, until the next
hour's run takes over. The metric `overdo_retention_backlog` is what the last batch left, by `step`. It counts to 100,000
at most, which means at least that many.

The setup process (argument `setup`, not `migrate`) registers the message templates
(`apps/default/service/conversation/templates`) with the notification service and the workflows
(`apps/default/workflows`) with Trustage; if one of them fails, the other is still done, and the process reports the error. It needs the same `CONVERSATIONS_ENABLED`, service addresses and OAuth2 client
as the service.

- Templates are registered in each partition of `CONVERSATION_PARTITIONS`, which is where messages are sent, and nowhere
  else: Overdo's account needs `template_manage` in those partitions only. Run setup again after adding a partition.
- Workflows and check-in events belong to the partition of Overdo's own account, which needs `event_ingest`,
  `workflow_view` and `workflow_manage` in Trustage there.

With `CALENDAR_PUBLIC_URL`, "connect my calendar" gets a link to `/calendar/start`. It works once, for ten minutes, and only
in the browser that opened it. Using one ends the person's other links, and so does disconnecting. The provider sends the person back to `/calendar/callback`, so register
`CALENDAR_PUBLIC_URL` + `/callback` as a redirect URI there. These two paths are the only ones that need no token. Their
addresses carry secrets: whatever is in front of Overdo must not log the query of either.

The queue of calendar work, which is what to book, what to remove, and the message about a new connection:

```text
nats://nats:4222?jetstream=true&subject=overdo.calendar.ops&stream_name=OVERDO_CALENDAR&stream_subjects=overdo.calendar.ops&stream_retention=workqueue&consumer_durable_name=overdo_calendar_ops&consumer_filter_subject=overdo.calendar.ops&consumer_ack_policy=explicit&consumer_deliver_policy=all&consumer_backoff=5m,15m,1h&consumer_max_deliver=-1&consumer_max_ack_pending=1000&receive_batch_max_batch_size=1&receive_batch_max_handlers=1
```

Each goal has at most one message waiting there, however often the person asks, and one worker, who does what came in
meanwhile next. Only a message that no worker has had for 10 minutes may be followed by another, as it may have got lost.
One delivery tries for about 20 seconds. Work that has to wait longer,
for a provider that is down, a person's limits or because three others of the same person are going on, is taken off the
queue and brought back by the timers of check-ins: after a minute at first, then less often, every 15 minutes at most, or
when the provider allows it, and at once when the person connects a calendar. So nobody's work holds up anyone else's. `consumer_max_ack_pending` is how many messages all
replicas together have in hand at most, with those whose replica died until they are delivered again; more replicas do not
raise it. A message is usually in hand for a few seconds. With `CONVERSATIONS_ENABLED=false` there are no timers: work that has to wait stays on the
queue and counts as in hand. It comes again after 5 minutes, then 15, then every hour.

`LLM_REQUEST_TIMEOUT` x (`LLM_MAX_RETRIES` + 1) must not exceed 2m45s, so that a model call ends within the lease on its
message.

### Metrics

Frame exports them when a metrics exporter is configured (`OTEL_METRICS_EXPORTER`). Histograms are in seconds and end in
`_seconds`. No label holds an id, a text or anything else that people or providers wrote.

| Metric | Labels | What it tells |
|---|---|---|
| `overdo_turns_total` | `path` fast, llm, none; `intent`; `status` | Messages that were `replied`, `deferred`, `refused` or `dropped`; also deliveries that were `returned` to the queue after a failure or went back `waiting` for the person's other messages |
| `overdo_reply_seconds` | `path` | From when Overdo first saw a message until its reply was handed over |
| `overdo_inbound_lag_seconds` | | From when a message was written until Overdo first saw it. The time is the one in its id, which the sender chose: whole seconds, and left out when impossible |
| `overdo_inbound_given_up_total` | `reason` undecodable, unaddressed, partition, failing | Messages dropped for good: unusable ones, and those that kept failing for 6 hours |
| `overdo_sends_total` | `outcome` sent, refused, failed | Tries to hand a message to the notification service |
| `overdo_llm_seconds` | `op`, `outcome` ok, failed, unusable | Model calls, with their retries. `failed` includes those that took longer than the request |
| `overdo_checkins_total` | `kind`, `result` | Timers that were `scheduled`, and what became of those that fired. `failed` is one try; `given_up` is a message about one that cannot be read |
| `overdo_checkin_ingest_failures_total` | | Deliveries that could not be handed to Trustage |
| `overdo_maintenance_runs_total` | `result` success, failure, out_of_time | Maintenance passes. `failure` also when the time ran out before anything was done; `out_of_time` got some of it done |
| `overdo_retention_backlog` | `step` | What the last pass left to do: `republish` check-ins that did not reach Trustage, `rearm` those whose timer never fired, `replan` goals, `requeue` calendar work that was left behind, `delete` what is past its retention. `calendar`, goals whose calendar was not told, is always 0: the next run looks again |
| `overdo_calendar_ops_total` | `provider`, `outcome` | Bookings and removals: `booked`, `cancelled`, why not, or `throttled` and `error`, which are tried again |
| `overdo_calendar_throttled_total` | `provider` | Requests the provider answered with "not now" |
| `overdo_calendar_breaker_open` | `provider` | 1 while the replica holds back its calls, as of its last one |
| `overdo_calendar_waiting_seconds` | | How long calendar work has waited, each time it has to wait again |
