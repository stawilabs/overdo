#!/usr/bin/env bash
# Runs Overdo in containers on this machine and puts it under load. See README.md.
#
#   run.sh up                       NATS, Postgres and the migrated schema
#   run.sh service                  (re)starts the service, with the limits below
#   run.sh load <command> [flags]   the load program, pointed at them
#   run.sh crash                    kills the first pod and starts it again
#   run.sh usage                    CPU and memory of the containers, now
#   run.sh down                     removes the containers, with all data
set -euo pipefail
cd "$(dirname "$0")/../.."

# What one pod has in production. PODS of them run.
CPUS=${CPUS:-0.5} MEMORY=${MEMORY:-256m} DB_CONNECTIONS=${DB_CONNECTIONS:-3} IN_HAND=${IN_HAND:-64} PODS=${PODS:-1}

nats=nats://127.0.0.1:14222
database='postgres://overdo:overdo@127.0.0.1:15432/overdo?sslmode=disable'
bin=${LOAD_BIN:-${TMPDIR:-/tmp}/overdo-load}

queue() { # subject, consumer, waits before another delivery, more parameters
	echo "$nats?jetstream=true&subject=$1&stream_name=svc_overdo&stream_subjects=svc.overdo.%3E&stream_retention=workqueue&stream_storage=file&stream_num_replicas=1&consumer_durable_name=$2&consumer_filter_subject=$1&consumer_ack_policy=explicit&consumer_deliver_policy=all&consumer_replay_policy=instant&consumer_ack_wait=${3%%,*}&consumer_max_deliver=-1&consumer_backoff=$3&receive_batch_max_batch_size=1&receive_batch_max_handlers=1${4:-}"
}

overdo() { # container name, port, docker flags, argument
	local name=$1 port=$2 argument=$4
	# shellcheck disable=SC2086
	docker run $3 --name "$name" --network host --user 65532:65532 --read-only \
		-v "$bin/overdo:/overdo:ro" -v "$PWD/apps/default/migrations:/migrations:ro" \
		-e DATABASE_URL="$database" -e DATABASE_MAX_OPEN_CONNECTIONS="$DB_CONNECTIONS" \
		-e HTTP_PORT=":$port" -e HTTP_SERVER_PORT=":$port" -e SERVICE_ENVIRONMENT=production -e LOG_LEVEL=info \
		-e OTEL_TRACES_EXPORTER=none -e OTEL_LOGS_EXPORTER=none -e OTEL_METRICS_EXPORTER=prometheus \
		-e OTEL_EXPORTER_PROMETHEUS_PORT=0 \
		-e OAUTH2_SERVICE_URI=http://127.0.0.1:18091 -e OAUTH2_SERVICE_CLIENT_ID=overdo \
		-e OAUTH2_SERVICE_CLIENT_SECRET=none -e OAUTH2_AUDIENCE_BASE_URL=https://load.invalid \
		-e OAUTH2_RESOURCE_AUDIENCE=https://load.invalid/overdo \
		-e LLM_BASE_URL=http://127.0.0.1:18090/v1 -e LLM_API_KEY=none -e LLM_MODEL=fake \
		-e LLM_REQUEST_TIMEOUT=60s -e LLM_MAX_RETRIES=1 -e LLM_DAILY_CALLS_PER_USER=60 \
		-e CONVERSATIONS_ENABLED=true -e CONVERSATION_PARTITIONS=load/load \
		-e NOTIFICATION_SERVICE_URI=http://127.0.0.1:18090 -e TRUSTAGE_SERVICE_URI=http://127.0.0.1:18090 \
		-e QUEUE_CONVERSATION_INBOUND_URI="$(queue svc.overdo.conversation.inbound svc_overdo_conversation_inbound 5m,15m,1h "&consumer_max_ack_pending=$IN_HAND")" \
		-e QUEUE_CHECKIN_INGEST_URI="$(queue svc.overdo.checkins.ingest svc_overdo_checkins_ingest 5m,15m,1h)" \
		-e QUEUE_JOBS_URI="$(queue svc.overdo.jobs svc_overdo_jobs 1m,5m,15m,1h)" \
		cgr.dev/chainguard/static:latest $argument >/dev/null
}

stop_services() {
	docker ps -aq --filter 'name=^overdo-load-service' | xargs -r docker rm -f >/dev/null
}

case ${1:-} in
up)
	mkdir -p "$bin"
	CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "$bin/overdo" ./apps/default/cmd
	CGO_ENABLED=0 go build -o "$bin/load" ./tests/load
	docker run -d --name overdo-load-nats -p 127.0.0.1:14222:4222 nats:latest -js >/dev/null
	docker run -d --name overdo-load-postgres -p 127.0.0.1:15432:5432 \
		-e POSTGRES_USER=overdo -e POSTGRES_PASSWORD=overdo -e POSTGRES_DB=overdo postgres:17-alpine >/dev/null
	docker run -d --name overdo-load-identity --network host --user 65532:65532 -v "$bin/load:/load:ro" \
		--entrypoint /load cgr.dev/chainguard/static:latest identity >/dev/null
	until docker exec overdo-load-postgres pg_isready -h 127.0.0.1 -U overdo >/dev/null 2>&1; do sleep 1; done
	overdo overdo-load-migrate 18079 '--rm --entrypoint /overdo' migrate
	;;
service)
	stop_services
	for n in $(seq "$PODS"); do
		overdo "overdo-load-service-$n" $((18080 + n)) \
			"-d --entrypoint /overdo --cpus $CPUS --memory $MEMORY --memory-swap $MEMORY" ''
	done
	for n in $(seq "$PODS"); do
		for _ in $(seq 20); do
			curl -sf -o /dev/null "http://127.0.0.1:$((18080 + n))/readyz" && continue 2
			sleep 1
		done
		echo "pod $n did not become ready; see docker logs overdo-load-service-$n" >&2
		exit 1
	done
	echo "$PODS pod(s): $CPUS CPUs, $MEMORY, $DB_CONNECTIONS database connections; $IN_HAND messages in hand"
	;;
load)
	LOAD_NATS=$nats LOAD_DATABASE=$database exec "$bin/load" "${@:2}"
	;;
crash) # kills a pod in the middle of its work and starts it again
	docker kill overdo-load-service-1 >/dev/null
	docker start overdo-load-service-1 >/dev/null
	;;
usage)
	docker stats --no-stream --format '{{.Name}} {{.CPUPerc}} {{.MemUsage}}' |
		grep '^overdo-load-' | sort
	;;
down)
	stop_services
	docker rm -fv overdo-load-identity overdo-load-nats overdo-load-postgres >/dev/null
	;;
*)
	sed -n '2,10p' "$0"
	exit 2
	;;
esac
