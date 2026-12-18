package conversation_test

import (
	"encoding/json"
	"errors"
	"hash/fnv"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

const day = 24 * time.Hour

// aliceJitter spreads what has no agreed time.
func aliceJitter() time.Duration {
	h := fnv.New32a()
	_, _ = h.Write([]byte("alice"))
	return time.Duration(h.Sum32()%240) * time.Second
}

// checkin returns the goal's check-in of a kind, or nil.
func (e *inboundEnv) checkin(goalID, kind string) *models.Checkin {
	e.t.Helper()
	rows, err := e.repos.Checkin.ListByGoal(e.ctx, "alice", goalID)
	require.NoError(e.t, err)
	var found *models.Checkin
	for _, c := range rows {
		if c.Kind == kind {
			require.Nil(e.t, found, "two check-ins of kind %s", kind)
			found = c
		}
	}
	return found
}

func live(c *models.Checkin) bool { return c.Status == models.CheckinScheduled }

// planned is checkin for one that must exist.
func (e *inboundEnv) planned(goalID, kind string) *models.Checkin {
	e.t.Helper()
	c := e.checkin(goalID, kind)
	require.NotNil(e.t, c, "no %s", kind)
	return c
}

// accept proposes a step for the goal and accepts it at the given time.
func (e *inboundEnv) accept(goalID string, at *time.Time) string {
	e.t.Helper()
	task := e.propose(goalID)
	_, err := e.coach.AcceptProposal(e.rest(), "alice", goalID, task, 0, at)
	require.NoError(e.t, err)
	return task
}

// propose offers a step for the goal and returns its id.
func (e *inboundEnv) propose(goalID string) string {
	e.t.Helper()
	step, err := e.coach.ProposeNextAction(e.rest(), "alice", goalID, "")
	require.NoError(e.t, err)
	return step.TaskEventID
}

// agree accepts a step for 45 minutes from at, which may have passed.
func (e *inboundEnv) agree(goalID, task string, at time.Time) {
	e.t.Helper()
	e.append(goalID, models.EventTaskAccepted,
		models.TaskAcceptedPayload{TaskEventID: task, DurationMinutes: 45, ScheduledAt: &at})
}

// liveSlots returns the slots of the goal's live check-ins of a kind.
func (e *inboundEnv) liveSlots(goalID, kind string) []string {
	e.t.Helper()
	rows, err := e.repos.Checkin.ListByGoal(e.ctx, "alice", goalID)
	require.NoError(e.t, err)
	var slots []string
	for _, c := range rows {
		if c.Kind == kind && live(c) {
			slots = append(slots, c.SlotKey)
		}
	}
	return slots
}

// followUp plans to ask how the block of task went, as a delivered start does.
func (e *inboundEnv) followUp(goalID, task string) {
	e.t.Helper()
	_, err := e.repos.Checkin.Schedule(e.rest(), &models.Checkin{
		UserID: "alice", GoalID: goalID, Kind: models.CheckinBlockFollowup, SlotKey: task,
		DueAt: e.now.Add(time.Hour),
	}, "")
	require.NoError(e.t, err)
}

// append stores an event the way the services do.
func (e *inboundEnv) append(goalID, kind string, payload any) {
	e.t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(e.t, err)
	seq, err := e.repos.Event.NextSeq(e.ctx, goalID)
	require.NoError(e.t, err)
	require.NoError(e.t, e.events.Append(e.rest(), &models.Event{
		UserID: "alice", GoalID: goalID, Type: kind, Payload: raw, Seq: seq,
	}))
}

// work logs a session that leaves the open step open.
func (e *inboundEnv) work(goalID string) {
	e.t.Helper()
	require.NoError(e.t, e.coach.CompleteSession(e.rest(), "alice", goalID, "", 20, "", false))
}

func (e *inboundEnv) transition(goalID string, to models.GoalStatus) {
	e.t.Helper()
	_, err := e.goals.TransitionGoal(e.rest(), "alice", goalID, to, "")
	require.NoError(e.t, err)
}

func (s *InboundSuite) TestAcceptPlansBlockStart() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goal := e.goal("Run")
		e.accept(goal.GetID(), nil)
		require.Nil(t, e.checkin(goal.GetID(), models.CheckinBlockStart), "no time was agreed")

		at := e.now.Add(21 * time.Hour)
		task := e.accept(goal.GetID(), &at)
		c := e.planned(goal.GetID(), models.CheckinBlockStart)
		require.Equal(t, task, c.SlotKey)
		require.WithinDuration(t, at, c.DueAt, 0, "exactly as agreed")
		require.Equal(t, models.CheckinScheduled, c.Status)
		require.Equal(t, models.IngestPending, c.IngestStatus)
		require.EqualValues(t, 1, c.Version)
		require.Equal(t, tenantID, c.TenantID)
		require.Equal(t, partitionID, c.PartitionID)

		sent := e.queue.of(c.GetID())
		require.Len(t, sent, 1)
		require.EqualValues(t, 1, sent[0].Version)
		require.WithinDuration(t, at, sent[0].DueAt, 0)

		// Heard of again, even long after, it plans nothing more.
		require.NoError(t, e.planner.PlanGoal(e.ctx, goal.GetID()))
		_, err := e.repos.Checkin.MarkSent(e.ctx, c.GetID(), 1, util.IDString())
		require.NoError(t, err)
		require.NoError(t, e.planner.PlanGoal(e.ctx, goal.GetID()))
		require.Equal(t, models.CheckinSent, e.planned(goal.GetID(), models.CheckinBlockStart).Status)
		require.Len(t, e.queue.of(c.GetID()), 1)
	})
}

