package conversation_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/pkg/metrictest"
)

// retrying gives deliveries d to get past a short problem.
func (e *inboundEnv) retrying(d time.Duration) {
	e.deps.RetryFor = d
	e.handler = conversation.NewInboundHandler(e.deps)
}

// go delivers in the background.
func (e *inboundEnv) background(id, text string) <-chan error {
	e.t.Helper()
	done := make(chan error, 1)
	raw := body(e.t, message(id, "alice", text))
	go func() { done <- e.handler.Handle(e.ctx, headers(), raw) }()
	return done
}

// blockProposals makes the first proposal wait: started closes once it is being
// worked on, and it finishes when release is closed.
func (e *inboundEnv) blockProposals() (<-chan struct{}, chan<- struct{}) {
	started, release := make(chan struct{}), make(chan struct{})
	first := true
	e.llm.proposing = func() {
		e.llm.mu.Lock()
		mine := first
		first = false
		e.llm.mu.Unlock()
		if mine {
			close(started)
			<-release
		}
	}
	return started, release
}

func (s *InboundSuite) TestSecondMessageWaitsForTheFirst() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		e.messenger.sent = nil
		e.retrying(20 * time.Second)
		started, release := e.blockProposals()

		first := e.background("m1", "next")
		<-started
		second := e.background("m2", "yes")
		select {
		case err := <-second:
			t.Fatalf("the second message did not wait: %v", err)
		case <-time.After(700 * time.Millisecond):
		}
		close(release)
		require.NoError(t, <-first)
		require.NoError(t, <-second)

		sent := e.messenger.Sent()
		require.Len(t, sent, 2)
		require.Contains(t, sent[0].text, "shall I hold it?")
		require.Contains(t, sent[1].text, "Great, it's a plan for today 12:15", "the yes is to what was just offered")
		require.Equal(t, 1, e.countEvents(goal.GetID())[models.EventTaskAccepted])
	})
}

// A message that has to wait too long goes back to the queue, unharmed.
func (s *InboundSuite) TestWaitingForTheFirstMessageEnds() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		e.retrying(600 * time.Millisecond)
		started, release := e.blockProposals()
		first := e.background("m1", "next")
		<-started

		require.Error(t, e.deliver("m2", "alice", "done 20"))
		require.Zero(t, e.countEvents(goal.GetID())[models.EventSessionCompleted])
		close(release)
		require.NoError(t, <-first)
		require.Contains(t, e.say("alice", "yes"), "it's a plan")
		require.NoError(t, e.deliver("m2", "alice", "done 20"))
	})
}

// An attempt that stalls past its lease is replaced. When it wakes up, it must
// not write over what happened since.
func (s *InboundSuite) TestAttemptThatLostItsLeaseWritesNothing() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		e.messenger.sent = nil
		started, release := e.blockProposals()
		stalled := e.background("m1", "next")
		<-started

		e.now = e.now.Add(4 * time.Minute)
		require.NoError(t, e.deliver("m1", "alice", "next"))
		require.Contains(t, e.say("alice", "yes"), "it's a plan")
		state, turn := e.state(), e.turn("m1")

		close(release)
		require.Error(t, <-stalled)
		require.Equal(t, state, e.state())
		require.Equal(t, turn, e.turn("m1"))
		require.Len(t, e.messenger.Sent(), 2)
		require.Equal(t, 1, e.countEvents(goal.GetID())[models.EventTaskProposed])
	})
}

// Two slow model calls in one turn outlast one lease.
func (s *InboundSuite) TestSlowTurnKeepsItsLease() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.messenger.sent = nil
		e.llm.interpret = func(context.Context, *business.InterpretInput) (*business.Intent, error) {
			e.now = e.now.Add(2 * time.Minute)
			return &business.Intent{Kind: "create_goal", Title: "Learn Spanish"}, nil
		}
		started, release := e.blockProposals()
		first := e.background("m1", "I want to learn Spanish")
		<-started
		e.now = e.now.Add(2 * time.Minute)
		require.Error(t, e.deliver("m1", "alice", "I want to learn Spanish"), "still being worked on")
		require.Error(t, e.deliver("m2", "alice", "yes"))
		close(release)
		require.NoError(t, <-first)
		require.Len(t, e.messenger.Sent(), 1)
	})
}

