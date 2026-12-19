# Conversations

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

## Metrics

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
