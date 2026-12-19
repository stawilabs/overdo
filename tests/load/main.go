// Command load puts a running Overdo under load and checks what it did. It plays
// everything around the service: the person's messages on the inbound queue, the
// notification service, Trustage and the model. See README.md.
//
// It writes to the database and the queue it is pointed at, so it has no default for
// either. Its output holds counts and times only.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"time"
)

type options struct {
	nats, database string
	allowed        string
	listen         string
	tenancy        string
	inbound, jobs  string
	consumer       string

	from, people int
	rates        string
	step         time.Duration
	modelShare   float64
	repeats      float64
	modelTakes   time.Duration
	sendTakes    time.Duration
	patience     time.Duration
	crash        bool
}

const usage = `usage: load <seed|talk|fire> -nats URL -database URL [flags]

seed  has people say hello, name a timezone and make a goal, all through the queue
talk  sends what seeded people say at each of the rates, and checks the effects
fire  has one check-in of each seeded person fired at once, and checks the effects

identity, without flags, plays the identity provider until it is stopped; the service
needs it to start.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "load:", err)
		stop()
		os.Exit(1) //nolint:gocritic // stop was called
	}
}

func run(ctx context.Context, args []string) error {
	const identity = "127.0.0.1:18091"
	if len(args) == 1 && args[0] == "identity" {
		return serveIdentity(ctx, identity)
	}
	commands := map[string]func(*bench, context.Context) error{
		"seed": (*bench).seed, "talk": (*bench).talk, "fire": (*bench).fire,
	}
	if len(args) == 0 || commands[args[0]] == nil {
		return errors.New(strings.TrimSpace(usage))
	}
	const (
		people     = 100
		repeats    = 0.05
		modelTakes = 2 * time.Second
		sendTakes  = 20 * time.Millisecond
	)
	var o options
	f := flag.NewFlagSet("load "+args[0], flag.ContinueOnError)
	f.StringVar(&o.nats, "nats", os.Getenv("LOAD_NATS"), "NATS of the service under test (LOAD_NATS), required")
	f.StringVar(&o.database, "database", os.Getenv("LOAD_DATABASE"), "its database (LOAD_DATABASE), required")
	f.StringVar(&o.allowed, "allow-host", "", "a host other than this machine that may be put under load")
	f.StringVar(&o.listen, "listen", "127.0.0.1:18090", "where the fake services listen")
	f.StringVar(&o.tenancy, "partition", "load/load", "one of the service's CONVERSATION_PARTITIONS")
	f.StringVar(&o.inbound, "inbound", "svc.overdo.conversation.inbound", "subject of the inbound queue")
	f.StringVar(&o.consumer, "consumer", "svc_overdo/svc_overdo_conversation_inbound", "its stream and consumer")
	f.StringVar(&o.jobs, "jobs", "svc.overdo.jobs", "subject of the job queue")
	f.IntVar(&o.from, "from", 0, "number of the first person; talk needs people who have not talked yet")
	f.IntVar(&o.people, "people", people, "how many people; talk takes as many as its rates need")
	f.StringVar(&o.rates, "rates", "600", "messages a minute, one step each, like 600,1200")
	f.DurationVar(&o.step, "step", time.Minute, "how long each rate is kept up")
	f.Float64Var(&o.modelShare, "model-share", 0, "share of the messages that need the model, 0 to 1")
	f.Float64Var(&o.repeats, "repeats", repeats, "share of the messages that the queue gets twice")
	f.DurationVar(&o.modelTakes, "model-takes", modelTakes, "latency of the fake model")
	f.DurationVar(&o.sendTakes, "send-takes", sendTakes, "latency of the fake notification service")
	f.DurationVar(&o.patience, "patience", time.Minute, "how long to wait for what is outstanding after a step")
	f.BoolVar(&o.crash, "crash", false, "a pod is killed meanwhile, so some messages are late and some calls repeated")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if err := checkTargets(o.allowed, o.nats, o.database); err != nil {
		return err
	}
	b, err := newBench(ctx, &o)
	if err != nil {
		return err
	}
	defer b.close()
	return commands[args[0]](b, ctx)
}

// checkTargets lets only addresses through that somebody wrote down: there is no
// default, and what is not on this machine has to be named twice.
func checkTargets(allowed string, targets ...string) error {
	for _, target := range targets {
		if target == "" {
			return errors.New("refusing to start: name both targets with -nats and -database")
		}
		u, err := url.Parse(target)
		if err != nil || u.Hostname() == "" || u.RawQuery != "" && u.Query().Has("host") {
			return errors.New("refusing to start: a target is not a URL with one host")
		}
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) && host != allowed {
			return fmt.Errorf("refusing to start: %s is not this machine; repeat it in -allow-host if load is welcome "+
				"there, which it is not in production", host)
		}
	}
	return nil
}

func parseRates(s string) ([]int, error) {
	var rates []int
	for field := range strings.SplitSeq(s, ",") {
		rate, err := strconv.Atoi(strings.TrimSpace(field))
		if err != nil || rate < 1 {
			return nil, fmt.Errorf("-rates: %q is not a number of messages a minute", field)
		}
		rates = append(rates, rate)
	}
	return rates, nil
}

// percentile returns the smallest of values that p percent of them do not exceed.
func percentile(values []time.Duration, p int) time.Duration {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Sorted(slices.Values(values))
	const all = 100
	return sorted[max(0, (len(sorted)*p+all-1)/all-1)]
}