func (s *InboundSuite) TestYesIsOnlyToTheStepThatWasOffered() {
	for _, answer := range []string{"yes", "no"} {
		s.Run(answer, func() {
			s.run(func(t *testing.T, e *inboundEnv) {
				e.llm.steps = []string{"Outline chapter 2", "Email the supervisor"}
				e.start()
				goal := e.goal("Thesis")
				require.Contains(t, e.say("alice", "next"), "outline chapter 2")
				_, err := e.coach.ProposeNextAction(e.rest(), "alice", goal.GetID(), "")
				require.NoError(t, err)
				before := e.countEvents(goal.GetID())

				reply := e.say("alice", answer)
				require.Contains(
					t,
					reply,
					"email the supervisor, about 45 min.\nToday 12:15 works — shall I hold it?",
				)
				require.Equal(t, before, e.countEvents(goal.GetID()), "nothing changed")

				e.say("alice", answer)
				after := e.countEvents(goal.GetID())
				require.Equal(t, 1, after[models.EventTaskAccepted]+after[models.EventTaskRejected])
			})
		})
	}
}

// A "yes" before anything was offered here shows what it would be a yes to.
func (s *InboundSuite) TestYesWithoutAnOfferShowsTheStep() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Thesis")
		_, err := e.coach.ProposeNextAction(e.rest(), "alice", goal.GetID(), "")
		require.NoError(t, err)
		require.Contains(t, e.say("alice", "yes"), "do the next thing, about 45 min.")
		require.Zero(t, e.countEvents(goal.GetID())[models.EventTaskAccepted])
		require.Contains(t, e.say("alice", "yes"), "it's a plan for today 12:15")
	})
}

// Whatever write a turn dies at, its redelivery completes it exactly once.
func (s *InboundSuite) TestEveryEffectIsReplayed() {
	e0 := business.Intent{Kind: "pause", GoalRef: "Run"}
	tests := []struct {
		name   string
		fail   string
		intent business.Intent
		check  func(t *testing.T, e *inboundEnv)
	}{
		{"goal created", "append goal.created", business.Intent{Kind: "create_goal", Title: "Swim"},
			func(t *testing.T, e *inboundEnv) {
				goals, err := e.goals.ListGoals(e.rest(), "alice", "")
				require.NoError(t, err)
				require.Len(t, goals, 2)
				for _, g := range goals {
					require.Equal(t, 1, e.countEvents(g.GetID())[models.EventGoalCreated], g.Title)
				}
				require.Contains(t, e.messenger.Sent()[0].text, "Let's start small")
			}},
		{"goal paused", "append goal.paused", e0, checkPausedOnce},
		{"state saved", "save state", e0, checkPausedOnce},
		{"turn applied", "mark applied", e0, checkPausedOnce},
		{"conversation stopped", "set status", business.Intent{Kind: "stop"},
			func(t *testing.T, e *inboundEnv) {
				conv, err := e.repos.Conversation.Get(e.ctx, "alice")
				require.NoError(t, err)
				require.Equal(t, models.ConversationStopped, conv.Status)
			}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.run(func(t *testing.T, e *inboundEnv) {
				e.start()
				e.goal("Run")
				e.messenger.sent = nil
				e.llm.answers(map[string]business.Intent{"my words": tt.intent})
				e.fail.next(tt.fail)
				require.ErrorIs(t, e.deliver("m1", "alice", "my words"), errDatabase)
				require.NoError(t, e.deliver("m1", "alice", "my words"))
				require.NoError(t, e.deliver("m1", "alice", "my words"))
				require.Len(t, e.messenger.Sent(), 1)
				require.Len(t, e.llm.Inputs(), 1, "understood once")
				tt.check(t, e)
			})
		})
	}
}

func checkPausedOnce(t *testing.T, e *inboundEnv) {
	t.Helper()
	goal := e.onlyGoal()
	require.Equal(t, models.GoalStatusPaused, goal.Status)
	require.Equal(t, 1, e.countEvents(goal.GetID())[models.EventGoalPaused])
	require.Contains(t, e.messenger.Sent()[0].text, "Paused “Run”")
}