// A start that could not be planned in time is still worth saying while the
// block runs, and not after it.
func (s *InboundSuite) TestMissedBlockStartIsPlannedWhileItRuns() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goal := e.goal("Run")
		at := e.now.Add(time.Hour)
		e.fail.next("schedule")
		e.accept(goal.GetID(), &at)
		require.Nil(t, e.checkin(goal.GetID(), models.CheckinBlockStart))

		e.now = at.Add(45 * time.Minute) // the step takes 45
		require.NoError(t, e.planner.PlanGoal(e.ctx, goal.GetID()))
		require.Nil(t, e.checkin(goal.GetID(), models.CheckinBlockStart))
		e.now = at.Add(44 * time.Minute)
		require.NoError(t, e.planner.PlanGoal(e.ctx, goal.GetID()))
		require.NotNil(t, e.checkin(goal.GetID(), models.CheckinBlockStart))
	})
}

func (s *InboundSuite) TestActivityDoesNotReingestStalled() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goal := e.goal("Run")
		due := e.now.Add(3*day + aliceJitter())
		for range 10 {
			e.now = e.now.Add(time.Hour)
			e.work(goal.GetID())
		}
		c := e.planned(goal.GetID(), models.CheckinStalled)
		require.Equal(t, "stalled", c.SlotKey)
		require.EqualValues(t, 1, c.Version)
		require.WithinDuration(t, due, c.DueAt, time.Second)
		require.Len(t, e.queue.of(c.GetID()), 1)
	})
}

func (s *InboundSuite) TestEarlierDueMovesTimer() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goal := e.goal("Run")
		nine := e.now.Add(21*time.Hour + 123456789*time.Nanosecond)
		task := e.accept(goal.GetID(), &nine)
		agree := func(at time.Time) *models.Checkin {
			e.append(goal.GetID(), models.EventTaskAccepted,
				models.TaskAcceptedPayload{TaskEventID: task, DurationMinutes: 45, ScheduledAt: &at})
			return e.planned(goal.GetID(), models.CheckinBlockStart)
		}
		require.EqualValues(t, 1, agree(nine).Version, "the same time")
		require.EqualValues(t, 1, agree(nine.Add(time.Hour)).Version, "a later one")

		c := agree(nine.Add(-time.Hour))
		require.EqualValues(t, 2, c.Version)
		require.WithinDuration(t, nine.Add(-time.Hour), c.DueAt, time.Second)
		require.Equal(t, models.IngestPending, c.IngestStatus)
		require.Len(t, e.queue.of(c.GetID()), 2)
	})
}

func (s *InboundSuite) TestCompletedGoalCancels() {
	for _, end := range []models.GoalStatus{models.GoalStatusCompleted, models.GoalStatusAbandoned} {
		s.Run(string(end), func() {
			s.run(func(t *testing.T, e *inboundEnv) {
				goal, other := e.goal("Run"), e.goal("Swim")
				at := e.now.Add(time.Hour)
				task := e.accept(goal.GetID(), &at)
				e.transition(goal.GetID(), end)

				// An event that arrives late brings nothing back.
				e.append(goal.GetID(), models.EventTaskAccepted,
					models.TaskAcceptedPayload{TaskEventID: task, ScheduledAt: new(at.Add(-time.Minute))})
				e.append(goal.GetID(), models.EventGoalResumed, map[string]string{})
				require.NoError(t, e.planner.PlanGoal(e.ctx, goal.GetID()))
				require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goal.GetID(), at))

				rows, err := e.repos.Checkin.ListByGoal(e.ctx, "alice", goal.GetID())
				require.NoError(t, err)
				require.Len(t, rows, 3)
				for _, c := range rows {
					require.Equal(t, models.CheckinCancelled, c.Status, c.Kind)
					require.EqualValues(t, 1, c.Version, c.Kind)
				}
				require.True(t, live(e.planned(other.GetID(), models.CheckinStalled)))
			})
		})
	}
}

