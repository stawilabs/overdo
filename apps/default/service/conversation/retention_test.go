package conversation_test

import (
	"testing"
	"time"

	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
)

// maintain runs one pass that takes few rows at a time.
func (e *inboundEnv) maintain() conversation.Report {
	e.t.Helper()
	report, err := conversation.NewMaintainer(conversation.MaintainerDeps{
		Planner: e.planner, Retention: e.repos.Retention, Batch: 2,
	}).Run(e.ctx)
	require.NoError(e.t, err)
	return report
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
		require.Zero(t, e.maintain().Republished, "not stuck yet")

		e.age(&models.Checkin{}, "modified_at", e.now.Add(-11*time.Minute))
		require.Equal(t, 6, e.maintain().Republished, "in three batches, reviews too")
		for _, c := range rows {
			timers := e.queue.of(c.GetID())
			require.Len(t, timers, 1)
			require.Equal(t, c.Version, timers[0].Version)
			require.WithinDuration(t, c.DueAt, timers[0].DueAt, 0)
		}
		require.Zero(t, e.maintain().Republished, "they wait in the queue again")

		e.age(&models.Checkin{}, "modified_at", e.now.Add(-11*time.Minute))
		e.queue.down = true
		_, err := conversation.NewMaintainer(conversation.MaintainerDeps{
			Planner: e.planner, Retention: e.repos.Retention,
		}).Run(e.ctx)
		require.Error(t, err, "the broker is away")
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
		require.Zero(t, e.maintain().Republished)

		c = e.moveDue(c, time.Now().Add(-61*time.Minute))
		e.now = time.Now()
		require.Equal(t, 1, e.maintain().Republished)
		row := e.stored(c)
		require.Equal(t, c.Version+1, row.Version)
		require.WithinDuration(t, e.now, row.DueAt, time.Second)
		require.Equal(t, c.MessageID, row.MessageID, "it may be out already")
		require.Equal(t, models.IngestPending, row.IngestStatus)
		require.Zero(t, e.maintain().Republished)
	})
}

func (s *InboundSuite) TestMaintenanceReplansMissingCheckins() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.now = time.Now()
		e.fail.next("schedule")
		missing := e.goal("Run").GetID()
		require.Nil(t, e.checkin(missing, models.CheckinStalled))

		surplus := e.goal("Swim").GetID()
		at := e.now.Add(time.Hour)
		e.accept(surplus, &at)
		e.fail.next("cancel")
		e.propose(surplus)
		require.NotEmpty(t, e.liveSlots(surplus, models.CheckinBlockStart))

		long := e.goal("Read").GetID()
		e.lastActivity(long, e.now.Add(-3*time.Hour))

		require.Equal(t, 2, e.maintain().Replanned)
		require.NotNil(t, e.checkin(missing, models.CheckinStalled))
		require.Empty(t, e.liveSlots(surplus, models.CheckinBlockStart))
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
		require.Zero(t, e.maintain().Deleted)
		age(32)

		late := conversation.NewMaintainer(conversation.MaintainerDeps{
			Planner: e.planner, Retention: e.repos.Retention, Batch: 2, StepBudget: time.Nanosecond,
		})
		report, err := late.Run(e.ctx)
		require.NoError(t, err)
		require.EqualValues(t, 4, report.Deleted, "two messages, a check-in and a usage count")
		require.EqualValues(t, 3, report.Remaining, "out of time")

		report = e.maintain()
		require.EqualValues(t, 3, report.Deleted)
		require.Zero(t, report.Remaining)
		require.Zero(t, count(&models.Turn{}))
		require.Zero(t, count(&models.LLMUsage{}))
		require.EqualValues(t, 1, count(&models.Checkin{}), "the review is still to come")
	})
}
