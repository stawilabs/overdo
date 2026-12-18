package business_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testpostgres"
	"github.com/pitabwire/frame/v3/workerpool"
	"github.com/pitabwire/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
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

func (f *fakeCoach) Interpret(context.Context, *business.InterpretInput) (*business.Intent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return &business.Intent{Kind: business.IntentSmalltalk, Confidence: 1}, f.err
}

var (
	// turnStart is when every turn of these tests began.
	turnStart = time.Now()
	// leased is when the leases of these tests' turns end.
	leased = turnStart.UTC().Truncate(time.Microsecond).Add(time.Hour)
)

type env struct {
	pool   pool.Pool
	work   workerpool.Manager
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

		dbPool := svc.DatastoreManager().GetPool(ctx, datastore.DefaultPoolName)
		repos := repository.NewRepositories(ctx, dbPool, svc.WorkManager())
		llm := &fakeCoach{}
		fn(t, ctx, &env{
			pool:   dbPool,
			work:   svc.WorkManager(),
			repos:  repos,
			goals:  business.NewGoalService(repos.Goal, repos.Event),
			coach:  business.NewCoachService(repos.Event, repos.Goal, repos.LLMUsage, llm, nil, quota),
			review: business.NewReviewService(repos.Event, repos.Goal, repos.LLMUsage, llm, quota),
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

		accepted, err := e.coach.AcceptProposal(ctx, "alice", goal.GetID(), "", 0, nil)
		require.NoError(t, err)
		require.Equal(t, proposal.TaskEventID, accepted.TaskEventID)

		again, err := e.coach.AcceptProposal(ctx, "alice", goal.GetID(), "", 0, nil)
		require.NoError(t, err, "accepting twice is idempotent")
		require.Equal(t, accepted.TaskEventID, again.TaskEventID)

		require.NoError(t, e.coach.CompleteSession(ctx, "alice", goal.GetID(), "", 45, "drafted outline", true))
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

		_, err = e.coach.AcceptProposal(ctx, "alice", goal.GetID(), "", 0, nil)
		require.ErrorIs(t, err, business.ErrConflict, "nothing left to accept")

		improvement, err := e.review.SubmitReview(ctx, "alice", goal.GetID(), &business.ReviewAnswers{
			WhatWentWell: "focus", WhatWasHard: "time", WhatToChange: "mornings", Confidence: 4,
		})
		require.NoError(t, err)
		dash, err = e.coach.GetGoalDashboard(ctx, "alice", goal.GetID())
		require.NoError(t, err)
		require.NotNil(t, dash.CurrentTask)
		require.Equal(t, improvement.TaskEventID, dash.CurrentTask.TaskEventID)

		require.NoError(t, e.coach.RejectProposal(ctx, "alice", goal.GetID(), "", "not now"))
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
		require.ErrorIs(t, e.coach.CompleteSession(ctx, "mallory", id, "", 10, "", false), business.ErrNotFound)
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
				errs <- e.coach.CompleteSession(ctx, "alice", goal.GetID(), "", 10, "", false)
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

// fakeCalendar stands in for Google/Microsoft.
type fakeCalendar struct {
	mu      sync.Mutex
	created map[string]calendar.Event
	nextID  int
}

func (f *fakeCalendar) Name() string { return "google" }

func (f *fakeCalendar) GetAuthURL(state string) string {
	return "https://provider.test/auth?state=" + url.QueryEscape(state)
}

func (f *fakeCalendar) ExchangeCode(_ context.Context, code string) (*calendar.OAuthTokens, error) {
	return &calendar.OAuthTokens{
		AccessToken: "access-" + code, RefreshToken: "refresh-" + code,
		TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour),
	}, nil
}

func (f *fakeCalendar) RefreshToken(context.Context, string) (*calendar.OAuthTokens, error) {
	return nil, errors.New("unexpected refresh")
}

func (f *fakeCalendar) ListCalendars(context.Context, *calendar.OAuthTokens) ([]calendar.ExternalCalendar, error) {
	return nil, nil
}

func (f *fakeCalendar) BusyPeriods(
	context.Context, *calendar.OAuthTokens, string, time.Time, time.Time,
) ([]calendar.TimeSlot, error) {
	return nil, nil
}

func (f *fakeCalendar) CreateEvent(
	_ context.Context, tokens *calendar.OAuthTokens, _ string, event *calendar.Event,
) (string, error) {
	if tokens.AccessToken != "access-good-code" {
		return "", errors.New("tokens were not decrypted")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	id := "evt-" + strconv.Itoa(f.nextID)
	f.created[id] = *event
	return id, nil
}

func (f *fakeCalendar) UpdateEvent(context.Context, *calendar.OAuthTokens, string, string, *calendar.Event) error {
	return nil
}

func (f *fakeCalendar) DeleteEvent(_ context.Context, _ *calendar.OAuthTokens, _ string, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.created, id)
	return nil
}

func (s *Suite) TestCalendarConnectScheduleCancel() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		fake := &fakeCalendar{created: map[string]calendar.Event{}}
		cal := business.NewCalendarService(e.repos.CalendarEntry, e.repos.OAuthToken, e.repos.UserPreferences,
			map[models.CalendarProvider]calendar.Provider{ //nolint:exhaustive // only Google is faked
				models.CalendarProviderGoogle: fake,
			},
			bytes.Repeat([]byte{7}, 32), business.NewOAuthStateSigner(bytes.Repeat([]byte{9}, 32), time.Minute), 14)
		coach := business.NewCoachService(e.repos.Event, e.repos.Goal, e.repos.LLMUsage, e.llm, cal, 0)

		authURL, err := cal.GetAuthURL("mallory", models.CalendarProviderGoogle)
		require.NoError(t, err)
		parsed, err := url.Parse(authURL)
		require.NoError(t, err)
		malloryState := parsed.Query().Get("state")

		err = cal.HandleOAuthCallback(ctx, "alice", models.CalendarProviderGoogle, malloryState, "good-code")
		require.ErrorIs(t, err, business.ErrInvalidState, "a link started by someone else is refused")
		_, err = e.repos.OAuthToken.GetByUserAndProvider(ctx, "mallory", models.CalendarProviderGoogle)
		require.True(t, repository.IsNotFound(err), "nothing was attached to mallory")

		authURL, err = cal.GetAuthURL("alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		parsed, err = url.Parse(authURL)
		require.NoError(t, err)
		require.NoError(t, cal.HandleOAuthCallback(ctx, "alice", models.CalendarProviderGoogle,
			parsed.Query().Get("state"), "good-code"))

		stored, err := e.repos.OAuthToken.GetByUserAndProvider(ctx, "alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		require.NotContains(t, stored.AccessToken, "good-code", "tokens are encrypted at rest")

		goal, err := e.goals.CreateGoal(ctx, "alice", "Run a marathon", "")
		require.NoError(t, err)
		_, err = coach.ProposeNextAction(ctx, "alice", goal.GetID(), "")
		require.NoError(t, err)
		accepted, err := coach.AcceptProposal(ctx, "alice", goal.GetID(), "", 30, nil)
		require.NoError(t, err)
		require.Empty(t, accepted.ScheduleError)
		require.NotNil(t, accepted.Scheduled)
		require.Equal(t, 30*time.Minute, accepted.Scheduled.EndsAt.Sub(accepted.Scheduled.StartsAt))
		require.Len(t, fake.created, 1)

		upcoming, err := cal.ListUpcoming(ctx, "alice", 10)
		require.NoError(t, err)
		require.Len(t, upcoming, 1)

		require.NoError(t, coach.RejectProposal(ctx, "alice", goal.GetID(), "", "plans changed"))
		require.Empty(t, fake.created, "the calendar block is removed")
		upcoming, err = cal.ListUpcoming(ctx, "alice", 10)
		require.NoError(t, err)
		require.Empty(t, upcoming)

		require.NoError(t, cal.Disconnect(ctx, "alice", models.CalendarProviderGoogle))
		_, err = e.repos.OAuthToken.GetByUserAndProvider(ctx, "alice", models.CalendarProviderGoogle)
		require.True(t, repository.IsNotFound(err))
	})
}

func (s *Suite) TestTurnKeyMakesAppendsIdempotent() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Run", "")
		require.NoError(t, err)

		for range 2 {
			turn := business.WithTurnKey(ctx, "turn-1", turnStart)
			require.NoError(t, e.coach.CompleteSession(turn, "alice", goal.GetID(), "", 30, "x", true))
		}
		events, err := e.repos.Event.ListAllByGoal(ctx, goal.GetID())
		require.NoError(t, err)
		require.Equal(t, 1, countType(events, models.EventSessionCompleted))
		require.Equal(t, 1, countType(events, models.EventTaskCompleted))

		// A different turn is new work; no key at all is never deduplicated.
		turn2 := business.WithTurnKey(ctx, "turn-2", turnStart)
		require.NoError(t, e.coach.CompleteSession(turn2, "alice", goal.GetID(), "", 30, "x", true))
		for range 2 {
			require.NoError(t, e.coach.CompleteSession(ctx, "alice", goal.GetID(), "", 30, "x", true))
		}
		events, err = e.repos.Event.ListAllByGoal(ctx, goal.GetID())
		require.NoError(t, err)
		require.Equal(t, 4, countType(events, models.EventSessionCompleted))
	})
}

