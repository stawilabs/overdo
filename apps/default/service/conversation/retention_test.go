package conversation_test

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
)

// maintainer takes two rows at a time.
func (e *inboundEnv) maintainer(budget time.Duration) *conversation.Maintainer {
	return conversation.NewMaintainer(conversation.MaintainerDeps{
		Planner: e.planner, Retention: e.repos.Retention, Workers: e.workers, Batch: 2, StepBudget: budget,
	})
}

// maintain makes passes until nothing is left and returns what each step did.
func (e *inboundEnv) maintain() map[string]int64 {
	e.t.Helper()
	total := map[string]int64{}
	for {
		report, err := e.maintainer(0).Run(e.ctx)
		require.NoError(e.t, err)
		for step, n := range report.Done {
			require.LessOrEqual(e.t, n, int64(8), "bounded")
			total[step] += n
		}
		if !report.More {
			for step, n := range report.Left {
				require.Zero(e.t, n, step)
			}
			return total
		}
	}
}

// age sets a time column of every row of model.
func (e *inboundEnv) age(model any, column string, at time.Time) {
	e.t.Helper()
	require.NoError(e.t, e.db.DB(e.ctx, false).Model(model).Where("1 = 1").UpdateColumn(column, at).Error)
}

func (s *InboundSuite) TestMaintenanceRepublishesStuck() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.now = time.Now()
		e.queue.down = true
		var rows []*models.Checkin
		for _, title := range []string{"Run", "Swim", "Read"} {
			rows = append(rows, e.planned(e.goal(title).GetID(), models.CheckinStalled))
		}
		e.queue.down = false
		require.Zero(t, e.maintain()[conversation.StepRepublish], "not stuck yet")

		e.age(&models.Checkin{}, "modified_at", e.now.Add(-11*time.Minute))
		report, err := e.maintainer(0).Run(e.ctx)
		require.NoError(t, err)
		require.EqualValues(t, 2, report.Done[conversation.StepRepublish], "one batch at a time")
		require.EqualValues(t, 4, report.Left[conversation.StepRepublish])
		require.True(t, report.More)
		require.EqualValues(t, 4, e.maintain()[conversation.StepRepublish], "reviews too")
		for _, c := range rows {
			timers := e.queue.of(c.GetID())
			require.Len(t, timers, 1)
			require.Equal(t, c.Version, timers[0].Version)
			require.WithinDuration(t, c.DueAt, timers[0].DueAt, 0)
		}
		require.Zero(t, e.maintain()[conversation.StepRepublish], "they wait in the queue again")

		e.age(&models.Checkin{}, "modified_at", e.now.Add(-11*time.Minute))
		e.queue.down = true
		report, err = e.maintainer(0).Run(e.ctx)
		require.Error(t, err, "the broker is away")
		require.False(t, report.More, "trying again at once would not help")
		require.EqualValues(t, 6, report.Left[conversation.StepRepublish])
	})
}

// Trustage can give up on a timer or lose it after accepting it.
func (s *InboundSuite) TestMaintenanceRearmsOverdue() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.now = time.Now()
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		require.NoError(t, e.repos.Checkin.MarkIngested(e.ctx, c.GetID(), c.Version))
		_, err := e.repos.Checkin.ClaimMessageID(e.ctx, c.GetID(), c.Version, util.IDString())
		require.NoError(t, err)
		c = e.moveDue(c, e.now.Add(-59*time.Minute))
		e.now = time.Now()
		require.Zero(t, e.maintain()[conversation.StepRearm])

		c = e.moveDue(c, time.Now().Add(-61*time.Minute))
		e.now = time.Now()
		require.EqualValues(t, 1, e.maintain()[conversation.StepRearm])
		row := e.stored(c)
		require.Equal(t, c.Version+1, row.Version)
		require.WithinDuration(t, e.now, row.DueAt, time.Second)
		require.Equal(t, c.MessageID, row.MessageID, "it may be out already")
		require.Equal(t, models.IngestPending, row.IngestStatus)
		require.Zero(t, e.maintain()[conversation.StepRearm])
	})
}

