package business_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/rs/xid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

var errDatabase = errors.New("database connection lost")

// eventsFailing loses every append of one event type while it is set.
type eventsFailing struct {
	repository.EventRepository
	eventType string
}

func (r *eventsFailing) Append(ctx context.Context, e *models.Event) error {
	if e.Type == r.eventType {
		return errDatabase
	}
	return r.EventRepository.Append(ctx, e)
}

func (e *env) goalEvents(t *testing.T, goalID string) []*models.Event {
	t.Helper()
	events, err := e.repos.Event.ListAllByGoal(t.Context(), goalID)
	require.NoError(t, err)
	return events
}

// A delivery can die after the goal is stored and before its event is.
func (s *Suite) TestCreateGoalRecoversItsMissingEvent() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		events := &eventsFailing{e.repos.Event, models.EventGoalCreated}
		goals := business.NewGoalService(e.repos.Goal, events)
		create := func(turn string) (*models.Goal, error) {
			return goals.CreateGoal(business.WithTurnKey(ctx, turn, turnStart), "alice", "Write", "book")
		}
		_, err := create("t1")
		require.ErrorIs(t, err, errDatabase)

		events.eventType = ""
		goal, err := create("t1")
		require.NoError(t, err, "the retry knows its own goal")
		again, err := create("t1")
		require.NoError(t, err)
		require.Equal(t, goal.GetID(), again.GetID())
		_, err = create("t2")
		require.ErrorIs(t, err, business.ErrTitleTaken, "another message does not own it")

		id, err := xid.FromString(goal.GetID())
		require.NoError(t, err)
		require.Equal(t, turnStart.Unix(), id.Time().Unix(), "and it is dated by the message")
		list, err := goals.ListGoals(ctx, "alice", "")
		require.NoError(t, err)
		require.Len(t, list, 1)
		require.Equal(t, 1, countType(e.goalEvents(t, goal.GetID()), models.EventGoalCreated))
	})
}

func (s *Suite) TestTransitionRecoversItsMissingEvent() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		events := &eventsFailing{EventRepository: e.repos.Event}
		goals := business.NewGoalService(e.repos.Goal, events)
		goal, err := goals.CreateGoal(ctx, "alice", "Run", "")
		require.NoError(t, err)
		move := func(turn string, to models.GoalStatus) error {
			_, moveErr := goals.TransitionGoal(
				business.WithTurnKey(ctx, turn, turnStart), "alice", goal.GetID(), to, "")
			return moveErr
		}

		events.eventType = models.EventGoalPaused
		require.ErrorIs(t, move("t1", models.GoalStatusPaused), errDatabase)
		events.eventType = ""
		require.NoError(t, move("t1", models.GoalStatusPaused))
		require.NoError(t, move("t1", models.GoalStatusPaused))
		require.Equal(t, 1, countType(e.goalEvents(t, goal.GetID()), models.EventGoalPaused))
		require.NoError(t, move("t2", models.GoalStatusPaused))
		require.Equal(t, 1, countType(e.goalEvents(t, goal.GetID()), models.EventGoalPaused),
			"pausing a paused goal records nothing")

		// Replaying the pause once the goal was resumed does not pause it again.
		require.NoError(t, move("t3", models.GoalStatusActive))
		require.NoError(t, move("t1", models.GoalStatusPaused))
		got, err := goals.GetGoal(ctx, "alice", goal.GetID())
		require.NoError(t, err)
		require.Equal(t, models.GoalStatusActive, got.Status)
	})
}

// goalsRacing changes the goal behind the service's back just before its update.
type goalsRacing struct {
	repository.GoalRepository
	race func()
}

func (r goalsRacing) Update(ctx context.Context, g *models.Goal, fields ...string) (int64, error) {
	r.race()
	return r.GoalRepository.Update(ctx, g, fields...)
}

func (s *Suite) TestLostGoalUpdateIsNotReportedAsDone() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Run", "")
		require.NoError(t, err)
		goals := business.NewGoalService(goalsRacing{e.repos.Goal, func() {
			_, raceErr := e.goals.UpdateGoal(ctx, "alice", goal.GetID(), "", "changed meanwhile")
			require.NoError(t, raceErr)
		}}, e.repos.Event)

		_, err = goals.TransitionGoal(ctx, "alice", goal.GetID(), models.GoalStatusPaused, "")
		require.ErrorIs(t, err, business.ErrConflict)
		_, err = goals.UpdateGoal(ctx, "alice", goal.GetID(), "Walk", "")
		require.ErrorIs(t, err, business.ErrConflict)

		require.Zero(t, countType(e.goalEvents(t, goal.GetID()), models.EventGoalPaused))
		got, err := e.goals.GetGoal(ctx, "alice", goal.GetID())
		require.NoError(t, err)
		require.Equal(t, models.GoalStatusActive, got.Status)
		require.Equal(t, "Run", got.Title)
	})
}

