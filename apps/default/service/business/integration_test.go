package business_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testpostgres"
	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// fakeCoach stands in for the external LLM; everything else is real.
type fakeCoach struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *fakeCoach) ProposeNextAction(_ context.Context, in *business.CoachInput) (*business.TaskProposal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &business.TaskProposal{
		NextAction:       "Outline " + in.Goal.Title,
		EstimatedMinutes: 500,
		Rationale:        "start small",
	}, nil
}

func (f *fakeCoach) GenerateEncouragement(context.Context, *business.CoachInput) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return "You showed up.", f.err
}

func (f *fakeCoach) ReviewAndImprove(
	context.Context, *business.CoachInput, *business.ReviewAnswers,
) (*business.ReviewImprovement, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return &business.ReviewImprovement{
		ProcessChange:    "Work mornings",
		NextAction:       "Block 9am",
		EstimatedMinutes: 30,
	}, f.err
}

type env struct {
	repos  *repository.Repositories
	goals  *business.GoalService
	coach  *business.CoachService
	review *business.ReviewService
	prefs  *business.PreferencesService
	llm    *fakeCoach
}

type Suite struct {
	frametests.FrameBaseTestSuite
}

func TestBusiness(t *testing.T) {
	suite.Run(t, new(Suite))
}

func (s *Suite) SetupSuite() {
	s.InitResourceFunc = func(_ context.Context) []definition.TestResource {
		return []definition.TestResource{testpostgres.NewWithOpts("overdo_test", definition.WithUserName("overdo"))}
	}
	s.FrameBaseTestSuite.SetupSuite()
}

// run gives each test its own migrated database.
func (s *Suite) run(quota int, fn func(t *testing.T, ctx context.Context, e *env)) {
	deps := []*definition.DependencyOption{
		definition.NewDependancyOption("pg", util.RandomAlphaNumericString(6), s.Resources()),
	}
	frametests.WithTestDependencies(s.T(), deps, func(t *testing.T, dep *definition.DependencyOption) {
		t.Setenv("OTEL_TRACES_EXPORTER", "none")
		ctx := t.Context()

		ds, cleanup, err := dep.ByIsDatabase(ctx).GetRandomisedDS(ctx, dep.Prefix())
		require.NoError(t, err)
		t.Cleanup(func() { cleanup(context.Background()) })

		var cfg appconfig.Config
		cfg.RunServiceSecurely = false
		cfg.DatabasePrimaryURL = []string{ds.String()}
		cfg.DatabaseMaxOpenConnections = 20

		ctx, svc := frame.NewServiceWithContext(ctx, frame.WithName("overdo-test"), frame.WithConfig(&cfg),
			frametests.WithNoopDriver(), frame.WithDatastore())
		t.Cleanup(func() { svc.Stop(context.Background()) })

		require.NoError(t, repository.Migrate(ctx, svc.DatastoreManager(), "../../migrations/0001"))

		pool := svc.DatastoreManager().GetPool(ctx, datastore.DefaultPoolName)
		repos := repository.NewRepositories(ctx, pool, svc.WorkManager())
		llm := &fakeCoach{}
		fn(t, ctx, &env{
			repos:  repos,
			goals:  business.NewGoalService(repos.Goal, repos.Event),
			coach:  business.NewCoachService(repos.Event, repos.Goal, llm, nil, quota),
			review: business.NewReviewService(repos.Event, repos.Goal, llm, quota),
			prefs:  business.NewPreferencesService(repos.UserPreferences),
			llm:    llm,
		})
	})
}