func (s *Suite) TestTurnKeyCountsRepeatedTypesWithinATurn() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Run", "")
		require.NoError(t, err)

		first := business.WithTurnKey(ctx, "turn-1", turnStart)
		next, ok := business.NextTurnKey(first, models.EventSessionCompleted)
		require.True(t, ok)
		require.Equal(t, "turn-1:session.completed:1", next)
		again, _ := business.NextTurnKey(first, models.EventSessionCompleted)
		require.Equal(t, next, again, "peeking does not consume")

		require.NoError(t, e.coach.CompleteSession(first, "alice", goal.GetID(), "", 10, "", false))
		require.NoError(t, e.coach.CompleteSession(first, "alice", goal.GetID(), "", 10, "", false))
		next, _ = business.NextTurnKey(first, models.EventSessionCompleted)
		require.Equal(t, "turn-1:session.completed:3", next)

		// A redelivery starts a fresh context and replays both appends.
		redelivered := business.WithTurnKey(ctx, "turn-1", turnStart)
		require.NoError(t, e.coach.CompleteSession(redelivered, "alice", goal.GetID(), "", 10, "", false))
		require.NoError(t, e.coach.CompleteSession(redelivered, "alice", goal.GetID(), "", 10, "", false))
		events, err := e.repos.Event.ListAllByGoal(ctx, goal.GetID())
		require.NoError(t, err)
		require.Equal(t, 2, countType(events, models.EventSessionCompleted))

		_, ok = business.TurnKeyFrom(ctx)
		require.False(t, ok)
	})
}