func (s *InboundSuite) TestPauseUntilPlansResume() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		monday, friday := e.now.Add(6*day), e.now.Add(10*day)
		e.llm.answers(map[string]business.Intent{
			"pause until Monday":  {Kind: "pause", GoalRef: "Run", Until: &monday},
			"make that Friday":    {Kind: "pause", GoalRef: "Run", Until: &friday},
			"pause for good":      {Kind: "pause", GoalRef: "Run"},
			"resume running":      {Kind: "resume", GoalRef: "Run"},
			"pause my run Monday": {Kind: "pause", GoalRef: "Run", Until: &monday},
		})
		resume := func() *models.Checkin { return e.planned(goal.GetID(), models.CheckinResumeGoal) }

		// The time is a promise, so a turn is not done until it is planned.
		e.fail.next("schedule")
		require.ErrorIs(t, e.deliver("m1", "alice", "pause until Monday"), errDatabase)
		require.NoError(t, e.deliver("m1", "alice", "pause until Monday"))
		require.WithinDuration(t, monday, resume().DueAt, 0)
		require.EqualValues(t, 1, resume().Version)

		e.say("alice", "make that Friday")
		require.WithinDuration(t, friday, resume().DueAt, 0, "the person moved it, later or not")
		require.EqualValues(t, 2, resume().Version)

		e.say("alice", "pause for good")
		require.False(t, live(resume()))
		e.say("alice", "make that Friday")
		require.True(t, live(resume()))
		e.say("alice", "resume running")
		require.False(t, live(resume()), "it is running already")

		require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goal.GetID(), monday))
		require.False(t, live(resume()), "a late plan for a goal that moved on")
		e.say("alice", "pause my run Monday")
		require.NoError(t, e.planner.PlanGoal(e.ctx, goal.GetID()))
		require.True(t, live(resume()))
		require.NoError(t, e.planner.PlanResume(e.ctx, "bob", goal.GetID(), friday), "not his goal")
		require.WithinDuration(t, monday, resume().DueAt, 0)
	})
}

// A planner that saw the goal running cancels the version it read. The pause the
// person agreed to since has to be another one, also when it ends at the same time.
func (s *InboundSuite) TestNewPauseSurvivesALateCancel() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID := e.goal("Run").GetID()
		monday := e.now.Add(6 * day)
		e.transition(goalID, models.GoalStatusPaused)
		require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goalID, monday))
		seen := e.planned(goalID, models.CheckinResumeGoal)

		require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goalID, monday))
		again := e.planned(goalID, models.CheckinResumeGoal)
		require.Equal(t, seen.Version+1, again.Version, "once for each time it is agreed")
		require.NoError(t, e.repos.Checkin.CancelVersion(e.ctx, seen.GetID(), seen.Version))
		require.True(t, live(e.planned(goalID, models.CheckinResumeGoal)))
	})
}

// Silencing Overdo says nothing about the goals: whether a timer that fires may
// speak is decided then.
func (s *InboundSuite) TestSilenceKeepsTimers() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		at := e.now.Add(time.Hour)
		e.accept(goal.GetID(), &at)
		before, err := e.repos.Checkin.ListByGoal(e.ctx, "alice", goal.GetID())
		require.NoError(t, err)
		require.Len(t, before, 3)
		for _, text := range []string{"stop", "resume"} {
			e.say("alice", text)
			after, listErr := e.repos.Checkin.ListByGoal(e.ctx, "alice", goal.GetID())
			require.NoError(t, listErr)
			require.ElementsMatch(t, before, after, text)
		}
	})
}