// crashedPause leaves a "pause" that was understood but not finished.
func (e *inboundEnv) crashedPause() {
	e.t.Helper()
	e.crashedPauseOf("m1")
}

func (e *inboundEnv) crashedPauseOf(id string) {
	e.t.Helper()
	e.llm.answers(map[string]business.Intent{
		"pause running":  {Kind: "pause", GoalRef: "Run"},
		"resume running": {Kind: "resume", GoalRef: "Run"},
	})
	e.fail.next("append goal.paused")
	require.ErrorIs(e.t, e.deliver(id, "alice", "pause running"), errDatabase)
}

func (s *InboundSuite) TestCrashedPauseThenResumeEndsActive() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.goal("Run")
		e.messenger.sent = nil
		e.crashedPause()

		require.NoError(t, e.deliver("m2", "alice", "resume running"))
		require.NoError(t, e.deliver("m1", "alice", "pause running"))

		goal := e.onlyGoal()
		require.Equal(t, models.GoalStatusActive, goal.Status)
		events := e.countEvents(goal.GetID())
		require.Equal(t, 1, events[models.EventGoalPaused])
		require.Equal(t, 1, events[models.EventGoalResumed])
		sent := e.messenger.Sent()
		require.Len(t, sent, 2, "each message is answered once")
		require.Contains(t, sent[0].text, "Paused “Run”")
		require.Contains(t, sent[1].text, "“Run” is active again")
	})
}

// An unfinished message is only finished as the tenancy it was written in.
func (s *InboundSuite) TestUnfinishedMessageStaysInItsPartition() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.deps.Partitions = append(e.deps.Partitions, "tenant-b/partition-b")
		e.handler = conversation.NewInboundHandler(e.deps)
		e.start()
		e.goal("Run")
		e.crashedPause()
		elsewhere := headers()
		elsewhere["X-TENANT_ID"], elsewhere["X-PARTITION_ID"] = "tenant-b", "partition-b"
		require.NoError(t, e.handler.Handle(e.ctx, elsewhere, body(t, message("m2", "alice", "stop"))))
		require.Equal(t, models.TurnReceived, e.turn("m1").Status)
	})
}

// Coming back after something newer was done, an old message would undo it.
func (s *InboundSuite) TestOldMessageDoesNotUndoANewerOne() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.goal("Run")
		e.messenger.sent = nil
		e.crashedPause()
		require.NoError(t, e.db.DB(e.ctx, false).Exec(
			"UPDATE conversation_turns SET created_at = created_at - INTERVAL '11 minutes' WHERE message_id = 'm1'").
			Error)

		require.NoError(t, e.deliver("m2", "alice", "resume running"))
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
		require.NoError(t, e.deliver("m1", "alice", "pause running"))
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
		require.Equal(t, models.TurnDeferred, e.turn("m1").Status)
		sent := e.messenger.Sent()
		require.Len(t, sent, 2)
		require.Equal(t, "I answered your later message first, so I skipped “pause running”. "+
			"Send it again if you still want it.", sent[1].text)
	})
}

// A newer message that took effect but was not marked applied counts as newer
// too: its retry does nothing, so it could not put right what an old one undid.
func (s *InboundSuite) TestOldMessageDoesNotUndoANewerOneStillUnmarked() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.goal("Run")
		const old = "please\npause running, as my knee hurts quite a lot today"
		e.llm.answers(map[string]business.Intent{
			"pause running":  {Kind: "pause", GoalRef: "Run"},
			old:              {Kind: "pause", GoalRef: "Run"},
			"resume running": {Kind: "resume", GoalRef: "Run"},
		})
		e.say("alice", "pause running")
		e.messenger.sent = nil
		e.fail.next("save plan")
		require.ErrorIs(t, e.deliver("m1", "alice", old), errDatabase)
		e.fail.next("mark applied")
		require.ErrorIs(t, e.deliver("m2", "alice", "resume running"), errDatabase)
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)

		require.NoError(t, e.deliver("m1", "alice", old))
		require.NoError(t, e.deliver("m2", "alice", "resume running"))
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
		sent := e.messenger.Sent()
		require.Len(t, sent, 2)
		require.Contains(t, sent[0].text, "I skipped “please pause running, as my knee hurts q…”.")
		require.Contains(t, sent[1].text, "“Run” is active again")
	})
}