func (s *Suite) TestCreateGoalReplaysUnderTurnKey() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		first, err := e.goals.CreateGoal(business.WithTurnKey(ctx, "turn-1", turnStart), "alice", "Write", "book")
		require.NoError(t, err)
		again, err := e.goals.CreateGoal(business.WithTurnKey(ctx, "turn-1", turnStart), "alice", "Write", "book")
		require.NoError(t, err, "a redelivered turn is not a title conflict")
		require.Equal(t, first.GetID(), again.GetID())
		require.Equal(t, "Write", again.Title)

		list, err := e.goals.ListGoals(ctx, "alice", "")
		require.NoError(t, err)
		require.Len(t, list, 1)
	})
}

func (s *Suite) TestProposeReplaysWithoutLLM() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Write", "")
		require.NoError(t, err)

		first, err := e.coach.ProposeNextAction(
			business.WithTurnKey(ctx, "turn-1", turnStart),
			"alice",
			goal.GetID(),
			"go",
		)
		require.NoError(t, err)
		again, err := e.coach.ProposeNextAction(
			business.WithTurnKey(ctx, "turn-1", turnStart),
			"alice",
			goal.GetID(),
			"go",
		)
		require.NoError(t, err)

		require.Equal(t, 1, e.llm.calls, "the redelivery must not call the LLM")
		require.Equal(t, first, again)
		require.NotEmpty(t, again.TaskEventID)
	})
}