func (s *InboundSuite) TestSessionCancelsFollowup() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.now = time.Now()
		goalID := e.goal("Run").GetID()
		task := e.propose(goalID)
		e.work(goalID) // before the block
		e.agree(goalID, task, e.now.Add(5*time.Second))
		e.followUp(goalID, task)
		require.NoError(t, e.planner.PlanGoal(e.ctx, goalID))
		require.Equal(t, []string{task}, e.liveSlots(goalID, models.CheckinBlockFollowup), "that was not this block")

		e.agree(goalID, task, e.now.Add(-time.Minute))
		e.work(goalID)
		require.Empty(t, e.liveSlots(goalID, models.CheckinBlockFollowup))
		require.Equal(t, []string{task}, e.liveSlots(goalID, models.CheckinBlockStart), "the step is still open")
	})
}

func (s *InboundSuite) TestLateSessionKeepsNewerFollowup() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.now = time.Now()
		goalID := e.goal("Run").GetID()
		followUps := func() []string { return e.liveSlots(goalID, models.CheckinBlockFollowup) }
		old := e.propose(goalID)
		e.agree(goalID, old, e.now.Add(-2*time.Minute))
		e.followUp(goalID, old)
		newer := e.propose(goalID)
		require.NoError(t, e.planner.PlanGoal(e.ctx, goalID))
		require.Equal(t, []string{old}, followUps(), "the block took place; another is only offered")

		e.agree(goalID, newer, e.now.Add(-time.Minute))
		require.Empty(t, followUps(), "another block is the latest one now")
		e.followUp(goalID, newer)
		e.append(goalID, models.EventSessionCompleted,
			models.SessionCompletedPayload{DurationMinutes: 20, TaskEventID: old})
		require.Equal(t, []string{newer}, followUps(), "the session was the old block's")
		e.append(goalID, models.EventTaskSkipped, map[string]string{"task_event_id": newer})
		require.Empty(t, followUps(), "there is nothing to ask about a step that was skipped")
	})
}

// "I worked 20 minutes" after a block is about that block, also when the person
// has agreed to another step since that has no time.
func (s *InboundSuite) TestUnnamedSessionIsAboutTheBlockThatStarted() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.now = time.Now()
		goalID := e.goal("Run").GetID()
		block := e.propose(goalID)
		e.agree(goalID, block, e.now.Add(-time.Hour)) // over, so only the question is left
		e.accept(goalID, nil)
		require.Equal(t, []string{block}, e.liveSlots(goalID, models.CheckinBlockFollowup))
		e.append(goalID, models.EventSessionCompleted, models.SessionCompletedPayload{DurationMinutes: 20})
		require.Empty(t, e.liveSlots(goalID, models.CheckinBlockFollowup))
	})
}

func (s *InboundSuite) TestReplacedStepDropsItsBlockStart() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID := e.goal("Run").GetID()
		starts := func() []string { return e.liveSlots(goalID, models.CheckinBlockStart) }
		at := e.now.Add(21 * time.Hour)
		first := e.accept(goalID, &at)
		require.Equal(t, []string{first}, starts())
		second := e.propose(goalID)
		require.Empty(t, starts())

		e.agree(goalID, second, at)
		e.append(goalID, models.EventTaskProposed, models.TaskProposedPayload{Description: "Swim"})
		require.Empty(t, starts())
	})
}

func (s *InboundSuite) TestRejectedStepDropsItsBlockStart() {
	for _, answer := range []string{models.EventTaskRejected, models.EventTaskSkipped, models.EventTaskCompleted} {
		s.Run(answer, func() {
			s.run(func(t *testing.T, e *inboundEnv) {
				goalID := e.goal("Run").GetID()
				at := e.now.Add(21 * time.Hour)
				task := e.accept(goalID, &at)
				e.transition(goalID, models.GoalStatusPaused) // a step can be turned down then too
				e.append(goalID, answer, map[string]string{"task_event_id": task})
				require.Empty(t, e.liveSlots(goalID, models.CheckinBlockStart))
			})
		})
	}
}

func (s *InboundSuite) TestFailedCancelIsHealedByPlanGoal() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID := e.goal("Run").GetID()
		at := e.now.Add(21 * time.Hour)
		task := e.accept(goalID, &at)
		starts := func() []string { return e.liveSlots(goalID, models.CheckinBlockStart) }
		e.fail.next("cancel")
		e.propose(goalID)
		require.Equal(t, []string{task}, starts())
		require.NoError(t, e.planner.PlanGoal(e.ctx, goalID))
		require.Empty(t, starts())

		e.fail.next("cancel")
		e.transition(goalID, models.GoalStatusCompleted)
		rows, err := e.repos.Checkin.ListByGoal(e.ctx, "alice", goalID)
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(rows, live))
		require.NoError(t, e.planner.PlanGoal(e.ctx, goalID))
		rows, err = e.repos.Checkin.ListByGoal(e.ctx, "alice", goalID)
		require.NoError(t, err)
		require.False(t, slices.ContainsFunc(rows, live))
	})
}

