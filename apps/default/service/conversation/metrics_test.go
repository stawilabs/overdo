package conversation_test

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/rs/xid"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
	"stawi.org/overdo/pkg/metrictest"
)

func (s *InboundSuite) TestTurnMetricsRecorded() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.llm.answers(map[string]business.Intent{"Run a marathon": {Kind: "create_goal", Title: "Run a marathon"}})
		const turns, replies, lag = "overdo_turns_total", "overdo_reply_seconds", "overdo_inbound_lag_seconds"
		count := func(do func()) metrictest.Values {
			before := metrictest.Read(t)
			do()
			return metrictest.Since(t, before, turns, replies, lag)
		}

		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="create_goal",path="llm",status="replied"}`: 1,
			`overdo_reply_seconds{path="llm"}`:                                     1,
			`overdo_inbound_lag_seconds{}`:                                         1,
		}, count(func() { require.NoError(t, e.deliver(xid.New().String(), "alice", "Run a marathon")) }))

		yes := xid.New().String()
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="accept",path="fast",status="replied"}`: 1,
			`overdo_reply_seconds{path="fast"}`:                                1,
			`overdo_inbound_lag_seconds{}`:                                     1,
		}, count(func() {
			require.NoError(t, e.deliver(yes, "alice", "yes"))
			require.NoError(t, e.deliver(yes, "alice", "yes"))
		}), "a message that comes twice is one turn")

		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="log_session",path="llm",status="replied"}`: 1,
			`overdo_reply_seconds{path="llm"}`:                                     1,
		}, count(func() { e.say("alice", "done 30") }), "read without the model, but answered with it; the id has no time")

		later := xid.New().String()
		e.messenger.failures = 1
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="status",path="fast",status="returned"}`: 1,
			`overdo_inbound_lag_seconds{}`:                                      1,
		}, count(func() { require.Error(t, e.deliver(later, "alice", "status")) }))
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="status",path="fast",status="replied"}`: 1,
			`overdo_reply_seconds{path="fast"}`:                                1,
		}, count(func() { require.NoError(t, e.deliver(later, "alice", "status")) }))

		e.messenger.failures, e.messenger.failure = 1, conversation.ErrRefused
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="help",path="fast",status="refused"}`: 1,
		}, count(func() { e.say("alice", "help") }))

		e.llm.down = true
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="deferred",path="llm",status="deferred"}`: 1,
			`overdo_reply_seconds{path="llm"}`:                                   1,
		}, count(func() { e.say("alice", "hm") }))

		e.deps.InboundLimit = 1
		e.handler = conversation.NewInboundHandler(e.deps)
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="slow_down",path="none",status="replied"}`: 1,
			`overdo_reply_seconds{path="none"}`:                                   1,
			`overdo_turns_total{intent="none",path="none",status="dropped"}`:      1,
		}, count(func() {
			e.say("alice", "status")
			require.NoError(t, e.deliver("over-the-limit", "alice", "status"))
		}))
	})
}

// twice delivers the message again while its reply is being sent.
type twice struct {
	conversation.Messenger

	again func()
}

func (m *twice) Send(ctx context.Context, userID, channel, messageID, parentID, text string) error {
	if again := m.again; again != nil {
		m.again = nil
		again()
	}
	return m.Messenger.Send(ctx, userID, channel, messageID, parentID, text)
}