// A photo has no words to quote.
func (s *InboundSuite) TestSkippedMessageWithoutText() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.messenger.sent = nil
		e.fail.next("save plan")
		require.ErrorIs(t, e.deliver("m1", "alice", ""), errDatabase)
		e.say("alice", "help")
		require.NoError(t, e.deliver("m1", "alice", ""))
		require.Equal(t, "I answered your later message first, so I skipped the one before it. "+
			"Send it again if you still want it.", e.messenger.Sent()[1].text)
	})
}

func (s *InboundSuite) TestShortOutagesAreRiddenOut() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		e.messenger.sent = nil
		e.retrying(20 * time.Second)

		e.fail.next("append session.completed")
		e.messenger.failures = 2
		require.NoError(t, e.deliver("m1", "alice", "done 30"))
		require.Equal(t, models.TurnReplied, e.turn("m1").Status)
		require.Equal(t, 1, e.countEvents(goal.GetID())[models.EventSessionCompleted])
		sent := e.messenger.Sent()
		require.Len(t, sent, 3)
		require.Equal(t, sent[0], sent[2], "the same reply each time")

		ctx, cancel := context.WithCancel(e.ctx)
		cancel()
		started := time.Now()
		require.Error(t, e.handler.Handle(ctx, headers(), body(t, message("m2", "alice", "done 30"))))
		require.Less(t, time.Since(started), 5*time.Second, "a stopping service does not wait")
	})
}

// On a channel Overdo cannot send on, the answer goes where the person was before.
func (s *InboundSuite) TestUnknownChannelAnswersOnTheStoredOne() {
	s.run(func(t *testing.T, e *inboundEnv) {
		require.NoError(t, e.starter.Start(e.rest(), "alice", "Africa/Nairobi", "sms"))
		n := message("m1", "alice", "help")
		n.Type = "telegraph"
		require.NoError(t, e.handler.Handle(e.ctx, headers(), body(t, n)))
		sent := e.messenger.Sent()
		require.Equal(t, "sms", sent[len(sent)-1].channel)
	})
}

func (s *InboundSuite) TestResumingAGoalKeepsTheSilence() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.goal("Run")
		e.llm.answers(map[string]business.Intent{
			"pause running":  {Kind: "pause", GoalRef: "Run"},
			"resume running": {Kind: "resume", GoalRef: "Run"},
		})
		status := func() string {
			conv, err := e.repos.Conversation.Get(e.ctx, "alice")
			require.NoError(t, err)
			return conv.Status
		}
		e.say("alice", "pause running")
		e.say("alice", "stop")
		reply := e.say("alice", "resume running")
		require.Contains(t, reply, "“Run” is active again.")
		require.Contains(t, reply, "I still won't write to you first")
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
		require.Equal(t, models.ConversationStopped, status(), "nobody asked for that to end")
		e.say("alice", "resume")
		require.Equal(t, models.ConversationActive, status())
	})
}

// "Try again" would make the person answer, and record, the same review twice.
func (s *InboundSuite) TestReviewIsSavedWithoutTheCoach() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		e.llm.interpret = func(context.Context, *business.InterpretInput) (*business.Intent, error) {
			e.llm.mu.Lock()
			e.llm.down = true // from here on
			e.llm.mu.Unlock()
			return &business.Intent{Kind: "review_answer", Text: "mornings work"}, nil
		}
		reply := e.say("alice", "mornings work best for me")
		require.Contains(t, reply, "your review is saved")
		require.NotContains(t, reply, "try again")
		require.Equal(t, models.TurnReplied, e.turn("auto-1").Status)
		require.Equal(t, 1, e.countEvents(goal.GetID())[models.EventReviewCompleted])
	})
}

// arrived returns once message id has its turn.
func (e *inboundEnv) arrived(id string) {
	e.t.Helper()
	require.Eventually(e.t, func() bool {
		_, err := e.repos.Turn.Get(e.ctx, id)
		return err == nil
	}, 10*time.Second, 5*time.Millisecond)
}