func (s *Suite) TestOnlyTheNamedStepIsAcceptedOrRejected() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Run", "")
		require.NoError(t, err)
		id := goal.GetID()
		seen, err := e.coach.ProposeNextAction(ctx, "alice", id, "")
		require.NoError(t, err)
		newer, err := e.coach.ProposeNextAction(ctx, "alice", id, "")
		require.NoError(t, err)

		before := len(e.goalEvents(t, id))
		_, err = e.coach.AcceptProposal(ctx, "alice", id, seen.TaskEventID, 0, nil)
		require.ErrorIs(t, err, business.ErrProposalChanged)
		require.ErrorIs(t, e.coach.RejectProposal(ctx, "alice", id, seen.TaskEventID, ""), business.ErrProposalChanged)
		require.Len(t, e.goalEvents(t, id), before, "nothing changed")

		result, err := e.coach.AcceptProposal(ctx, "alice", id, newer.TaskEventID, 0, nil)
		require.NoError(t, err)
		require.Equal(t, newer.TaskEventID, result.TaskEventID)
	})
}

// A step proposed while an older one is being accepted stays open.
func (s *Suite) TestLateAcceptLeavesTheNewerStepOpen() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Run", "")
		require.NoError(t, err)
		id := goal.GetID()
		seen, err := e.coach.ProposeNextAction(ctx, "alice", id, "")
		require.NoError(t, err)
		events := &eventsRacing{EventRepository: e.repos.Event}
		events.race = func() {
			_, raceErr := e.coach.ProposeNextAction(ctx, "alice", id, "")
			require.NoError(t, raceErr)
		}
		coach := business.NewCoachService(events, e.repos.Goal, e.repos.LLMUsage, e.llm, nil, 0)
		_, err = coach.AcceptProposal(ctx, "alice", id, seen.TaskEventID, 0, nil)
		require.NoError(t, err)

		task := business.CurrentTask(e.goalEvents(t, id))
		require.NotEqual(t, seen.TaskEventID, task.Proposal.GetID())
		require.False(t, task.Accepted, "nobody agreed to this one")
	})
}

// eventsRacing runs race once, right before the first append.
type eventsRacing struct {
	repository.EventRepository
	once sync.Once
	race func()
}

func (r *eventsRacing) Append(ctx context.Context, e *models.Event) error {
	r.once.Do(r.race)
	// The race took the sequence number: give this event the next one.
	seq, err := r.NextSeq(ctx, e.GoalID)
	if err != nil {
		return err
	}
	e.Seq = seq
	return r.EventRepository.Append(ctx, e)
}

func (s *Suite) TestReviewIsSavedEvenWhenTheCoachIsAway() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Book", "")
		require.NoError(t, err)
		e.llm.err = errors.New("down")
		_, err = e.review.SubmitReview(ctx, "alice", goal.GetID(), &business.ReviewAnswers{Confidence: 3})
		require.ErrorIs(t, err, business.ErrReviewSaved)
		require.ErrorIs(t, err, business.ErrUnavailable)
		require.Equal(t, 1, countType(e.goalEvents(t, goal.GetID()), models.EventReviewCompleted))
	})
}

// recordingPool notes every query that may go to a replica.
type recordingPool struct {
	pool.Pool
	mu       sync.Mutex
	replicas int
}

func (p *recordingPool) DB(ctx context.Context, readOnly bool) *gorm.DB {
	if readOnly {
		p.mu.Lock()
		p.replicas++
		p.mu.Unlock()
	}
	return p.Pool.DB(ctx, readOnly)
}

// What these return is acted on at once, so a lagging replica will not do.
func (s *Suite) TestDecisionReadsUseThePrimary() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		dbPool := &recordingPool{Pool: e.pool}
		repos := repository.NewRepositories(ctx, dbPool, e.work)
		dbPool.replicas = 0 // the constructors only read the schema
		goals := business.NewGoalService(repos.Goal, repos.Event)
		goal, err := goals.CreateGoal(ctx, "alice", "Run", "")
		require.NoError(t, err)
		_, err = goals.GetGoal(ctx, "alice", goal.GetID())
		require.NoError(t, err)
		_, err = goals.ListGoals(ctx, "alice", "active")
		require.NoError(t, err)
		_, err = business.NewPreferencesService(repos.UserPreferences).GetOrCreate(ctx, "alice")
		require.NoError(t, err)
		require.Zero(t, dbPool.replicas)
	})
}