func (s *Suite) TestProposeReplayForAnotherGoalConflicts() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		a, err := e.goals.CreateGoal(ctx, "alice", "Write", "")
		require.NoError(t, err)
		b, err := e.goals.CreateGoal(ctx, "alice", "Run", "")
		require.NoError(t, err)

		_, err = e.coach.ProposeNextAction(business.WithTurnKey(ctx, "turn-1", turnStart), "alice", a.GetID(), "")
		require.NoError(t, err)
		_, err = e.coach.ProposeNextAction(business.WithTurnKey(ctx, "turn-1", turnStart), "alice", b.GetID(), "")
		require.ErrorIs(t, err, business.ErrConflict)
		require.Equal(t, 1, e.llm.calls)
	})
}

func countType(events []*models.Event, eventType string) int {
	n := 0
	for _, ev := range events {
		if ev.Type == eventType {
			n++
		}
	}
	return n
}

func (s *Suite) TestAcceptStoresScheduledAt() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Write", "")
		require.NoError(t, err)
		_, err = e.coach.ProposeNextAction(ctx, "alice", goal.GetID(), "")
		require.NoError(t, err)

		past := time.Now().Add(-time.Hour)
		_, err = e.coach.AcceptProposal(ctx, "alice", goal.GetID(), "", 0, &past)
		require.ErrorIs(t, err, business.ErrInvalidArgument)

		at := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
		result, err := e.coach.AcceptProposal(ctx, "alice", goal.GetID(), "", 0, &at)
		require.NoError(t, err)
		require.NotNil(t, result.ScheduledAt)
		require.True(t, at.Equal(*result.ScheduledAt))

		accepted, err := e.repos.Event.LatestByGoalAndType(ctx, goal.GetID(), models.EventTaskAccepted)
		require.NoError(t, err)
		var payload models.TaskAcceptedPayload
		require.NoError(t, json.Unmarshal(accepted.Payload, &payload))
		require.NotNil(t, payload.ScheduledAt)
		require.True(t, at.Equal(*payload.ScheduledAt))
	})
}

func (s *Suite) TestTurnInsertIsIdempotent() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		first, created, err := e.repos.Turn.Insert(ctx,
			&models.Turn{MessageID: "m1", UserID: "alice", Channel: "chat", LeasedUntil: leased})
		require.NoError(t, err)
		require.True(t, created)
		require.Equal(t, models.TurnReceived, first.Status)

		again, created, err := e.repos.Turn.Insert(ctx,
			&models.Turn{MessageID: "m1", UserID: "alice", Channel: "chat", LeasedUntil: leased})
		require.NoError(t, err)
		require.False(t, created)
		require.Equal(t, first.GetID(), again.GetID(), "a redelivered message finds its turn")

		require.NoError(t, e.repos.Turn.MarkApplied(ctx, "m1", leased, "propose", "r1", "Try this"))
		stored, created, err := e.repos.Turn.Insert(ctx, &models.Turn{MessageID: "m1", UserID: "alice"})
		require.NoError(t, err)
		require.False(t, created)
		require.Equal(t, models.TurnApplied, stored.Status)
		require.Equal(t, "Try this", stored.ReplyText)
		require.Equal(t, "r1", stored.ReplyMessageID)
		require.ErrorIs(t, e.repos.Turn.MarkApplied(ctx, "m1", leased, "x", "r2", "other"), repository.ErrConflict,
			"an applied turn is not applied again")

		second, _, err := e.repos.Turn.Insert(ctx, &models.Turn{MessageID: "m2", UserID: "alice"})
		require.NoError(t, err)
		n, err := e.repos.Turn.CountUpTo(ctx, first, time.Hour)
		require.NoError(t, err)
		require.EqualValues(t, 1, n, "later messages do not change an earlier one's position")
		n, err = e.repos.Turn.CountUpTo(ctx, second, time.Hour)
		require.NoError(t, err)
		require.EqualValues(t, 2, n)
	})
}