// A goal has one block start at most, also when one is planned from what was
// read before the person agreed to another.
func (s *InboundSuite) TestOneLiveBlockStart() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID := e.goal("Run").GetID()
		at := e.now.Add(21 * time.Hour)
		var second string
		e.fail.before = func() { second = e.accept(goalID, &at) }
		first := e.accept(goalID, &at)
		require.NotEqual(t, first, second)
		require.Equal(t, []string{second}, e.liveSlots(goalID, models.CheckinBlockStart))
		third := e.accept(goalID, &at)
		require.Equal(t, []string{third}, e.liveSlots(goalID, models.CheckinBlockStart))
	})
}

// What happens to a goal between reading it and planning for it counts.
func (s *InboundSuite) TestPlanForGoalThatMovedOnIsDropped() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID := e.goal("Run").GetID()
		at := e.now.Add(21 * time.Hour)
		e.transition(goalID, models.GoalStatusPaused)
		e.fail.before = func() { e.transition(goalID, models.GoalStatusActive) }
		require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goalID, at))
		require.Empty(t, e.liveSlots(goalID, models.CheckinResumeGoal))

		e.fail.before = func() { e.transition(goalID, models.GoalStatusCompleted) }
		e.accept(goalID, &at)
		rows, err := e.repos.Checkin.ListByGoal(e.ctx, "alice", goalID)
		require.NoError(t, err)
		require.Len(t, rows, 4)
		require.False(t, slices.ContainsFunc(rows, live))
	})
}

func (s *InboundSuite) TestEachScheduleBumpsVersionAndPublishes() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goal := e.goal("Run")
		first := e.planned(goal.GetID(), models.CheckinStalled)
		require.NoError(t, e.repos.Checkin.MarkIngested(e.ctx, first.GetID(), 1))
		sent, err := e.repos.Checkin.MarkSent(e.ctx, first.GetID(), 1, util.IDString())
		require.NoError(t, err)
		require.True(t, sent)

		// What went quiet and then moved again can go quiet again.
		e.now = e.now.Add(4 * day)
		e.work(goal.GetID())
		second := e.planned(goal.GetID(), models.CheckinStalled)
		require.Equal(t, first.GetID(), second.GetID())
		require.EqualValues(t, 2, second.Version)
		require.True(t, live(second))
		require.Equal(t, models.IngestPending, second.IngestStatus)
		require.Empty(t, second.MessageID, "the next one is a new message")
		require.NotNil(t, second.SentAt)
		require.WithinDuration(t, e.now.Add(3*day+aliceJitter()), second.DueAt, time.Second)

		timers := e.queue.of(first.GetID())
		require.Len(t, timers, 2)
		require.EqualValues(t, 2, timers[1].Version)
		require.WithinDuration(t, second.DueAt, timers[1].DueAt, 0)
	})
}

func (s *InboundSuite) TestReviewFollowsTheCadence() {
	s.run(func(t *testing.T, e *inboundEnv) {
		cadence := func(u business.PreferencesUpdate) {
			_, err := e.prefs.Update(e.rest(), "alice", &u)
			require.NoError(t, err)
		}
		e.now = time.Now()
		weekly := e.goal("Weekly")
		due := e.planned(weekly.GetID(), models.CheckinReviewDue)
		require.WithinDuration(t, weekly.CreatedAt.Add(7*day+aliceJitter()), due.DueAt, time.Second)

		review := func(goalID string) {
			_, err := business.NewReviewService(e.events, e.repos.Goal, e.repos.LLMUsage, e.llm, 0).
				SubmitReview(e.rest(), "alice", goalID, &business.ReviewAnswers{Confidence: 3})
			require.NoError(t, err)
		}
		review(weekly.GetID())
		require.EqualValues(t, 1, e.planned(weekly.GetID(), models.CheckinReviewDue).Version,
			"a live timer stays; what it finds when it fires decides")

		_, err := e.repos.Checkin.MarkSent(e.ctx, due.GetID(), 1, util.IDString())
		require.NoError(t, err)
		e.work(weekly.GetID())
		next := e.planned(weekly.GetID(), models.CheckinReviewDue)
		require.EqualValues(t, 2, next.Version)
		require.WithinDuration(t, time.Now().Add(7*day+aliceJitter()), next.DueAt, 10*time.Second,
			"a week after it was last asked for")

		cadence(business.PreferencesUpdate{ReviewFrequency: "manual"})
		manual := e.goal("Manual")
		e.work(manual.GetID())
		require.Nil(t, e.checkin(manual.GetID(), models.CheckinReviewDue))

		cadence(business.PreferencesUpdate{ReviewFrequency: "after_n_sessions", ReviewSessionCount: 2})
		counted := e.goal("Counted")
		e.work(counted.GetID())
		require.Nil(t, e.checkin(counted.GetID(), models.CheckinReviewDue))
		e.work(counted.GetID())
		due = e.planned(counted.GetID(), models.CheckinReviewDue)
		require.WithinDuration(t, e.now.Add(aliceJitter()), due.DueAt, 10*time.Second)
		review(counted.GetID())
		_, err = e.repos.Checkin.MarkSent(e.ctx, due.GetID(), 1, util.IDString())
		require.NoError(t, err)
		e.work(counted.GetID())
		require.EqualValues(t, 1, e.planned(counted.GetID(), models.CheckinReviewDue).Version, "one since")
	})
}