func (s *InboundSuite) TestTurnThatTwoDeliveriesCloseIsCountedOnce() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.llm.down = true
		messenger := &twice{Messenger: e.messenger}
		messenger.again = func() { require.NoError(t, e.deliver("m1", "alice", "hm")) }
		e.deps.Messenger = messenger
		e.handler = conversation.NewInboundHandler(e.deps)
		before := metrictest.Read(t)
		require.NoError(t, e.deliver("m1", "alice", "hm"))
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="deferred",path="llm",status="deferred"}`: 1,
		}, metrictest.Since(t, before, "overdo_turns_total"))
	})
}

// An answer that took the model is no quick one, also when another delivery sends it.
func (s *InboundSuite) TestPathOutlivesADelivery() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.goal("Run")
		before := metrictest.Read(t)
		e.messenger.failures = 1
		require.Error(t, e.deliver("m1", "alice", "next"))
		require.NoError(t, e.deliver("m1", "alice", "next"))
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="propose",path="llm",status="returned"}`: 1,
			`overdo_turns_total{intent="propose",path="llm",status="replied"}`:  1,
		}, metrictest.Since(t, before, "overdo_turns_total"))

		ok, err := e.repos.LLMUsage.Reserve(e.ctx, "alice", time.Now().UTC(), 1)
		require.NoError(t, err)
		require.True(t, ok)
		e.deps.Coach = business.NewCoachService(e.events, e.repos.Goal, e.repos.LLMUsage, e.llm, nil, 1)
		e.handler = conversation.NewInboundHandler(e.deps)
		before = metrictest.Read(t)
		e.say("alice", "next")
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="propose",path="fast",status="replied"}`: 1,
		}, metrictest.Since(t, before, "overdo_turns_total"), "over the day's limit nobody is asked")
	})
}

func (s *InboundSuite) TestUnreadableCheckinsAreCounted() {
	s.run(func(t *testing.T, e *inboundEnv) {
		before := metrictest.Read(t)
		require.Error(t, conversation.NewCheckinIngester(e.repos.Checkin, nil, 0).Handle(e.ctx, nil, []byte("?")))
		require.Error(t, conversation.NewJobWorker(nil, nil, nil).Handle(e.ctx, nil, []byte("?")))
		require.Error(t, conversation.NewJobWorker(nil, nil, nil).Handle(e.ctx, nil, []byte(`{"kind":"fire"}`)))
		require.Equal(t, metrictest.Values{`overdo_checkins_total{kind="unknown",result="given_up"}`: 3},
			metrictest.Since(t, before, "overdo_checkins_total"))
	})
}

func (s *InboundSuite) TestWaitingMessageIsNoFailure() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.fail.busy = func(string) bool { return true }
		before := metrictest.Read(t)
		require.Error(t, e.deliver("m1", "alice", "status"))
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="none",path="none",status="waiting"}`: 1,
		}, metrictest.Since(t, before, "overdo_turns_total"))
	})
}

func (s *InboundSuite) TestInboundGivenUpIsCounted() {
	s.run(func(t *testing.T, e *inboundEnv) {
		before := metrictest.Read(t)
		require.True(t, queue.IsTerminal(e.handler.Handle(e.ctx, headers(), []byte("not a notification"))))
		require.NoError(t, e.deliver("m1", "", "hello"))
		require.NoError(t, e.handler.Handle(e.ctx, nil, body(t, message("m2", "alice", "hello"))))
		require.Equal(t, metrictest.Values{
			`overdo_inbound_given_up_total{reason="undecodable"}`: 1,
			`overdo_inbound_given_up_total{reason="unaddressed"}`: 1,
			`overdo_inbound_given_up_total{reason="partition"}`:   1,
		}, metrictest.Since(t, before, "overdo_inbound_given_up_total", "overdo_turns_total"))
	})
}

// People choose the time in the ids of their messages.
func (s *InboundSuite) TestLagIgnoresImpossibleTimes() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		before := metrictest.Read(t)
		for _, at := range []time.Time{time.Unix(0, 0), time.Now().Add(time.Hour)} {
			require.NoError(t, e.deliver(xid.NewWithTime(at).String(), "alice", "help"))
		}
		require.Empty(t, metrictest.Since(t, before, "overdo_inbound_lag_seconds"))
	})
}

