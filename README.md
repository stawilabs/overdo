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
| `QUEUE_CALENDAR_OPS_URI` | Overdo's own queue of bookings to make and remove, which it publishes to and consumes; same rules as the inbound queue in docs/conversations.md |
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

How to run conversations, check-ins and calendars, with the queues, settings and metrics they need, is in
[docs/conversations.md](docs/conversations.md).

## License

[Apache License 2.0](LICENSE). It covers the code, not the Stawi or Overdo names and logos.