// Goals that could not be planned are, and only those are looked at.
func (s *InboundSuite) TestMaintenanceReplansPendingGoals() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.now = time.Now()
		for _, title := range []string{"Read", "Draw", "Sing"} {
			e.work(e.goal(title).GetID())
		}
		pending := func() int64 {
			t.Helper()
			n, err := e.repos.PendingPlan.Count(e.ctx, time.Now().Add(time.Hour))
			require.NoError(t, err)
			return n
		}
		require.Zero(t, pending(), "they were planned at once")

		e.fail.next("schedule")
		missing := e.goal("Run").GetID()
		require.Nil(t, e.checkin(missing, models.CheckinStalled))
		surplus := e.goal("Swim").GetID()
		at := e.now.Add(time.Hour)
		e.accept(surplus, &at)
		e.fail.next("cancel")
		e.propose(surplus)
		require.NotEmpty(t, e.liveSlots(surplus, models.CheckinBlockStart))
		// The process can also die right after the event was stored.
		died := e.goal("Walk").GetID()
		at = e.now.Add(2 * time.Hour)
		raw, err := json.Marshal(models.TaskAcceptedPayload{
			TaskEventID: e.propose(died), DurationMinutes: 45, ScheduledAt: &at,
		})
		require.NoError(t, err)
		require.NoError(t, e.repos.Event.AppendPending(e.rest(), &models.Event{
			UserID: "alice", GoalID: died, Type: models.EventTaskAccepted, Payload: raw, Seq: 3,
		}))
		require.EqualValues(t, 3, pending())

		require.Zero(t, e.maintain()[conversation.StepReplan], "not for ten minutes")
		e.age(&models.PendingPlan{}, "pending_at", e.now.Add(-11*time.Minute))
		require.EqualValues(t, 3, e.maintain()[conversation.StepReplan])
		require.NotNil(t, e.checkin(missing, models.CheckinStalled))
		require.Empty(t, e.liveSlots(surplus, models.CheckinBlockStart))
		require.NotEmpty(t, e.liveSlots(died, models.CheckinBlockStart))
		require.Zero(t, pending())
	})
}

// A goal that keeps failing waits behind the others instead of stopping them.
func (s *InboundSuite) TestFailingGoalDoesNotStopMaintenance() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.now = time.Now()
		for _, title := range []string{"Run", "Swim", "Read"} {
			e.fail.next("schedule")
			e.goal(title)
		}
		e.age(&models.PendingPlan{}, "pending_at", e.now.Add(-11*time.Minute))
		e.fail.next("schedule")
		require.EqualValues(t, 3, e.maintain()[conversation.StepReplan])
		left, err := e.repos.PendingPlan.Oldest(e.ctx, time.Now().Add(time.Minute), 10)
		require.NoError(t, err)
		require.Len(t, left, 1)
		require.WithinDuration(t, time.Now(), left[0].PendingAt, time.Minute)
	})
}