func (s *Suite) TestLeaseIsExclusiveUntilExpiry() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		_, _, err := e.repos.Turn.Insert(ctx, &models.Turn{MessageID: "m1", UserID: "alice"})
		require.NoError(t, err)

		now := time.Now()
		lease := 3 * time.Minute

		const workers = 8
		var won int32
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, takeErr := e.repos.Turn.TakeLease(ctx, "m1", now, lease)
				assert.NoError(t, takeErr)
				if ok {
					atomic.AddInt32(&won, 1)
				}
			}()
		}
		wg.Wait()
		require.EqualValues(t, 1, won, "exactly one worker holds the lease")

		ok, err := e.repos.Turn.TakeLease(ctx, "m1", now.Add(lease-time.Second), lease)
		require.NoError(t, err)
		require.False(t, ok, "still leased")

		ok, err = e.repos.Turn.TakeLease(ctx, "m1", now.Add(lease+time.Second), lease)
		require.NoError(t, err)
		require.True(t, ok, "an expired lease can be taken over")

		require.NoError(t, e.repos.Turn.MarkStatus(ctx, "m1", models.TurnReplied))
		ok, err = e.repos.Turn.TakeLease(ctx, "m1", now.Add(time.Hour), lease)
		require.NoError(t, err)
		require.False(t, ok, "a replied turn is never leased again")
		require.ErrorIs(t, e.repos.Turn.MarkStatus(ctx, "missing", models.TurnDropped), repository.ErrConflict)
	})
}

func (s *Suite) TestStateSaveDetectsConcurrentWrite() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		_, err := e.repos.State.Get(ctx, "alice")
		require.True(t, repository.IsNotFound(err))

		created := &models.ConversationState{UserID: "alice", FocusGoalID: "g1"}
		require.NoError(t, e.repos.State.Save(ctx, created))
		require.ErrorIs(t, e.repos.State.Save(ctx, &models.ConversationState{UserID: "alice"}),
			repository.ErrConflict, "a second creator loses")

		a, err := e.repos.State.Get(ctx, "alice")
		require.NoError(t, err)
		b, err := e.repos.State.Get(ctx, "alice")
		require.NoError(t, err)

		a.Awaiting = "confirm"
		a.Turns = datatypes.JSON(`[{"role":"user","text":"hi"}]`)
		require.NoError(t, e.repos.State.Save(ctx, a))
		require.Greater(t, a.Version, b.Version)

		b.Awaiting = "other"
		require.ErrorIs(t, e.repos.State.Save(ctx, b), repository.ErrConflict, "b read a stale version")

		got, err := e.repos.State.Get(ctx, "alice")
		require.NoError(t, err)
		require.Equal(t, "confirm", got.Awaiting)
		require.Equal(t, "g1", got.FocusGoalID)
		require.JSONEq(t, `[{"role":"user","text":"hi"}]`, string(got.Turns))

		require.NoError(t, e.repos.State.Save(ctx, a), "saving again from the new version works")
	})
}

func (s *Suite) TestOnePersonIsClaimedByOneMessage() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		states := e.repos.State
		now := leased
		until := now.Add(time.Minute)
		claim := func(id string, at time.Time) bool {
			ok, err := states.Claim(ctx, "alice", id, at, at.Add(time.Minute))
			require.NoError(t, err)
			return ok
		}
		require.True(t, claim("m1", now), "this also creates the state")
		require.False(t, claim("m2", now))
		require.False(t, claim("m1", now), "not even another delivery of the same message")

		held, err := states.Get(ctx, "alice")
		require.NoError(t, err)
		held.Awaiting = "minutes"
		require.NoError(t, states.SaveClaimed(ctx, held))
		require.NoError(t, states.RenewClaim(ctx, "alice", "m1", until, until.Add(time.Minute)))
		require.ErrorIs(t, states.SaveClaimed(ctx, held), repository.ErrLeaseLost, "it names the old end")

		late := until.Add(2 * time.Minute)
		require.True(t, claim("m2", late), "a claim that ran out can be taken")
		require.ErrorIs(t, states.RenewClaim(ctx, "alice", "m1", until.Add(time.Minute), late), repository.ErrLeaseLost)
		require.NoError(t, states.ReleaseClaim(ctx, "alice", "m1", until.Add(time.Minute)))
		require.False(t, claim("m3", late), "m1 cannot release the claim of m2")
		require.NoError(t, states.ReleaseClaim(ctx, "alice", "m2", late.Add(time.Minute)))
		require.True(t, claim("m3", late), "a released one can be taken at once")

		current, err := states.Get(ctx, "alice")
		require.NoError(t, err)
		stale := *current
		require.NoError(t, states.Save(ctx, current), "Start saves without a claim")
		err = states.SaveClaimed(ctx, &stale)
		require.ErrorIs(t, err, repository.ErrConflict)
		require.NotErrorIs(t, err, repository.ErrLeaseLost, "the claim holds, only the version moved")
	})
}

