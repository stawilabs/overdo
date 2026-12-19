package conversation_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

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
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

const (
	welcomeText    = "Hi! I'm Overdo. What's one goal you want real progress on?"
	askTimezoneTxt = " Where are you? I'll keep reminders to your daytime."
)

// recordingMessenger records sends and can fail the first n of them.
type recordingMessenger struct {
	mu       sync.Mutex
	failures int
	failure  error // what a failure is; unavailable when nil
	sent     []sentMessage
}

type sentMessage struct {
	userID, channel, id, parent, text string

	// template and vars are set instead of text for a check-in.
	template string
	vars     map[string]string
}

func (m *recordingMessenger) Send(_ context.Context, userID, channel, messageID, parentID, text string) error {
	return m.record(sentMessage{userID: userID, channel: channel, id: messageID, parent: parentID, text: text})
}

func (m *recordingMessenger) SendTemplate(
	_ context.Context, userID, channel, messageID, template string, vars map[string]string,
) error {
	return m.record(sentMessage{userID: userID, channel: channel, id: messageID, template: template, vars: vars})
}

func (m *recordingMessenger) record(sent sentMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, sent)
	if m.failures > 0 {
		m.failures--
		if m.failure != nil {
			return m.failure
		}
		return errors.New("notification unavailable")
	}
	return nil
}

func (m *recordingMessenger) Sent() []sentMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]sentMessage(nil), m.sent...)
}

type startEnv struct {
	repos     *repository.Repositories
	prefs     *business.PreferencesService
	messenger *recordingMessenger
	starter   *conversation.Starter
}

type StartSuite struct {
	frametests.FrameBaseTestSuite
}

func TestStart(t *testing.T) {
	suite.Run(t, new(StartSuite))
}

func (s *StartSuite) SetupSuite() {
	s.InitResourceFunc = func(_ context.Context) []definition.TestResource {
		return []definition.TestResource{testpostgres.NewWithOpts("overdo_test", definition.WithUserName("overdo"))}
	}
	s.FrameBaseTestSuite.SetupSuite()
}

// run gives each test its own migrated database.
func (s *StartSuite) run(fn func(t *testing.T, ctx context.Context, e *startEnv)) {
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
		prefs := business.NewPreferencesService(repos.UserPreferences)
		messenger := &recordingMessenger{}
		fn(t, ctx, &startEnv{
			repos:     repos,
			prefs:     prefs,
			messenger: messenger,
			starter: conversation.NewStarter(
				repos.Conversation, conversation.NewPlanner(conversation.PlannerDeps{
					Goals: repos.Goal, Events: repos.Event, Preferences: repos.UserPreferences,
					Checkins: repos.Checkin, Pending: repos.PendingPlan, Queue: &recordingQueue{},
				}), repos.State, prefs, messenger, testRoutes, "chat"),
		})
	})
}

func (s *StartSuite) TestStartIsIdempotent() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		require.NoError(t, e.starter.Start(ctx, "alice", "Africa/Nairobi", "chat"))
		require.NoError(t, e.starter.Start(ctx, "alice", "Africa/Nairobi", "chat"))

		sent := e.messenger.Sent()
		require.Len(t, sent, 1, "the second start sends nothing")
		first := sent[0]
		require.Equal(t, welcomeText, first.text, "known timezone: no question")
		require.Equal(t, "alice", first.userID)
		require.Equal(t, "chat", first.channel)

		conv, err := e.repos.Conversation.Get(ctx, "alice")
		require.NoError(t, err)
		require.Equal(t, first.id, conv.WelcomeMessageID)
		require.Equal(t, "chat", conv.Channel)

		prefs, err := e.prefs.GetOrCreate(ctx, "alice")
		require.NoError(t, err)
		require.Equal(t, "Africa/Nairobi", prefs.Timezone)

		_, stateErr := e.repos.State.Get(ctx, "alice")
		require.Error(t, stateErr, "nothing is awaited when the timezone is known")
	})
}

func (s *StartSuite) TestStartWithoutTimezoneAsks() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		require.NoError(t, e.starter.Start(ctx, "bob", "", ""))

		sent := e.messenger.Sent()
		require.Len(t, sent, 1)
		require.Equal(t, welcomeText+askTimezoneTxt, sent[0].text)
		require.Equal(t, "chat", sent[0].channel, "channel defaults to chat")

		state, err := e.repos.State.Get(ctx, "bob")
		require.NoError(t, err)
		require.Equal(t, "timezone", state.Awaiting)
	})
}

func (s *StartSuite) TestInvalidOrUnwantedTimezoneIsIgnored() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		require.NoError(t, e.starter.Start(ctx, "carol", "Mars/Olympus", "chat"))
		prefs, err := e.prefs.GetOrCreate(ctx, "carol")
		require.NoError(t, err)
		require.Equal(t, "UTC", prefs.Timezone, "an invalid timezone is not saved")
		require.Equal(t, welcomeText+askTimezoneTxt, e.messenger.Sent()[0].text)

		// A timezone the person already set is not overwritten.
		_, err = e.prefs.Update(ctx, "dave", &business.PreferencesUpdate{Timezone: "Europe/Paris"})
		require.NoError(t, err)
		require.NoError(t, e.starter.Start(ctx, "dave", "Asia/Tokyo", "chat"))
		prefs, err = e.prefs.GetOrCreate(ctx, "dave")
		require.NoError(t, err)
		require.Equal(t, "Europe/Paris", prefs.Timezone)
	})
}