func (s *InboundSuite) TestCheckinMetricsRecorded() {
	s.run(func(t *testing.T, e *inboundEnv) {
		before := metrictest.Read(t)
		_, _, c := e.block()
		e.fires(c, resultSent)
		e.fires(c, resultSent)
		_, err := e.firer.Fire(e.ctx, "gone", 1)
		require.NoError(t, err)
		e.fail.next("claim message")
		_, err = e.fire(e.planned(c.GoalID, models.CheckinBlockFollowup))
		require.Error(t, err)
		require.Equal(t, metrictest.Values{
			`overdo_checkins_total{kind="stalled_checkin",result="scheduled"}`: 1,
			`overdo_checkins_total{kind="review_due",result="scheduled"}`:      1,
			`overdo_checkins_total{kind="block_start",result="scheduled"}`:     1,
			`overdo_checkins_total{kind="block_start",result="sent"}`:          1,
			`overdo_checkins_total{kind="block_followup",result="scheduled"}`:  1,
			`overdo_checkins_total{kind="unknown",result="stale"}`:             1,
			`overdo_checkins_total{kind="block_followup",result="failed"}`:     1,
		}, metrictest.Since(t, before, "overdo_checkins_total"), "a check-in that is fired again was sent once")
	})
}

// The message is out, whatever fails after it.
func (s *InboundSuite) TestSentCheckinIsCountedOnce() {
	s.run(func(t *testing.T, e *inboundEnv) {
		_, _, c := e.block()
		e.fail.next("schedule") // the follow-up
		before := metrictest.Read(t)
		e.now = c.DueAt
		_, err := e.firer.Fire(e.ctx, c.GetID(), c.Version)
		require.Error(t, err)
		e.fires(c, resultSent)
		require.InDelta(
			t,
			1,
			metrictest.Since(t, before, "overdo_checkins_total")[`overdo_checkins_total{kind="block_start",result="sent"}`],
			0,
		)
	})
}

func (s *InboundSuite) TestIngestFailuresAreCounted() {
	s.run(func(t *testing.T, e *inboundEnv) {
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		before := metrictest.Read(t)
		trustage := &recordingIngester{failures: 1}
		require.Error(t, e.ingest(trustage, e.queue.of(c.GetID())[0], time.Nanosecond))
		require.NoError(t, e.ingest(trustage, e.queue.of(c.GetID())[0], time.Nanosecond))
		require.Equal(t, metrictest.Values{`overdo_checkin_ingest_failures_total{}`: 1},
			metrictest.Since(t, before, "overdo_checkin_ingest_failures_total"))
	})
}

func (s *InboundSuite) TestMaintenanceRunsAreCounted() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.now = time.Now()
		runs := func(deps conversation.MaintainerDeps) metrictest.Values {
			t.Helper()
			deps.Planner, deps.Workers = e.planner, e.workers
			before := metrictest.Read(t)
			_, _ = conversation.NewMaintainer(deps).Run(e.ctx)
			return metrictest.Since(t, before, "overdo_maintenance_runs_total")
		}
		require.Equal(t, metrictest.Values{`overdo_maintenance_runs_total{result="success"}`: 1},
			runs(conversation.MaintainerDeps{Retention: e.repos.Retention}))
		require.Equal(t, metrictest.Values{`overdo_maintenance_runs_total{result="out_of_time"}`: 1},
			runs(conversation.MaintainerDeps{Retention: slowRetention{}, PassBudget: time.Second}))
		require.Equal(t, metrictest.Values{`overdo_maintenance_runs_total{result="failure"}`: 1},
			runs(conversation.MaintainerDeps{Retention: slowRetention{deletes: true}, PassBudget: time.Second}),
			"it got nothing done")

		broken := e.repos.Retention
		e.goal("Run")
		e.age(&models.Checkin{}, "modified_at", e.now.Add(-11*time.Minute))
		e.queue.down = true
		require.Equal(t, metrictest.Values{`overdo_maintenance_runs_total{result="failure"}`: 1},
			runs(conversation.MaintainerDeps{Retention: broken}))
		require.InDelta(t, 2, metrictest.Read(t)[`overdo_retention_backlog{step="republish"}`], 0)
		require.Equal(t, metrictest.Values{`overdo_maintenance_runs_total{result="failure"}`: 1},
			runs(conversation.MaintainerDeps{Retention: slowRetention{}, PassBudget: time.Second}),
			"a step failed, and then the time ran out")
	})
}