func (s *Suite) TestLLMUsageReserveStopsAtQuota() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		day := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
		const quota, workers = 5, 25

		var granted int32
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := e.repos.LLMUsage.Reserve(ctx, "alice", day, quota)
				assert.NoError(t, err)
				if ok {
					atomic.AddInt32(&granted, 1)
				}
			}()
		}
		wg.Wait()
		require.EqualValues(t, quota, granted, "concurrent reserves never exceed the quota")

		ok, err := e.repos.LLMUsage.Reserve(ctx, "alice", day, quota)
		require.NoError(t, err)
		require.False(t, ok)

		ok, err = e.repos.LLMUsage.Reserve(ctx, "alice", day.AddDate(0, 0, 1), quota)
		require.NoError(t, err)
		require.True(t, ok, "a new day starts afresh")
		ok, err = e.repos.LLMUsage.Reserve(ctx, "bob", day, quota)
		require.NoError(t, err)
		require.True(t, ok, "quotas are per user")
		ok, err = e.repos.LLMUsage.Reserve(ctx, "carol", day, 0)
		require.NoError(t, err)
		require.False(t, ok, "no quota, no calls")
	})
}

func (s *Suite) TestConversationUpsert() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		c := &models.Conversation{UserID: "alice", Channel: "chat", Status: models.ConversationActive}
		require.NoError(t, e.repos.Conversation.Upsert(ctx, c))
		require.NotEmpty(t, c.GetID())

		until := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
		require.NoError(t, e.repos.Conversation.SetStatus(ctx, "alice", models.ConversationStopped, &until))
		require.NoError(t, e.repos.Conversation.SetChannel(ctx, "alice", "sms"))

		again := &models.Conversation{UserID: "alice", Channel: "whatsapp", Status: models.ConversationActive}
		require.NoError(t, e.repos.Conversation.Upsert(ctx, again))
		require.Equal(t, c.GetID(), again.GetID(), "one conversation per user")
		require.Equal(t, "whatsapp", again.Channel, "upsert records the latest channel")
		require.Equal(t, models.ConversationStopped, again.Status, "upsert does not reactivate")
		require.NotNil(t, again.PausedUntil)
		require.WithinDuration(t, until, *again.PausedUntil, time.Second)

		require.ErrorIs(t, e.repos.Conversation.SetChannel(ctx, "nobody", "chat"), gorm.ErrRecordNotFound)
	})
}