// However their retries fall, waiting messages are taken in the order they came.
func (s *InboundSuite) TestWaitingMessagesKeepTheirOrder() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.goal("Run")
		e.messenger.sent = nil
		e.llm.answers(map[string]business.Intent{
			"pause running":  {Kind: "pause", GoalRef: "Run"},
			"resume running": {Kind: "resume", GoalRef: "Run"},
		})
		e.retrying(25 * time.Second)
		// The older message finds the person busy a little longer, so the newer
		// one is the first to try.
		var unlucky atomic.Bool
		unlucky.Store(true)
		e.fail.busy = func(id string) bool { return id == "m2" && unlucky.Load() }
		started, release := e.blockProposals()

		first := e.background("m1", "next")
		<-started
		second := e.background("m2", "pause running")
		e.arrived("m2")
		third := e.background("m3", "resume running")
		e.arrived("m3")
		close(release)
		require.NoError(t, <-first)
		select {
		case err := <-third:
			t.Errorf("the newer message did not wait: %v", err)
		case <-time.After(5 * time.Second):
		}
		unlucky.Store(false)
		require.NoError(t, <-second)
		if !t.Failed() {
			require.NoError(t, <-third)
		}

		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
		sent := e.messenger.Sent()
		require.Len(t, sent, 3)
		require.Contains(t, sent[1].text, "Paused “Run”")
		require.Contains(t, sent[2].text, "“Run” is active again")
	})
}

// A message whose delivery died is nobody's turn to wait for, and when it comes
// back it does not undo what was done meanwhile.
func (s *InboundSuite) TestDeadMessageDoesNotHoldUpANewerOne() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.goal("Run")
		e.messenger.sent = nil
		_, _, err := e.repos.Turn.Insert(e.rest(), &models.Turn{
			MessageID: "m1", UserID: "alice", Channel: "chat", LeasedUntil: e.now.Add(3 * time.Minute),
		})
		require.NoError(t, err)
		require.Error(t, e.deliver("m2", "alice", "pause"), "it may still be worked on")
		e.now = e.now.Add(4 * time.Minute)
		require.NoError(t, e.deliver("m2", "alice", "pause"))
		require.NoError(t, e.deliver("m1", "alice", "resume"))
		require.Equal(t, models.TurnDeferred, e.turn("m1").Status)

		_, _, err = e.repos.Turn.Insert(e.rest(), &models.Turn{
			MessageID: "old", UserID: "alice", Channel: "chat", LeasedUntil: e.now.Add(3 * time.Minute),
		})
		require.NoError(t, err)
		require.NoError(t, e.db.DB(e.ctx, false).Exec(
			"UPDATE conversation_turns SET created_at = created_at - INTERVAL '11 minutes' WHERE message_id = 'old'").
			Error)
		require.NoError(t, e.deliver("m3", "alice", "status"), "nor is one from over 10 minutes ago")
	})
}

const burstText = "That was a lot at once. I'm answering the first ones; please send the rest again."

