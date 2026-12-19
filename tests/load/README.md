# Load test

Puts a running Overdo under load through its inbound queue, and checks that each message had its effect exactly once. The
program plays everything around the service: what people say, the notification service, Trustage and the model. It needs
Docker and Go.

It has no default target and refuses to start without one. `-nats` and `-database` (or `LOAD_NATS` and `LOAD_DATABASE`)
have to be on this machine, unless the host is named once more in `-allow-host`. **Never point it at production**: it
writes people, goals and messages into the database and the queue it is given, and leaves them there.

## On this machine

```sh
tests/load/run.sh up                                   # NATS, Postgres and the schema, in containers
CPUS=4 DB_CONNECTIONS=20 tests/load/run.sh service
tests/load/run.sh load seed -people 2000               # people with a timezone, a goal and a step to accept
tests/load/run.sh service                              # again, now with the limits of a production pod
tests/load/run.sh load talk -rates 600,1200,2400 -step 30s
tests/load/run.sh load talk -from 525 -rates 1200 -model-share 0.2 -model-takes 3s
tests/load/run.sh load talk -from 825 -rates 1200 -crash -patience 7m & sleep 15; tests/load/run.sh crash; wait
tests/load/run.sh load fire -from 1000 -people 1000
tests/load/run.sh down                                 # removes the containers and all data
```

`run.sh service` starts `PODS` pods (1) with `CPUS` (0.5), `MEMORY` (256m), `DB_CONNECTIONS` (3) and `IN_HAND` (256, the
`consumer_max_ack_pending` of the inbound queue). `run.sh usage` shows what the containers take. The metrics of a pod are
on a port of its own choice on 127.0.0.1, at `/metrics`; Frame opens two such ports, and the one to read is where
`target_info` names the service.

## What the commands do

- `seed` makes people `-from` to `-from` + `-people`.
- `talk` sends messages at each of `-rates` a minute for `-step`, at fixed times whether or not the service keeps up. Each
  person says "yes" to their step, then "status", "help" and "status", which take no model; they start one after the other, so these are mixed for most of the step. With `-model-share`, that part
  of the messages comes from other people and needs one model call of `-model-takes`. The queue gets `-repeats` of them
  twice. People can be used once: the program prints the number of the next one.
- `fire` has one check-in of each person fired, all put on the job queue at once.

## Reading the result

The times are from when a message was due to when the fake notification service had the reply, which includes its
`-send-takes`. "Waiting at the end" is what the queue still held when the last message of the step went out: when it grows
from step to step, the service does not keep up.

`effects ok` means: every message is closed and got exactly one reply, and nobody got a message more or less than they
sent; as many accepted steps as people who said yes, and no event twice for anyone; for each of them one reminder, set
once, for the time they agreed to, and handed to Trustage; and as many model calls as messages that need one, each counted
once in the person's share. A reply handed over again with the same id is no mistake, as the notification service takes an
id once.

With `-crash`, a message that a dead pod had in hand comes back after 5 minutes, long after its lease. If the person was
answered since, it is skipped and they are told; a "yes" that was skipped agrees on nothing. A model call that was cut
off is made again, so there may be more calls than messages, and more counted than made.

The program ends with an error when a message had no reply or an effect is missing or double.

## What it does not show

Everything runs on one machine and shares its CPU and disk, the fake model never varies, histories are short, nobody's
calendar is connected, and the way through the real notification service, Trustage, the gateway and a pooler in front of
Postgres is missing. The numbers tell what limits the service first and whether effects stay single, not what production
can take.