func (s *Suite) TestMarkStatusIsConditional() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		turns := e.repos.Turn
		status := func(id string) string {
			got, _, err := turns.Insert(ctx, &models.Turn{MessageID: id, UserID: "alice", LeasedUntil: leased})
			require.NoError(t, err)
			return got.Status
		}
		for _, id := range []string{"recv", "appl", "repl", "drop"} {
			_, _, err := turns.Insert(ctx, &models.Turn{MessageID: id, UserID: "alice", LeasedUntil: leased})
			require.NoError(t, err)
		}
		require.NoError(t, turns.MarkApplied(ctx, "appl", leased, "i", "r", "t"))
		require.NoError(t, turns.MarkStatus(ctx, "repl", models.TurnReplied))
		require.NoError(t, turns.MarkStatus(ctx, "drop", models.TurnDropped))

		require.ErrorIs(t, turns.MarkStatus(ctx, "repl", models.TurnDropped), repository.ErrConflict)
		require.ErrorIs(t, turns.MarkStatus(ctx, "repl", models.TurnReceived), repository.ErrConflict)
		require.ErrorIs(t, turns.MarkStatus(ctx, "drop", models.TurnReplied), repository.ErrConflict)
		require.ErrorIs(t, turns.MarkStatus(ctx, "appl", models.TurnDropped), repository.ErrConflict,
			"applied only moves to replied")
		require.ErrorIs(t, turns.MarkStatus(ctx, "appl", models.TurnReceived), repository.ErrConflict)
		require.ErrorIs(t, turns.MarkStatus(ctx, "missing", models.TurnDropped), repository.ErrConflict)

		require.Equal(t, models.TurnReplied, status("repl"))
		require.Equal(t, models.TurnDropped, status("drop"))
		require.Equal(t, models.TurnApplied, status("appl"))

		require.NoError(t, turns.MarkStatus(ctx, "appl", models.TurnReplied))
		require.NoError(t, turns.MarkStatus(ctx, "recv", models.TurnDeferred))
		require.Equal(t, models.TurnDeferred, status("recv"))
		require.NoError(t, turns.MarkStatus(ctx, "recv", models.TurnDropped), "deferred can still be dropped")
	})
}

// Ids made by two replicas in the same second sort either way; the database
// saw the turns in one order only.
func (s *Suite) TestTurnsAreOrderedByArrival() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		turns := e.repos.Turn
		first := &models.Turn{MessageID: "m1", UserID: "alice", LeasedUntil: leased}
		second := &models.Turn{MessageID: "m2", UserID: "alice", LeasedUntil: leased}
		first.ID = util.IDString()
		second.ID = first.ID[:len(first.ID)-4] + "0000" // the same second
		first.ID = first.ID[:len(first.ID)-4] + "vvvg"
		for _, turn := range []*models.Turn{first, second} {
			_, created, err := turns.Insert(ctx, turn)
			require.NoError(t, err)
			require.True(t, created)
		}
		require.Less(t, second.ID, first.ID)
		require.NoError(t, turns.MarkApplied(ctx, "m1", leased, "pause", "r", "t"))
		newer, err := turns.NewerApplied(ctx, second)
		require.NoError(t, err)
		require.False(t, newer, "m1 came first")
		n, err := turns.CountUpTo(ctx, second, time.Hour)
		require.NoError(t, err)
		require.EqualValues(t, 2, n)
	})
}

func (s *Suite) TestUpsertKeepsChannelWhenEmpty() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		require.NoError(t, e.repos.Conversation.Upsert(ctx,
			&models.Conversation{UserID: "alice", Channel: "sms", Status: models.ConversationActive}))

		again := &models.Conversation{UserID: "alice", Status: models.ConversationActive}
		require.NoError(t, e.repos.Conversation.Upsert(ctx, again))
		require.Equal(t, "sms", again.Channel, "an empty channel keeps the stored one")
	})
}

func (s *Suite) TestPlanAndLeaseBelongToTheHolder() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		turns := e.repos.Turn
		now := time.Now().UTC().Truncate(time.Microsecond)
		held := now.Add(time.Minute)
		_, _, err := turns.Insert(ctx, &models.Turn{MessageID: "m1", UserID: "alice", LeasedUntil: held})
		require.NoError(t, err)

		other := held.Add(time.Second)
		require.ErrorIs(t, turns.SavePlan(ctx, "m1", other, []byte(`{}`)), repository.ErrConflict)
		require.NoError(t, turns.SavePlan(ctx, "m1", held, []byte(`{"a":1}`)))
		turn, err := turns.Get(ctx, "m1")
		require.NoError(t, err)
		require.JSONEq(t, `{"a":1}`, string(turn.Plan))

		require.NoError(t, turns.ReleaseLease(ctx, "m1", other), "someone else's lease is left alone")
		ok, err := turns.TakeLease(ctx, "m1", now, time.Minute)
		require.NoError(t, err)
		require.False(t, ok)
		require.NoError(t, turns.ReleaseLease(ctx, "m1", held))
		ok, err = turns.TakeLease(ctx, "m1", now, time.Minute)
		require.NoError(t, err)
		require.True(t, ok, "a released turn can be taken at once")
	})
}