// One person's burst must not take every worker, nor every place in the queue.
func (s *InboundSuite) TestOnlyAFewMessagesOfAPersonWait() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		e.messenger.sent = nil
		minutes := map[string]int{"ran 1": 1, "ran 2": 2, "ran 3": 3, "ran 9": 9}
		e.llm.interpret = func(_ context.Context, in *business.InterpretInput) (*business.Intent, error) {
			return &business.Intent{Kind: "log_session", Minutes: minutes[in.Text], Text: in.Text}, nil
		}
		e.retrying(20 * time.Second)
		started, release := e.blockProposals()
		pending := []<-chan error{e.background("m0", "next")}
		<-started
		for _, n := range []string{"1", "2", "3"} {
			pending = append(pending, e.background("m"+n, "ran "+n))
			e.arrived("m" + n)
		}

		before := metrictest.Read(t)
		e.messenger.failures = 1 // the notice is cut short once
		at := time.Now()
		require.NoError(t, e.deliver("m4", "alice", "ran 4"))
		for _, id := range []string{"m4", "m5", "m6", "m6"} {
			require.NoError(t, e.deliver(id, "alice", "ran 5"))
		}
		require.Less(t, time.Since(at), 5*time.Second, "closed at once")
		var told []string
		for _, m := range e.messenger.Sent() {
			told = append(told, m.text)
		}
		require.Equal(t, []string{burstText, burstText}, told, "the failed send and its retry")
		require.Equal(t, models.TurnReplied, e.turn("m4").Status)
		require.Equal(t, models.TurnDropped, e.turn("m5").Status)
		require.Equal(t, metrictest.Values{
			`overdo_turns_total{intent="burst",path="none",status="replied"}`: 1,
			`overdo_turns_total{intent="burst",path="none",status="dropped"}`: 2,
		}, metrictest.Since(t, before, "overdo_turns_total"))

		// Silence is asked for twice. The second takes the place of the first.
		pending = append(pending, e.background("stop1", "stop"))
		e.arrived("stop1")
		require.NoError(t, e.deliver("m7", "alice", "ran 7"))
		pending = append(pending, e.background("stop2", "Stop!"))
		require.Eventually(t, func() bool { return e.turn("stop1").Status == models.TurnDropped },
			10*time.Second, 20*time.Millisecond)

		close(release)
		for _, done := range pending {
			require.NoError(t, <-done)
		}
		var read []string
		for _, in := range e.llm.Inputs() {
			read = append(read, in.Text)
		}
		require.Equal(t, []string{"ran 1", "ran 2", "ran 3"}, read)
		require.Equal(t, 3, e.countEvents(goal.GetID())[models.EventSessionCompleted])
		conv, err := e.repos.Conversation.Get(e.ctx, "alice")
		require.NoError(t, err)
		require.Equal(t, models.ConversationStopped, conv.Status)

		require.NoError(t, e.deliver("m9", "alice", "ran 9"))
		require.Equal(t, 4, e.countEvents(goal.GetID())[models.EventSessionCompleted])
	})
}

// What has waited before is not turned away when it comes back among many, and a stop
// replaces only those right before it.
func (s *InboundSuite) TestMessagesThatWaitedKeepTheirPlace() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.messenger.sent = nil
		insert := func(id, intent string) {
			_, _, err := e.repos.Turn.Insert(e.rest(), &models.Turn{
				MessageID:   id,
				UserID:      "alice",
				Channel:     "chat",
				Intent:      intent,
				LeasedUntil: e.now.Add(3 * time.Minute),
			})
			require.NoError(t, err)
		}
		busy := true
		e.fail.busy = func(string) bool { return busy }
		require.Error(t, e.deliver("stop0", "alice", "stop"), "back to the queue")
		for _, id := range []string{"a", "b", "c", "d"} {
			insert(id, "")
		}
		require.Error(t, e.deliver("stop1", "alice", "stop"), "other messages come between")
		require.Equal(t, models.TurnReceived, e.turn("stop0").Status)
		require.Error(t, e.deliver("stop2", "alice", "stop"))
		require.Equal(t, models.TurnDropped, e.turn("stop1").Status, "although it is back in the queue")
		require.Equal(t, models.TurnReceived, e.turn("stop0").Status)
		_, _, err := e.repos.Turn.Insert(e.rest(), &models.Turn{MessageID: "w", UserID: "alice", Channel: "chat"})
		require.NoError(t, err)
		require.Error(t, e.deliver("w", "alice", "status"))
		require.Equal(t, models.TurnReceived, e.turn("w").Status)

		busy, e.now = false, e.now.Add(4*time.Minute)
		require.NoError(t, e.deliver("stop1", "alice", "stop"))
		require.Empty(t, e.messenger.Sent())
		require.NoError(t, e.deliver("stop2", "alice", "stop"))
		require.Len(t, e.messenger.Sent(), 1)
	})
}