func (s *StartSuite) TestFailedSendIsRetriedWithSameID() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		e.messenger.failures = 1
		require.Error(t, e.starter.Start(ctx, "erin", "UTC", "chat"))
		require.NoError(t, e.starter.Start(ctx, "erin", "UTC", "chat"))

		sent := e.messenger.Sent()
		require.Len(t, sent, 2)
		require.Equal(t, sent[0].id, sent[1].id)
		conv, err := e.repos.Conversation.Get(ctx, "erin")
		require.NoError(t, err)
		require.Equal(t, sent[0].id, conv.WelcomeMessageID, "the id was stored before the first send")
		require.NotNil(t, conv.WelcomeSentAt)

		require.NoError(t, e.starter.Start(ctx, "erin", "UTC", "chat"))
		require.Len(t, e.messenger.Sent(), 2, "once delivered, no more sends")
	})
}

func (s *StartSuite) TestRefusedWelcomeIsNotMarkedSent() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		e.messenger.failures, e.messenger.failure = 1, conversation.ErrRefused
		require.ErrorIs(t, e.starter.Start(ctx, "erin", "UTC", "chat"), conversation.ErrRefused)
		conv, err := e.repos.Conversation.Get(ctx, "erin")
		require.NoError(t, err)
		require.Nil(t, conv.WelcomeSentAt)
	})
}

func (s *StartSuite) TestConcurrentFirstStartsStoreOneID() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		const n = 8
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := range n {
			wg.Go(func() { errs[i] = e.starter.Start(ctx, "frank", "UTC", "chat") })
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}

		conv, err := e.repos.Conversation.Get(ctx, "frank")
		require.NoError(t, err)
		require.NotEmpty(t, conv.WelcomeMessageID)
		require.NotEmpty(t, e.messenger.Sent())
		for _, m := range e.messenger.Sent() {
			require.Equal(t, conv.WelcomeMessageID, m.id)
		}
	})
}

func (s *StartSuite) TestUnknownChannelFallsBackToDefault() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		require.NoError(t, e.starter.Start(ctx, "gina", "UTC", "carrier-pigeon"))
		conv, err := e.repos.Conversation.Get(ctx, "gina")
		require.NoError(t, err)
		require.Equal(t, "chat", conv.Channel)
		require.NoError(t, e.starter.Start(ctx, "gina", "UTC", "sms"))
		conv, err = e.repos.Conversation.Get(ctx, "gina")
		require.NoError(t, err)
		require.Equal(t, "sms", conv.Channel)
	})
}

func (s *StartSuite) TestRepeatStartDoesNotReaskOrReawait() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		require.NoError(t, e.starter.Start(ctx, "hana", "", "chat"))
		state, err := e.repos.State.Get(ctx, "hana")
		require.NoError(t, err)
		state.Awaiting = "accept"
		require.NoError(t, e.repos.State.Save(ctx, state))

		require.NoError(t, e.starter.Start(ctx, "hana", "", "chat"))
		require.Len(t, e.messenger.Sent(), 1)
		state, err = e.repos.State.Get(ctx, "hana")
		require.NoError(t, err)
		require.Equal(t, "accept", state.Awaiting)
	})
}

func (s *StartSuite) TestRepeatStartKeepsPendingTimezoneQuestion() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		awaiting := func() string {
			state, err := e.repos.State.Get(ctx, "kim")
			require.NoError(t, err)
			return state.Awaiting
		}

		require.NoError(t, e.starter.Start(ctx, "kim", "", "chat"))
		require.Equal(t, "timezone", awaiting())

		require.NoError(t, e.starter.Start(ctx, "kim", "", "chat"))
		require.Equal(t, "timezone", awaiting(), "the question is still open")
		require.Len(t, e.messenger.Sent(), 1, "nothing more is sent")

		require.NoError(t, e.starter.Start(ctx, "kim", "Africa/Nairobi", "chat"))
		require.Empty(t, awaiting(), "a known timezone answers the question")
		require.Len(t, e.messenger.Sent(), 1)

		require.NoError(t, e.starter.Start(ctx, "kim", "", "chat"))
		require.Empty(t, awaiting(), "an answered question does not come back")
	})
}