func (s *Suite) TestOnlyADeferredReplyEndsDeferred() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		turns := e.repos.Turn
		for _, id := range []string{"plain", "late"} {
			_, _, err := turns.Insert(ctx, &models.Turn{MessageID: id, UserID: "alice", LeasedUntil: leased})
			require.NoError(t, err)
		}
		require.NoError(t, turns.MarkApplied(ctx, "plain", leased, "status", "r1", "t"))
		require.NoError(t, turns.MarkApplied(ctx, "late", leased, models.TurnDeferred, "r2", "t"))
		require.ErrorIs(t, turns.MarkStatus(ctx, "plain", models.TurnDeferred), repository.ErrConflict)
		require.NoError(t, turns.MarkStatus(ctx, "late", models.TurnDeferred))
	})
}

func (s *Suite) TestSlowdownIsClaimedOncePerWindow() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		convs := e.repos.Conversation
		require.NoError(t, convs.Upsert(ctx, &models.Conversation{UserID: "alice"}))
		now := time.Now()
		claim := func(id string, at time.Time) bool {
			ok, err := convs.ClaimSlowdown(ctx, "alice", id, at, 10*time.Minute)
			require.NoError(t, err)
			return ok
		}
		require.True(t, claim("m1", now))
		require.True(t, claim("m1", now), "a redelivery of the same message keeps its claim")
		require.False(t, claim("m2", now.Add(time.Minute)))
		require.True(t, claim("m3", now.Add(11*time.Minute)))
	})
}

func (s *Suite) TestAcceptAndRejectReplayUnderTurnKey() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Book", "")
		require.NoError(t, err)
		_, err = e.coach.ProposeNextAction(ctx, "alice", goal.GetID(), "")
		require.NoError(t, err)

		at := time.Now().Add(300 * time.Millisecond).UTC().Truncate(time.Millisecond)
		first, err := e.coach.AcceptProposal(
			business.WithTurnKey(ctx, "t1", turnStart),
			"alice",
			goal.GetID(),
			"",
			0,
			&at,
		)
		require.NoError(t, err)
		time.Sleep(time.Until(at) + 10*time.Millisecond)
		again, err := e.coach.AcceptProposal(
			business.WithTurnKey(ctx, "t1", turnStart),
			"alice",
			goal.GetID(),
			"",
			0,
			&at,
		)
		require.NoError(t, err, "a replay succeeds even once the agreed time has passed")
		require.Equal(t, first, again)
		_, err = e.coach.AcceptProposal(business.WithTurnKey(ctx, "t2", turnStart), "alice", goal.GetID(), "", 0, &at)
		require.ErrorIs(t, err, business.ErrTimePassed)

		require.NoError(
			t,
			e.coach.RejectProposal(business.WithTurnKey(ctx, "t3", turnStart), "alice", goal.GetID(), "", ""),
		)
		require.NoError(
			t,
			e.coach.RejectProposal(business.WithTurnKey(ctx, "t3", turnStart), "alice", goal.GetID(), "", ""),
		)
		require.ErrorIs(
			t,
			e.coach.RejectProposal(business.WithTurnKey(ctx, "t4", turnStart), "alice", goal.GetID(), "", ""),
			business.ErrNoOpenProposal,
		)
	})
}

func (s *Suite) TestReviewReplaysWithoutLLM() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		goal, err := e.goals.CreateGoal(ctx, "alice", "Book", "")
		require.NoError(t, err)
		submit := func() *business.ReviewImprovement {
			got, submitErr := e.review.SubmitReview(business.WithTurnKey(ctx, "t1", turnStart), "alice", goal.GetID(),
				&business.ReviewAnswers{WhatToChange: "mornings", Confidence: 3})
			require.NoError(t, submitErr)
			return got
		}
		first := submit()
		calls := e.llm.calls
		require.Equal(t, first, submit())
		require.Equal(t, calls, e.llm.calls, "the stored improvement is returned")
	})
}
