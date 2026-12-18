package conversation_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/stretchr/testify/require"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/conversation"
)

// flakyPublisher fails the first n publishes.
type flakyPublisher struct {
	failures int
	refs     []string
	jobs     []conversation.Job
}

var errBroker = errors.New("broker away")

func (p *flakyPublisher) Publish(_ context.Context, ref string, payload any, _ ...map[string]string) error {
	if p.failures > 0 {
		p.failures--
		return errBroker
	}
	p.refs, p.jobs = append(p.refs, ref), append(p.jobs, payload.(conversation.Job))
	return nil
}

func TestFireIsQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := &flakyPublisher{failures: 2}
		require.NoError(t, conversation.NewJobs(broker).QueueFire(t.Context(), "c1", 3), "a hiccup is ridden out")
		require.Equal(t, []string{"overdo.jobs"}, broker.refs)
		require.Equal(t, []conversation.Job{{Kind: "fire", CheckinID: "c1", Version: 3}}, broker.jobs)

		require.NoError(t, conversation.NewJobs(broker).QueueMaintenance(t.Context()))
		require.Equal(t, conversation.Job{Kind: "maintain"}, broker.jobs[1])

		// Trustage calls up to three times and waits 30 seconds for all of them.
		start := time.Now()
		broker.failures = 1000
		require.ErrorIs(t, conversation.NewJobs(broker).QueueFire(t.Context(), "c1", 3), errBroker)
		require.Less(t, time.Since(start), 5*time.Second)
	})
}

// slowFirer takes as long as a call that times out, and fails n times.
type slowFirer struct {
	failures int
	calls    []string
	takes    time.Duration
}

func (f *slowFirer) Fire(_ context.Context, id string, _ uint) (string, error) {
	f.calls = append(f.calls, id)
	time.Sleep(f.takes)
	if f.failures > 0 {
		f.failures--
		return "", errDatabase
	}
	return resultSent, nil
}

func TestJobWorkerFires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		firer := &slowFirer{failures: 2}
		worker := conversation.NewJobWorker(firer, nil, nil)
		handle := func(body string) error { return worker.Handle(t.Context(), nil, []byte(body)) }
		require.NoError(t, handle(`{"kind":"fire","checkin_id":"c1","version":3}`), "a short outage is ridden out")
		require.Equal(t, []string{"c1", "c1", "c1"}, firer.calls)

		for _, garbage := range []string{"not json", "{}", `{"kind":"fire"}`, `{"kind":"dance","checkin_id":"c1"}`} {
			require.True(t, queue.IsTerminal(handle(garbage)), garbage)
		}

		// The longest one delivery can take, with each call to the notification
		// service timing out, has to be over before the queue delivers again.
		for _, timeout := range []time.Duration{0, 10 * time.Second, 15 * time.Second} {
			firer.failures, firer.takes = 1000, timeout
			start := time.Now()
			err := handle(`{"kind":"fire","checkin_id":"c1","version":3}`)
			require.ErrorIs(t, err, errDatabase)
			require.False(t, queue.IsTerminal(err), "it comes back")
			t.Logf("calls of %s: gave up after %s", timeout, time.Since(start))
			require.Less(t, time.Since(start), 51*time.Second)
			require.Greater(t, time.Since(start), 15*time.Second)
		}
	})
}

// upkeep makes passes that report what it is given, then fails if told so.
type upkeep struct {
	more int
	err  error
}

func (u *upkeep) Run(context.Context) (conversation.Report, error) {
	u.more--
	return conversation.Report{More: u.more >= 0}, u.err
}

// Maintenance goes on as one job at a time, so that check-ins get their turn.
func TestMaintenanceQueuesWhatIsLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker, work := &flakyPublisher{}, &upkeep{more: 2}
		worker := conversation.NewJobWorker(nil, work, conversation.NewJobs(broker))
		pass := func() error { return worker.Handle(t.Context(), nil, []byte(`{"kind":"maintain"}`)) }
		for want := 1; want <= 2; want++ {
			require.NoError(t, pass())
			require.Len(t, broker.jobs, want)
			require.Equal(t, conversation.Job{Kind: "maintain"}, broker.jobs[want-1])
		}
		require.NoError(t, pass())
		require.Len(t, broker.jobs, 2, "done")

		// Another hour has its own; jobs that failed must not pile up.
		work.err = errDatabase
		require.NoError(t, pass())
		require.Len(t, broker.jobs, 2)
		work.more = 1
		require.NoError(t, pass(), "the other steps go on")
		require.Len(t, broker.jobs, 3)

		work.more, broker.failures = 1, 1000
		require.ErrorIs(t, pass(), errBroker)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, worker.Handle(ctx, nil, []byte(`{"kind":"maintain"}`)), context.Canceled,
			"a pass cut short by a shutdown comes back")
	})
}

// What the routes queue comes out as the worker reads it.
func TestJobQueueCarriesJobs(t *testing.T) {
	var cfg appconfig.Config
	ctx, svc := frame.NewServiceWithContext(t.Context(), append(conversation.QueueTrustOptions(),
		frame.WithName("overdo-jobs-test"), frame.WithConfig(&cfg), frametests.WithNoopDriver())...)
	t.Cleanup(func() { svc.Stop(context.Background()) })
	got := make(capture, 1)
	svc.Init(ctx, conversation.JobQueueOptions(" mem://overdo.jobs.test ", got)...)
	require.NoError(t, svc.Run(ctx, ""))
	require.NoError(t, conversation.NewJobs(svc.QueueManager()).QueueFire(ctx, "c1", 3))
	select {
	case raw := <-got:
		require.JSONEq(t, `{"kind":"fire","checkin_id":"c1","version":3}`, string(raw))
	case <-time.After(15 * time.Second):
		t.Fatal("nothing arrived")
	}
}