func (s *StartSuite) TestChosenUTCIsNotOverwritten() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		require.NoError(t, e.starter.Start(ctx, "ivy", "UTC", "chat"))
		conv, err := e.repos.Conversation.Get(ctx, "ivy")
		require.NoError(t, err)
		require.True(t, conv.TimezoneSet)

		require.NoError(t, e.starter.Start(ctx, "ivy", "Asia/Tokyo", "chat"))
		prefs, err := e.prefs.GetOrCreate(ctx, "ivy")
		require.NoError(t, err)
		require.Equal(t, "UTC", prefs.Timezone)

		// set_timezone (a later task) marks the zone chosen through the repository.
		require.NoError(t, e.starter.Start(ctx, "jo", "", "chat"))
		require.NoError(t, e.repos.Conversation.MarkTimezoneSet(ctx, "jo"))
		require.NoError(t, e.starter.Start(ctx, "jo", "Asia/Tokyo", "chat"))
		prefs, err = e.prefs.GetOrCreate(ctx, "jo")
		require.NoError(t, err)
		require.Equal(t, "UTC", prefs.Timezone)
	})
}

func (s *StartSuite) TestClaimWelcomeForMissingConversationIsNotFound() {
	s.run(func(t *testing.T, ctx context.Context, e *startEnv) {
		_, err := e.repos.Conversation.ClaimWelcomeMessageID(ctx, "nobody", util.IDString())
		require.True(t, repository.IsNotFound(err), "got %v", err)
	})
}

// blockedQueue is a broker that cannot be reached: publishing waits a second. It notes how many messages had gone out when planning began.
type blockedQueue struct {
	messenger *recordingMessenger
	once      sync.Once
	sent      int
}

func (q *blockedQueue) Publish(ctx context.Context, _ string, _ any, _ ...map[string]string) error {
	q.once.Do(func() { q.sent = len(q.messenger.Sent()) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Second):
		return errors.New("broker down")
	}
}

// With the broker down, someone who has many goals still gets an answer at once,
// and planning gives up after a few seconds. Maintenance does the rest.
func (s *InboundSuite) TestAnswerComesBeforePlanning() {
	s.run(func(t *testing.T, e *inboundEnv) {
		const goals = 20
		e.now = time.Now()
		unobserved := business.NewGoalService(e.repos.Goal, e.repos.Event)
		for _, user := range []string{"alice", "bob"} {
			for i := range goals {
				_, err := unobserved.CreateGoal(e.as(user, tenantID, partitionID), user, fmt.Sprintf("Goal %d", i), "")
				require.NoError(t, err)
			}
		}
		open := func(user string, do func(*conversation.Planner) error) {
			t.Helper()
			broker := &blockedQueue{messenger: e.messenger}
			planner := conversation.NewPlanner(conversation.PlannerDeps{
				Goals: e.repos.Goal, Events: e.repos.Event, Preferences: e.repos.UserPreferences,
				Checkins: e.repos.Checkin, Pending: e.repos.PendingPlan, Queue: broker,
			})
			before, began := len(e.messenger.Sent()), time.Now()
			require.NoError(t, do(planner))
			require.Less(t, time.Since(began), 10*time.Second)
			require.Equal(t, before+1, broker.sent, "the answer went out first")

			conv, err := e.repos.Conversation.Get(e.ctx, user)
			require.NoError(t, err)
			require.NotNil(t, conv.CheckinsPlannedAt, "the rest is maintenance's, not the next message's")
		}
		open("alice", func(planner *conversation.Planner) error {
			prefs := business.NewPreferencesService(
				repository.NewObservedPreferencesRepository(e.repos.UserPreferences, planner))
			return conversation.NewStarter(e.repos.Conversation, planner, e.repos.State, prefs, e.messenger,
				testRoutes, "chat").Start(e.rest(), "alice", "Africa/Nairobi", "chat")
		})
		open("bob", func(planner *conversation.Planner) error {
			deps := e.deps
			deps.Planner = planner
			return conversation.NewInboundHandler(deps).Handle(e.ctx, headers(), body(t, message("m1", "bob", "help")))
		})

		left, err := e.repos.PendingPlan.Oldest(e.ctx, time.Now().Add(time.Minute), 100)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(left), 2*goals-4, "what was not planned is marked")
		e.age(&models.PendingPlan{}, "pending_at", time.Now().Add(-11*time.Minute))
		e.maintain()
		var planned int64
		require.NoError(t, e.db.DB(e.ctx, true).Model(&models.Checkin{}).Distinct("goal_id").Count(&planned).Error)
		require.EqualValues(t, 2*goals, planned)
	})
}

// A goal that cannot be planned does not make every message go over all goals.
func (s *InboundSuite) TestFailingGoalIsLeftToMaintenance() {
	s.run(func(t *testing.T, e *inboundEnv) {
		unobserved := business.NewGoalService(e.repos.Goal, e.repos.Event)
		for _, title := range []string{"Run", "Swim"} {
			_, err := unobserved.CreateGoal(e.rest(), "alice", title, "")
			require.NoError(t, err)
		}
		e.fail.next("schedule")
		require.NoError(t, e.starter.Start(e.rest(), "alice", "", "chat"))

		conv, err := e.repos.Conversation.Get(e.ctx, "alice")
		require.NoError(t, err)
		require.NotNil(t, conv.CheckinsPlannedAt)
		left, err := e.repos.PendingPlan.Oldest(e.ctx, time.Now().Add(time.Minute), 10)
		require.NoError(t, err)
		require.Len(t, left, 1)
	})
}