// However often a person changes their mind while a message is being worked on, only
// the last stop or resume waits, and it is what they are told.
func (s *InboundSuite) TestOnlyTheLastStopOrResumeOfABurstWaits() {
	for last, want := range map[string]string{
		"stop": models.ConversationStopped, "resume": models.ConversationActive,
	} {
		s.run(func(t *testing.T, e *inboundEnv) {
			e.start()
			e.goal("Run")
			e.retrying(25 * time.Second)
			started, release := e.blockProposals()
			pending := []<-chan error{e.background("m0", "next")}
			<-started
			send := func(id, text string) {
				pending = append(pending, e.background(id, text))
				e.arrived(id)
			}
			for i := range 3 {
				send(fmt.Sprintf("w%d", i), "status")
			}
			e.messenger.sent = nil
			const many = 30 // more than the limit for a person
			words := []string{"stop", "resume"}
			if last == "stop" {
				words = []string{"resume", "stop"}
			}
			for i := range many {
				send(fmt.Sprintf("s%d", i), words[i%2])
			}
			received := func() int64 {
				var n int64
				require.NoError(t, e.db.DB(e.ctx, true).Model(&models.Turn{}).
					Where("status = ? AND message_id LIKE 's%'", models.TurnReceived).Count(&n).Error)
				return n
			}
			require.Eventually(t, func() bool { return received() == 1 }, 15*time.Second, 50*time.Millisecond)
			require.Equal(t, models.TurnReceived, e.turn(fmt.Sprintf("s%d", many-1)).Status)
			close(release)
			for _, done := range pending {
				require.NoError(t, <-done)
			}

			conv, err := e.repos.Conversation.Get(e.ctx, "alice")
			require.NoError(t, err)
			require.Equal(t, want, conv.Status)
			replies := 0
			for _, m := range e.messenger.Sent() {
				if strings.HasPrefix(m.parent, "s") {
					replies++
				}
			}
			require.Equal(t, 1, replies)
			require.Equal(t, models.TurnReplied, e.turn(fmt.Sprintf("s%d", many-1)).Status)
			require.Equal(t, last, e.turn(fmt.Sprintf("s%d", many-1)).Intent)
		})
	}
}

// A stop that comes back after newer messages is still done, unless one of those
// ended the silence it asks for.
func (s *InboundSuite) TestLateStopIsStillHeard() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		status := func() string {
			conv, err := e.repos.Conversation.Get(e.ctx, "alice")
			require.NoError(t, err)
			return conv.Status
		}
		e.fail.busy = func(id string) bool { return strings.HasPrefix(id, "stop") }
		require.Error(t, e.deliver("stop1", "alice", "stop"))
		require.Error(t, e.deliver("stop2", "alice", "stop"))
		e.say("alice", "status")
		e.fail.busy = nil
		require.NoError(t, e.deliver("stop1", "alice", "stop"))
		require.Equal(t, models.ConversationStopped, status())
		require.Equal(t, models.TurnReplied, e.turn("stop1").Status)
		e.say("alice", "resume")
		require.NoError(t, e.deliver("stop2", "alice", "stop"))
		require.Equal(t, models.ConversationActive, status())
	})
}

func (s *InboundSuite) TestFailedReadUnderTheLeaseReleasesIt() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.fail.next("save plan")
		require.ErrorIs(t, e.deliver("m1", "alice", "help"), errDatabase)
		e.fail.nth("get turn", 2)
		require.ErrorIs(t, e.deliver("m1", "alice", "help"), errDatabase)
		require.NoError(t, e.deliver("m1", "alice", "help"))
	})
}

// A reply that can never be delivered must not come back every hour, while one
// that failed for any other reason must.
func (s *InboundSuite) TestRefusedReplyEndsTheTurn() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.goal("Run")
		e.messenger.sent = nil
		e.messenger.failures = 1
		require.Error(t, e.deliver("m1", "alice", "status"))
		require.Equal(t, models.TurnApplied, e.turn("m1").Status)
		require.NoError(t, e.deliver("m1", "alice", "status"))

		e.crashedPauseOf("m2")
		e.messenger.failures, e.messenger.failure = 1, fmt.Errorf("send: %w", conversation.ErrRefused)
		require.NoError(t, e.deliver("m2", "alice", "pause running"), "acked")
		require.Equal(t, models.TurnRefused, e.turn("m2").Status)
		sent := len(e.messenger.Sent())
		require.NoError(t, e.deliver("m2", "alice", "pause running"))
		require.Len(t, e.messenger.Sent(), sent, "and not sent again")

		late, err := e.repos.Turn.NewerApplied(e.ctx, e.turn("m1"))
		require.NoError(t, err)
		require.True(t, late, "what it asked for was still done")
	})
}