// A review that was due already, as for a goal from before check-ins existed or
// one resumed after its review was dropped, does not come up within minutes.
func (s *InboundSuite) TestOverdueReviewWaitsADay() {
	s.run(func(t *testing.T, e *inboundEnv) {
		tomorrow := func(c *models.Checkin) {
			t.Helper()
			require.True(t, live(c))
			require.WithinDuration(t, e.now.Add(day+aliceJitter()), c.DueAt, time.Second)
		}
		start := time.Now()
		e.now = start.Add(30 * day)
		tomorrow(e.planned(e.goal("Old").GetID(), models.CheckinReviewDue))

		_, err := e.prefs.Update(e.rest(), "alice",
			&business.PreferencesUpdate{ReviewFrequency: "after_n_sessions", ReviewSessionCount: 1})
		require.NoError(t, err)
		e.now = start
		goalID := e.goal("Counted").GetID()
		e.work(goalID)
		review := e.planned(goalID, models.CheckinReviewDue)
		require.WithinDuration(t, start.Add(aliceJitter()), review.DueAt, time.Second, "due just now")
		require.NoError(t, e.repos.Checkin.CancelVersion(e.ctx, review.GetID(), review.Version))
		e.now = time.Now().Add(time.Second) // however long that took
		e.transition(goalID, models.GoalStatusPaused)
		e.transition(goalID, models.GoalStatusActive)
		tomorrow(e.planned(goalID, models.CheckinReviewDue))

		old := e.goal("Busy").GetID()
		e.fail.next("schedule")
		e.work(old)
		require.Nil(t, e.checkin(old, models.CheckinReviewDue))
		e.now = start.Add(2 * time.Hour)
		require.NoError(t, e.planner.PlanGoal(e.ctx, old))
		tomorrow(e.planned(old, models.CheckinReviewDue))
	})
}

// Planning must not fail what it follows; whoever plans next makes up for it.
func (s *InboundSuite) TestPlanningFailureIsMadeUpLater() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.fail.next("schedule")
		goal := e.goal("Run")
		require.Nil(t, e.checkin(goal.GetID(), models.CheckinStalled))
		require.NotNil(t, e.checkin(goal.GetID(), models.CheckinReviewDue), "the others are planned")
		require.NoError(t, e.planner.PlanGoal(e.ctx, goal.GetID()))
		c := e.planned(goal.GetID(), models.CheckinStalled)
		require.Equal(t, tenantID, c.TenantID, "also without anyone's claims")
		require.NoError(t, e.planner.PlanGoal(e.ctx, util.IDString()), "a goal that is gone")
	})
}