func (s *InboundSuite) TestWaitingCalendarWorkIsRecorded() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.goal("Write")
		e.say("alice", "next")
		e.say("alice", "yes")
		e.worker.Planner = e.planner
		e.google.fail = []error{&calendar.ThrottledError{RetryAfter: time.Hour}}
		before := metrictest.Read(t)
		require.NoError(t, e.work())
		require.Equal(t, metrictest.Values{`overdo_calendar_waiting_seconds{}`: 1},
			metrictest.Since(t, before, "overdo_calendar_waiting_seconds"))
	})
}

// replacedWork gives each piece of work to a second worker right after the first.
type replacedWork struct {
	repository.CalendarWorkRepository
}

func (w replacedWork) Begin(ctx context.Context, work *models.Checkin, now time.Time) (*models.Checkin, error) {
	begun, err := w.CalendarWorkRepository.Begin(ctx, work, now)
	if err == nil {
		_, err = w.CalendarWorkRepository.Begin(ctx, work, now.Add(5*time.Minute))
	}
	return begun, err
}

// What a replaced worker could not do does not wait: the other one has it.
func (s *InboundSuite) TestReplacedWorkerRecordsNoWaiting() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.worker.Planner = e.planner
		id, op := e.agreedBy("alice", models.CalendarProviderGoogle, "Write")
		e.cal.Work = replacedWork{e.repos.CalendarWork}
		e.google.fail = []error{&calendar.ThrottledError{RetryAfter: time.Hour}}
		before := metrictest.Read(t)
		require.NoError(t, conversation.NewBookingWorker(e.worker).Handle(e.ctx, nil, op))
		require.Empty(t, e.google.fail, "the first worker was refused")
		require.Equal(t, models.CheckinWorking, e.waiting(id).Status)
		require.Empty(t, metrictest.Since(t, before, "overdo_calendar_waiting_seconds", "overdo_checkins_total"))
	})
}

// No label may hold anything but a word from a small fixed set: not who, not about
// what, and nothing that people or providers wrote. Frame's own business metrics add
// the tenant, so they are not used here.
func (s *InboundSuite) TestMetricLabelsAreFixedWords() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		e.say("alice", "next")
		e.fires(e.planned(goalID, models.CheckinStalled), resultSent)
		_, err := e.maintainer(0).Run(e.rest())
		require.NoError(t, err)

		label := regexp.MustCompile(`(\w+)="([^"]*)"`)
		seen := map[string]bool{}
		for _, series := range slices.Collect(maps.Keys(metrictest.Read(t))) {
			if !strings.HasPrefix(series, "overdo_") {
				continue
			}
			for _, l := range label.FindAllStringSubmatch(series, -1) {
				seen[l[1]] = true
				require.Regexp(t, `^[a-z_]{2,24}$`, l[2], series)
			}
		}
		allowed := []string{
			"path", "intent", "status", "reason", "kind", "result", "step", "outcome", "provider", "op",
		}
		for name := range seen {
			require.Contains(t, allowed, name)
		}
	})
}

// Each message that Overdo hands over is counted in one place, whatever it is about.
func TestSendsAreCounted(t *testing.T) {
	fake, client := newFakeNotifier(t)
	m := conversation.NewMessenger(client, testRoutes, "chat")
	for outcome, code := range map[string]connect.Code{
		"sent": 0, "refused": connect.CodeInvalidArgument, "failed": connect.CodeUnavailable,
	} {
		fake.mu.Lock()
		fake.code = code
		fake.mu.Unlock()
		before := metrictest.Read(t)
		_ = m.Send(t.Context(), "alice", "chat", xid.New().String(), "", "hi")
		require.Equal(t, metrictest.Values{`overdo_sends_total{outcome="` + outcome + `"}`: 1},
			metrictest.Since(t, before, "overdo_sends_total"))
	}
}
