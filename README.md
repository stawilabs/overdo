# Overdo

A goal coach API: it proposes one next action at a time, books it on the user's calendar and tracks real effort.
Go 1.26, [Frame](https://github.com/pitabwire/frame) v3, Postgres, any OpenAI-compatible LLM.

## Run locally

```sh
docker compose up -d postgres
cp .env.example .env            # set LLM_*; leave calendar settings empty to run without calendar sync
go run ./apps/default/cmd setup # migrations
go run ./apps/default/cmd
```

Every `/api/v1` request needs a JWT that the configured OIDC issuer signed for `OAUTH2_RESOURCE_AUDIENCE`.

## Test

```sh
make test   # go test -race ./...; the business tests start Postgres with testcontainers (Docker required)
make lint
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
| `POST /api/v1/goals/{id}/{accept,reject}` | Accept the open proposal (books the calendar) or reject it |
| `POST /api/v1/goals/{id}/sessions/complete`, `POST /api/v1/goals/{id}/blocked` | Log work or a blocker |
| `GET /api/v1/goals/{id}/encourage` | Coach encouragement (LLM) |
| `POST /api/v1/goals/{id}/reviews/{start,submit}` | Periodic review (LLM) |
| `GET`/`PUT /api/v1/preferences` | Timezone, working hours and days, review cadence |
| `POST /api/v1/calendar/{connect,disconnect}`, `GET /api/v1/calendar/upcoming` | Calendar (when configured) |
| `POST /api/v1/calendar/callback` | Finish connecting: `{provider, code, state}` |

Connecting a calendar: `connect` returns the provider's `auth_url`. The provider redirects the browser to
`GOOGLE_REDIRECT_URI` / `MICROSOFT_REDIRECT_URI`, a page of the client app, which posts the `code` and `state`
from that URL to `/api/v1/calendar/callback` with the same user's token. A state started by another user is
refused, so a shared link cannot attach someone's calendar to another account.