func (s *InboundSuite) TestFailedPublishStaysPending() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.queue.down = true
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		stuck := func(olderThan time.Time) []string {
			rows, err := e.repos.Checkin.StuckIngests(e.ctx, olderThan, 10)
			require.NoError(t, err)
			var ids []string
			for _, r := range rows {
				ids = append(ids, r.GetID())
			}
			return ids
		}
		later := time.Now().Add(time.Minute)
		review := e.planned(c.GoalID, models.CheckinReviewDue)
		require.Contains(t, stuck(later), c.GetID())
		require.Empty(t, stuck(time.Now().Add(-time.Minute)), "not yet")
		one, err := e.repos.Checkin.StuckIngests(e.ctx, later, 1)
		require.NoError(t, err)
		require.Len(t, one, 1)

		require.NoError(t, e.repos.Checkin.MarkIngested(e.ctx, c.GetID(), 2))
		require.Contains(t, stuck(later), c.GetID(), "another version reached Trustage, not this one")
		require.NoError(t, e.repos.Checkin.MarkIngested(e.ctx, c.GetID(), 1))
		require.NotContains(t, stuck(later), c.GetID())

		require.NoError(t, e.repos.Checkin.CancelVersion(e.ctx, review.GetID(), review.Version))
		require.Empty(t, stuck(later), "a cancelled one needs no timer")
	})
}

func (s *InboundSuite) TestOnlyTheCurrentVersionIsSent() {
	s.run(func(t *testing.T, e *inboundEnv) {
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		mark := func(version uint) bool {
			ok, err := e.repos.Checkin.MarkSent(e.ctx, c.GetID(), version, "m")
			require.NoError(t, err)
			return ok
		}
		require.False(t, mark(2))
		require.True(t, mark(1))
		require.False(t, mark(1), "once")
		require.NoError(t, e.repos.Checkin.CancelVersion(e.ctx, c.GetID(), 1))

		stored, err := e.repos.Checkin.Get(e.ctx, c.GetID())
		require.NoError(t, err)
		require.Equal(t, models.CheckinSent, stored.Status, "what was sent stays sent")
		require.Equal(t, "m", stored.MessageID)

		_, err = e.repos.Checkin.Get(e.ctx, "nope")
		require.True(t, repository.IsNotFound(err))
	})
}

// However many plan at once, a check-in has one row, and one of them moves it.
func (s *InboundSuite) TestRacingSchedulesLeaveOneTimer() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.fail.next("append goal.created")
		_, err := e.goals.CreateGoal(e.rest(), "alice", "Run", "")
		require.ErrorIs(t, err, errDatabase)
		goal := e.onlyGoal()
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Go(func() { errs[i] = e.planner.PlanGoal(e.ctx, goal.GetID()) })
		}
		wg.Wait()
		require.NoError(t, errors.Join(errs...))
		c := e.planned(goal.GetID(), models.CheckinStalled)
		require.EqualValues(t, 1, c.Version)
		require.Len(t, e.queue.of(c.GetID()), 1)

		// Two that read the same version: the second has to look again.
		mine, theirs := *c, *c
		theirs.DueAt = c.DueAt.Add(-time.Hour)
		mine.DueAt = c.DueAt.Add(-2 * time.Hour)
		moved, err := e.repos.Checkin.Schedule(e.ctx, &theirs, "")
		require.NoError(t, err)
		require.EqualValues(t, 2, moved.Version)
		_, err = e.repos.Checkin.Schedule(e.ctx, &mine, "")
		require.ErrorIs(t, err, repository.ErrConflict)
		require.NoError(t, e.repos.Checkin.CancelVersion(e.ctx, c.GetID(), 1))
		require.True(t, live(e.planned(goal.GetID(), models.CheckinStalled)), "an old version cannot be cancelled")

		require.NoError(t, e.repos.Checkin.CancelVersion(e.ctx, c.GetID(), 2))
		_, err = e.repos.Checkin.Schedule(e.ctx, moved, "")
		require.ErrorIs(t, err, repository.ErrConflict, "nor one that was cancelled meanwhile be moved")
	})
}

// claim asks for one of alice's three check-ins of the day.
func (e *inboundEnv) claim(c *models.Checkin, at time.Time) bool {
	e.t.Helper()
	ok, err := e.repos.LLMUsage.ClaimCheckin(e.ctx, c, at, 3)
	require.NoError(e.t, err)
	return ok
}