func (s *Suite) TestCoachingLoop() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "  Write a book ", "300 pages")
		require.NoError(t, err)
		require.Equal(t, "Write a book", goal.Title)

		proposal, err := e.coach.ProposeNextAction(ctx, "alice", goal.GetID(), "I have an hour")
		require.NoError(t, err)
		require.Equal(t, 120, proposal.EstimatedMinutes, "estimate is clamped")
		require.NotEmpty(t, proposal.TaskEventID)

		accepted, err := e.coach.AcceptProposal(ctx, "alice", goal.GetID(), 0)
		require.NoError(t, err)
		require.Equal(t, proposal.TaskEventID, accepted.TaskEventID)

		again, err := e.coach.AcceptProposal(ctx, "alice", goal.GetID(), 0)
		require.NoError(t, err, "accepting twice is idempotent")
		require.Equal(t, accepted.TaskEventID, again.TaskEventID)

		require.NoError(t, e.coach.CompleteSession(ctx, "alice", goal.GetID(), 45, "drafted outline", true))
		require.NoError(t, e.coach.ReportBlocked(ctx, "alice", goal.GetID(), "no time", "time"))

		dash, err := e.coach.GetGoalDashboard(ctx, "alice", goal.GetID())
		require.NoError(t, err)
		require.Equal(t, 1, dash.Progress.CompletedTasks)
		require.Equal(t, 1, dash.Progress.TotalTasks)
		require.Equal(t, 0, dash.Progress.OpenTasks)
		require.Equal(t, 45, dash.Effort.TotalTimeSpent)
		require.Equal(t, 1, dash.Effort.WorkSessions)
		require.Equal(t, 1, dash.Effort.ActiveDays)
		require.Equal(t, 1, dash.Effort.RetryCount)
		require.Equal(t, "rising", dash.Signals.Momentum)
		require.Nil(t, dash.CurrentTask)

		_, err = e.coach.AcceptProposal(ctx, "alice", goal.GetID(), 0)
		require.ErrorIs(t, err, business.ErrConflict, "nothing left to accept")

		improvement, err := e.review.SubmitReview(ctx, "alice", goal.GetID(), &business.ReviewAnswers{
			WhatWentWell: "focus", WhatWasHard: "time", WhatToChange: "mornings", Confidence: 4,
		})
		require.NoError(t, err)
		dash, err = e.coach.GetGoalDashboard(ctx, "alice", goal.GetID())
		require.NoError(t, err)
		require.NotNil(t, dash.CurrentTask)
		require.Equal(t, improvement.TaskEventID, dash.CurrentTask.TaskEventID)

		require.NoError(t, e.coach.RejectProposal(ctx, "alice", goal.GetID(), "not now"))
		dash, err = e.coach.GetGoalDashboard(ctx, "alice", goal.GetID())
		require.NoError(t, err)
		require.Nil(t, dash.CurrentTask)
		require.Equal(t, 1, dash.Progress.TotalTasks)
	})
}

func (s *Suite) TestOwnershipIsolation() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Private goal", "")
		require.NoError(t, err)
		id := goal.GetID()

		_, err = e.goals.GetGoal(ctx, "mallory", id)
		require.ErrorIs(t, err, business.ErrNotFound)
		_, err = e.goals.UpdateGoal(ctx, "mallory", id, "pwned", "")
		require.ErrorIs(t, err, business.ErrNotFound)
		_, err = e.goals.TransitionGoal(ctx, "mallory", id, models.GoalStatusAbandoned, "")
		require.ErrorIs(t, err, business.ErrNotFound)
		_, err = e.coach.ProposeNextAction(ctx, "mallory", id, "")
		require.ErrorIs(t, err, business.ErrNotFound)
		_, err = e.coach.GetGoalDashboard(ctx, "mallory", id)
		require.ErrorIs(t, err, business.ErrNotFound)
		require.ErrorIs(t, e.coach.CompleteSession(ctx, "mallory", id, 10, "", false), business.ErrNotFound)
		require.ErrorIs(t, e.review.StartReview(ctx, "mallory", id), business.ErrNotFound)
		_, err = e.goals.GetGoal(ctx, "", id)
		require.ErrorIs(t, err, business.ErrNotFound, "an empty subject owns nothing")
		require.Zero(t, e.llm.calls, "no LLM call for another user's goal")

		list, err := e.goals.ListGoals(ctx, "mallory", "")
		require.NoError(t, err)
		require.Empty(t, list)
	})
}

func (s *Suite) TestConcurrentAppendsGetDistinctSequences() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Run", "")
		require.NoError(t, err)

		const writers = 12
		var wg sync.WaitGroup
		errs := make(chan error, writers)
		for range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- e.coach.CompleteSession(ctx, "alice", goal.GetID(), 10, "", false)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}

		events, err := e.repos.Event.ListAllByGoal(ctx, goal.GetID())
		require.NoError(t, err)
		require.Len(t, events, writers+1)
		for i, ev := range events {
			require.Equal(t, int64(i+1), ev.Seq)
		}
	})
}