// The event and its mark are stored together, and the mark stays when something
// else happened while the goal was planned.
func (s *InboundSuite) TestPendingMarkIsNotLost() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID := e.goal("Run").GetID()
		latest := func() string {
			t.Helper()
			id, err := e.repos.PendingPlan.Latest(e.ctx, goalID)
			require.NoError(t, err)
			return id
		}
		event := func(seq int64) *models.Event {
			return &models.Event{UserID: "alice", GoalID: goalID, Type: models.EventSessionCompleted, Seq: seq}
		}
		first, second := event(2), event(3)
		require.NoError(t, e.repos.Event.AppendPending(e.rest(), first))
		require.Equal(t, first.GetID(), latest())
		require.Error(t, e.repos.Event.AppendPending(e.rest(), event(2)), "the number is taken")
		require.Equal(t, first.GetID(), latest())
		require.NoError(t, e.repos.Event.AppendPending(e.rest(), second))
		require.NoError(t, e.repos.PendingPlan.Clear(e.ctx, goalID, first.GetID()))
		require.NoError(t, e.repos.PendingPlan.Postpone(e.ctx, goalID, first.GetID()))
		require.Equal(t, second.GetID(), latest())

		// Someone else's event arrives while a new time is being scheduled.
		task := e.propose(goalID)
		late := event(20)
		e.fail.before = func() { require.NoError(t, e.repos.Event.AppendPending(e.rest(), late)) }
		e.agree(goalID, task, e.now.Add(time.Hour))
		require.Nil(t, e.fail.before)
		require.Equal(t, late.GetID(), latest())
		require.NoError(t, e.planner.PlanGoal(e.ctx, goalID))
		require.Empty(t, latest())

		require.NoError(t, e.db.DB(e.ctx, false).Exec("DROP TABLE pending_plans").Error)
		before := e.countEvents(goalID)
		require.Error(t, e.repos.Event.AppendPending(e.rest(), event(9)))
		require.Equal(t, before, e.countEvents(goalID), "no event without its mark")
	})
}

func (s *InboundSuite) TestRetentionDeletesForGood() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.now = time.Now()
		goalID := e.goal("Run").GetID()
		for range 5 {
			e.say("alice", "status")
		}
		sent := e.planned(goalID, models.CheckinStalled)
		_, err := e.repos.Checkin.MarkSent(e.ctx, sent.GetID(), sent.Version, util.IDString())
		require.NoError(t, err)
		_, err = e.repos.LLMUsage.Reserve(e.rest(), "alice", e.now, 1)
		require.NoError(t, err)
		e.lastActivity(goalID, e.now.Add(-day)) // nothing to plan again

		count := func(model any) int64 {
			var n int64
			require.NoError(t, e.db.DB(e.ctx, false).Unscoped().Model(model).Count(&n).Error)
			return n
		}
		age := func(days int) {
			at := e.now.AddDate(0, 0, -days)
			e.age(&models.Turn{}, "created_at", at)
			e.age(&models.Checkin{}, "modified_at", at)
			e.age(&models.LLMUsage{}, "day", at)
		}
		age(29)
		require.Zero(t, e.maintain()[conversation.StepDelete])
		age(32)

		report, err := e.maintainer(time.Nanosecond).Run(e.ctx)
		require.NoError(t, err)
		require.EqualValues(t, 4, report.Done[conversation.StepDelete], "two messages, a check-in and a usage count")
		require.EqualValues(t, 3, report.Left[conversation.StepDelete])
		require.True(t, report.More)

		require.EqualValues(t, 3, e.maintain()[conversation.StepDelete])
		require.Zero(t, count(&models.Turn{}))
		require.Zero(t, count(&models.LLMUsage{}))
		require.EqualValues(t, 1, count(&models.Checkin{}), "the review is still to come")
	})
}

// Two passes at once, as when one hour's is still going, do no harm.
func (s *InboundSuite) TestMaintenanceMayOverlap() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.now = time.Now()
		var rows []*models.Checkin
		for _, title := range []string{"Run", "Swim"} {
			c := e.planned(e.goal(title).GetID(), models.CheckinStalled)
			require.NoError(t, e.repos.Checkin.MarkIngested(e.ctx, c.GetID(), c.Version))
			rows = append(rows, e.moveDue(c, time.Now().Add(-2*time.Hour)))
		}
		e.now = time.Now()
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Go(func() { _, errs[i] = e.maintainer(0).Run(e.ctx) })
		}
		wg.Wait()
		require.NoError(t, errors.Join(errs...))
		for _, c := range rows {
			require.Equal(t, c.Version+1, e.stored(c).Version, "one new timer")
		}
	})
}