func (s *InboundSuite) TestDailyCapCountsEverySend() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID := e.goal("Run").GetID()
		c := e.planned(goalID, models.CheckinStalled)
		for range 3 {
			require.True(t, e.claim(c, e.now))
			sent, err := e.repos.Checkin.MarkSent(e.ctx, c.GetID(), c.Version, util.IDString())
			require.NoError(t, err)
			require.True(t, sent)
			require.NoError(t, e.planner.PlanGoal(e.ctx, goalID)) // the same row again
			c = e.planned(goalID, models.CheckinStalled)
		}
		require.False(t, e.claim(c, e.now), "three were sent from one row")
		require.False(t, e.claim(e.planned(goalID, models.CheckinReviewDue), e.now))

		// The person agreed to these times.
		agreed := *c
		for _, kind := range []string{models.CheckinBlockStart, models.CheckinResumeGoal} {
			agreed.Kind = kind
			require.True(t, e.claim(&agreed, e.now))
			require.True(t, e.claim(&agreed, e.now.Add(day)))
		}

		// The day is the one where the person is, and model calls are counted apart.
		midnight := time.Date(e.now.Year(), e.now.Month(), e.now.Day()+1, 0, 0, 0, 0, e.now.Location())
		require.False(t, e.claim(c, midnight.Add(-time.Second)))
		ok, err := e.repos.LLMUsage.Reserve(e.rest(), "alice", midnight, 1)
		require.NoError(t, err)
		require.True(t, ok)
		for range 3 {
			require.True(t, e.claim(c, midnight))
			c.Version++
		}
		require.False(t, e.claim(c, midnight))
		ok, err = e.repos.LLMUsage.Reserve(e.rest(), "alice", e.now, 1)
		require.NoError(t, err)
		require.True(t, ok)

		other := *c
		other.UserID = "bob"
		require.True(t, e.claim(&other, midnight))
		ok, err = e.repos.LLMUsage.ClaimCheckin(e.ctx, &other, midnight.Add(day), 0)
		require.NoError(t, err)
		require.False(t, ok)
	})
}

func (s *InboundSuite) TestConcurrentFiresRespectCap() {
	s.run(func(t *testing.T, e *inboundEnv) {
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		var wg sync.WaitGroup
		var allowed atomic.Int32
		errs := make([]error, 8)
		for i := range errs {
			wg.Go(func() {
				mine := *c
				mine.ID = util.IDString()
				ok, err := e.repos.LLMUsage.ClaimCheckin(e.ctx, &mine, e.now, 3)
				errs[i] = err
				if ok {
					allowed.Add(1)
				}
			})
		}
		wg.Wait()
		require.NoError(t, errors.Join(errs...))
		require.EqualValues(t, 3, allowed.Load())
	})
}

func (s *InboundSuite) TestRetriedFireUsesOneSlot() {
	s.run(func(t *testing.T, e *inboundEnv) {
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		var wg sync.WaitGroup
		oks, errs := make([]bool, 8), make([]error, 8)
		for i := range errs {
			wg.Go(func() { oks[i], errs[i] = e.repos.LLMUsage.ClaimCheckin(e.ctx, c, e.now, 3) })
		}
		wg.Wait()
		require.NoError(t, errors.Join(errs...))
		require.NotContains(t, oks, false)
		for range 2 {
			c.Version++
			require.True(t, e.claim(c, e.now))
		}
		c.Version++
		require.False(t, e.claim(c, e.now))
		c.Version--
		require.True(t, e.claim(c, e.now), "it has its slot, also when the day is full")
	})
}

// Planning can fail when a block is agreed and be made up for only after it
// ended. Then it is too late for its start, not for asking how it went.
func (s *InboundSuite) TestBlockHealedAfterItsEndIsAskedAbout() {
	for name, tt := range map[string]struct {
		after  time.Duration // since the block ended
		worked bool
		asked  bool
	}{
		"just ended":        {5 * time.Minute, false, true},
		"worked on since":   {5 * time.Minute, true, false},
		"too long ago":      {25 * time.Hour, false, false},
		"ended this second": {0, false, true},
	} {
		s.Run(name, func() {
			s.run(func(t *testing.T, e *inboundEnv) {
				e.now = time.Now()
				goalID := e.goal("Run").GetID()
				task := e.propose(goalID)
				end := e.now.Add(-tt.after).Truncate(time.Second)
				// Planning fails when it is agreed.
				e.fail.next("schedule")
				e.agree(goalID, task, end.Add(-45*time.Minute))
				if tt.worked {
					e.work(goalID)
				}
				require.NoError(t, e.planner.PlanGoal(e.ctx, goalID))
				require.Empty(t, e.liveSlots(goalID, models.CheckinBlockStart))
				if !tt.asked {
					require.Empty(t, e.liveSlots(goalID, models.CheckinBlockFollowup))
					return
				}
				require.Equal(t, []string{task}, e.liveSlots(goalID, models.CheckinBlockFollowup))
				require.WithinDuration(t, end.Add(30*time.Minute),
					e.planned(goalID, models.CheckinBlockFollowup).DueAt, time.Second)
			})
		})
	}
}