func (s *Suite) TestDailyQuota() {
	s.run(2, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Learn Go", "")
		require.NoError(t, err)

		_, err = e.coach.ProposeNextAction(ctx, "alice", goal.GetID(), "")
		require.NoError(t, err)
		_, err = e.review.SubmitReview(ctx, "alice", goal.GetID(), &business.ReviewAnswers{Confidence: 3})
		require.NoError(t, err, "a review is one call, not two")
		_, err = e.coach.GetEncouragement(ctx, "alice", goal.GetID())
		require.ErrorIs(t, err, business.ErrRateLimited)
		_, err = e.coach.ProposeNextAction(ctx, "alice", goal.GetID(), "")
		require.ErrorIs(t, err, business.ErrRateLimited)
		require.Equal(t, 2, e.llm.calls, "the quota is checked before calling the LLM")
	})
}

func (s *Suite) TestLLMFailureIsMetered() {
	s.run(1, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Ship", "")
		require.NoError(t, err)
		e.llm.err = errors.New("upstream 503")

		_, err = e.coach.ProposeNextAction(ctx, "alice", goal.GetID(), "")
		require.ErrorIs(t, err, business.ErrUnavailable)

		events, err := e.repos.Event.ListAllByGoal(ctx, goal.GetID())
		require.NoError(t, err)
		require.Len(t, events, 2, "goal.created and the failure; no proposal")
		require.Equal(t, models.EventLLMFailed, events[1].Type)

		e.llm.err = nil
		_, err = e.coach.ProposeNextAction(ctx, "alice", goal.GetID(), "")
		require.ErrorIs(t, err, business.ErrRateLimited, "a failed call uses the quota")
	})
}

func (s *Suite) TestGoalLifecycleRules() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Garden", "")
		require.NoError(t, err)

		_, err = e.goals.CreateGoal(ctx, "alice", "Garden", "")
		require.ErrorIs(t, err, business.ErrConflict, "duplicate open title")
		_, err = e.goals.CreateGoal(ctx, "bob", "Garden", "")
		require.NoError(t, err, "titles are unique per user")
		_, err = e.goals.CreateGoal(ctx, "alice", " ", "")
		require.ErrorIs(t, err, business.ErrInvalidArgument)

		_, err = e.goals.TransitionGoal(ctx, "alice", goal.GetID(), models.GoalStatusPaused, "")
		require.NoError(t, err)
		_, err = e.coach.ProposeNextAction(ctx, "alice", goal.GetID(), "")
		require.ErrorIs(t, err, business.ErrConflict, "paused goals are not coached")

		_, err = e.goals.TransitionGoal(ctx, "alice", goal.GetID(), models.GoalStatusCompleted, "")
		require.NoError(t, err)
		_, err = e.goals.TransitionGoal(ctx, "alice", goal.GetID(), models.GoalStatusActive, "")
		require.ErrorIs(t, err, business.ErrConflict, "completed goals stay completed")

		_, err = e.goals.CreateGoal(ctx, "alice", "Garden", "")
		require.NoError(t, err, "a finished goal's title can be reused")
	})
}

func (s *Suite) TestPreferences() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		prefs, err := e.prefs.GetOrCreate(ctx, "alice")
		require.NoError(t, err)
		require.Equal(t, []int{1, 2, 3, 4, 5}, prefs.WorkingDays)

		_, err = e.prefs.Update(ctx, "alice", &business.PreferencesUpdate{Timezone: "Mars/Olympus"})
		require.ErrorIs(t, err, business.ErrInvalidArgument)
		_, err = e.prefs.Update(ctx, "alice", &business.PreferencesUpdate{WorkingHoursEnd: "08:00"})
		require.ErrorIs(t, err, business.ErrInvalidArgument, "end before start")

		_, err = e.prefs.Update(ctx, "alice", &business.PreferencesUpdate{
			Timezone: "Africa/Nairobi", WorkingHoursStart: "07:30", WorkingDays: []int{1, 3, 5},
		})
		require.NoError(t, err)

		reloaded, err := e.prefs.GetOrCreate(ctx, "alice")
		require.NoError(t, err)
		require.Equal(t, "Africa/Nairobi", reloaded.Timezone)
		require.Equal(t, []int{1, 3, 5}, reloaded.WorkingDays)
		require.Contains(t, reloaded.WorkingHoursStart, "07:30")
	})
}
