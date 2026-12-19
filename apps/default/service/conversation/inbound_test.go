package conversation_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	commonv1 "buf.build/gen/go/antinvestor/common/protocolbuffers/go/common/v1"
	notificationv1 "buf.build/gen/go/antinvestor/notification/protocolbuffers/go/notification/v1"
	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testnats"
	"github.com/pitabwire/frame/v3/frametests/deps/testpostgres"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/frame/v3/tenancy"
	"github.com/pitabwire/frame/v3/workerpool"
	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"google.golang.org/protobuf/proto"

	appconfig "stawi.org/overdo/apps/default/config"
	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

const (
	tenantID    = "tenant-a"
	partitionID = "partition-a"

	deferredText = "I couldn't think that through just now — try again in a minute."
	slowDownText = "You're sending a lot — give me a moment."
)

// scriptedCoach stands in for the model; everything else is real.
type scriptedCoach struct {
	mu        sync.Mutex
	interpret func(ctx context.Context, in *business.InterpretInput) (*business.Intent, error)
	inputs    []*business.InterpretInput
	steps     []string // what it proposes, in order; the last one repeats
	proposals int
	undone    string // the undone step the last proposal was asked for with
	down      bool
	// proposing, when set, runs in every ProposeNextAction before it answers.
	proposing func()
}

var errModelDown = errors.New("model down: secret upstream detail")

func (c *scriptedCoach) Interpret(
	ctx context.Context, in *business.InterpretInput,
) (*business.Intent, error) {
	c.mu.Lock()
	c.inputs = append(c.inputs, in)
	interpret, down := c.interpret, c.down
	c.mu.Unlock()
	if down {
		return nil, errModelDown
	}
	if interpret == nil {
		interpret = plainAnswers
	}
	out, err := interpret(ctx, in)
	if err != nil {
		return nil, err
	}
	if out.Confidence == 0 {
		out.Confidence = 1
	}
	return out.Normalize(in.Goals, in.Now), nil
}

// plainAnswers reads a bare yes or no, for tests that script nothing else.
func plainAnswers(_ context.Context, in *business.InterpretInput) (*business.Intent, error) {
	kind := map[string]string{"yes": "accept", "no": "reject"}[in.Text]
	return &business.Intent{Kind: kind}, nil
}

func (c *scriptedCoach) ProposeNextAction(
	_ context.Context, in *business.CoachInput,
) (*business.TaskProposal, error) {
	c.mu.Lock()
	c.undone = in.UndoneStep
	proposing := c.proposing
	c.mu.Unlock()
	if proposing != nil {
		proposing()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down {
		return nil, errModelDown
	}
	action := "Do the next thing"
	if len(c.steps) > 0 {
		action = c.steps[min(c.proposals, len(c.steps)-1)]
	}
	c.proposals++
	return &business.TaskProposal{NextAction: action, EstimatedMinutes: 45, Rationale: "It unlocks the rest"}, nil
}

func (c *scriptedCoach) GenerateEncouragement(context.Context, *business.CoachInput) (string, error) {
	if c.down {
		return "", errModelDown
	}
	return "Two sessions in a row. That counts.", nil
}

func (c *scriptedCoach) ReviewAndImprove(
	context.Context, *business.CoachInput, *business.ReviewAnswers,
) (*business.ReviewImprovement, error) {
	if c.down {
		return nil, errModelDown
	}
	return &business.ReviewImprovement{
		ProcessChange: "Work in the morning", NextAction: "Write 200 words", EstimatedMinutes: 30,
	}, nil
}

func (c *scriptedCoach) Inputs() []*business.InterpretInput {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*business.InterpretInput(nil), c.inputs...)
}

// answers makes the coach understand each text as the given intent.
func (c *scriptedCoach) answers(byText map[string]business.Intent) {
	c.interpret = func(_ context.Context, in *business.InterpretInput) (*business.Intent, error) {
		intent, ok := byText[in.Text]
		if !ok {
			return nil, fmt.Errorf("unscripted message %q", in.Text)
		}
		return &intent, nil
	}
}

// failOnce fails the next call of the named operation.
type failOnce struct {
	mu  sync.Mutex
	ops map[string]int
	// busy, when set, makes the person look claimed to the messages it names.
	busy func(messageID string) bool
	// before, when set, runs once, just before the next write it is asked about.
	before func()
}

var errDatabase = errors.New("database connection lost")

func (f *failOnce) next(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = map[string]int{op: 1}
}

// nth fails the nth call of op from now.
func (f *failOnce) nth(op string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = map[string]int{op: n}
}

func (f *failOnce) check(op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ops[op] == 0 {
		return nil
	}
	f.ops[op]--
	if f.ops[op] == 0 {
		return errDatabase
	}
	return nil
}

type flakyEvents struct {
	repository.EventRepository
	fail *failOnce
}

func (r flakyEvents) Append(ctx context.Context, e *models.Event) error {
	if err := r.fail.check("append " + e.Type); err != nil {
		return err
	}
	return r.EventRepository.Append(ctx, e)
}

func (r flakyEvents) AppendPending(ctx context.Context, e *models.Event) error {
	if err := r.fail.check("append " + e.Type); err != nil {
		return err
	}
	return r.EventRepository.AppendPending(ctx, e)
}

type flakyTurns struct {
	repository.TurnRepository
	fail *failOnce
}

func (r flakyTurns) Get(ctx context.Context, id string) (*models.Turn, error) {
	if err := r.fail.check("get turn"); err != nil {
		return nil, err
	}
	return r.TurnRepository.Get(ctx, id)
}

func (r flakyTurns) SavePlan(ctx context.Context, id string, until time.Time, plan []byte) error {
	if err := r.fail.check("save plan"); err != nil {
		return err
	}
	return r.TurnRepository.SavePlan(ctx, id, until, plan)
}

func (r flakyTurns) MarkApplied(
	ctx context.Context, id string, until time.Time, intent, replyID, text string,
) error {
	if err := r.fail.check("mark applied"); err != nil {
		return err
	}
	return r.TurnRepository.MarkApplied(ctx, id, until, intent, replyID, text)
}

func (r flakyTurns) MarkStatus(ctx context.Context, id, status string) error {
	if err := r.fail.check("mark status"); err != nil {
		return err
	}
	return r.TurnRepository.MarkStatus(ctx, id, status)
}

type flakyStates struct {
	repository.StateRepository
	fail *failOnce
}

func (r flakyStates) Claim(ctx context.Context, userID, id string, now, until time.Time) (bool, error) {
	if r.fail.busy != nil && r.fail.busy(id) {
		return false, nil
	}
	return r.StateRepository.Claim(ctx, userID, id, now, until)
}

func (r flakyStates) SaveClaimed(ctx context.Context, s *models.ConversationState) error {
	if err := r.fail.check("save state"); err != nil {
		return err
	}
	return r.StateRepository.SaveClaimed(ctx, s)
}

func (r flakyStates) RenewClaim(ctx context.Context, userID, id string, from, until time.Time) error {
	if err := r.fail.check("renew"); err != nil {
		return err
	}
	return r.StateRepository.RenewClaim(ctx, userID, id, from, until)
}

// startStates fails the saves of what is not a reply.
type startStates struct {
	repository.StateRepository
	fail *failOnce
}

func (r startStates) Save(ctx context.Context, s *models.ConversationState) error {
	if err := r.fail.check("save check-in"); err != nil {
		return err
	}
	return r.StateRepository.Save(ctx, s)
}

type flakyConversations struct {
	repository.ConversationRepository
	fail *failOnce
}

func (r flakyConversations) SetStatus(ctx context.Context, userID, status string, until *time.Time) error {
	if err := r.fail.check("set status"); err != nil {
		return err
	}
	return r.ConversationRepository.SetStatus(ctx, userID, status, until)
}

type flakyCheckins struct {
	repository.CheckinRepository
	fail *failOnce
}

func (r flakyCheckins) Schedule(
	ctx context.Context, c *models.Checkin, messageID string,
) (*models.Checkin, error) {
	if meanwhile := r.fail.before; meanwhile != nil {
		r.fail.before = nil
		meanwhile()
	}
	if err := r.fail.check("schedule"); err != nil {
		return nil, err
	}
	return r.CheckinRepository.Schedule(ctx, c, messageID)
}

func (r flakyCheckins) ClaimMessageID(
	ctx context.Context, id string, version uint, messageID string,
) (string, error) {
	if err := r.fail.check("claim message"); err != nil {
		return "", err
	}
	return r.CheckinRepository.ClaimMessageID(ctx, id, version, messageID)
}

func (r flakyCheckins) MarkSent(ctx context.Context, id string, version uint, messageID string) (bool, error) {
	if err := r.fail.check("mark sent"); err != nil {
		return false, err
	}
	return r.CheckinRepository.MarkSent(ctx, id, version, messageID)
}

func (r flakyCheckins) CancelVersion(ctx context.Context, id string, version uint) error {
	if err := r.fail.check("cancel"); err != nil {
		return err
	}
	return r.CheckinRepository.CancelVersion(ctx, id, version)
}

// recordingQueue records what is published instead of queueing it.
type recordingQueue struct {
	mu   sync.Mutex
	sent []conversation.CheckinTimer
	down bool
}

func (q *recordingQueue) Publish(_ context.Context, ref string, payload any, _ ...map[string]string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ref != "overdo.checkins.ingest" {
		return fmt.Errorf("unexpected queue %q", ref)
	}
	if q.down {
		return errors.New("broker down")
	}
	q.sent = append(q.sent, payload.(conversation.CheckinTimer))
	return nil
}

// of returns what was published for one check-in.
func (q *recordingQueue) of(id string) []conversation.CheckinTimer {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []conversation.CheckinTimer
	for _, m := range q.sent {
		if m.CheckinID == id {
			out = append(out, m)
		}
	}
	return out
}

type inboundEnv struct {
	db        pool.Pool
	workers   workerpool.Manager
	t         *testing.T
	ctx       context.Context // the queue's context: no claims
	repos     *repository.Repositories
	goals     *business.GoalService
	coach     *business.CoachService
	prefs     *business.PreferencesService
	llm       *scriptedCoach
	messenger *recordingMessenger
	starter   *conversation.Starter
	fail      *failOnce
	queue     *recordingQueue
	planner   *conversation.Planner
	events    repository.EventRepository // as the services see it
	deps      conversation.InboundDeps
	firer     *conversation.Firer
	handler   queue.SubscribeWorker
	now       time.Time
	sent      int
}

// as returns a context in which a token of userID's was presented over REST.
func (e *inboundEnv) as(userID, tenant, partition string) context.Context {
	claims := &security.AuthenticationClaims{TenantID: tenant, PartitionID: partition, ProfileID: userID}
	return claims.ClaimsToContext(e.ctx)
}

func (e *inboundEnv) rest() context.Context { return e.as("alice", tenantID, partitionID) }

func headers() map[string]string {
	return map[string]string{
		"X-TENANT_ID": tenantID, "X-PARTITION_ID": partitionID, "X-ROUTE_ID": "overdo-in",
		// The publisher's own claims: the notification service, not the person.
		"sub": "service-notification", "tenant_id": "tenant-platform", "partition_id": "partition-platform",
	}
}

func message(id, userID, text string) *notificationv1.Notification {
	return &notificationv1.Notification{
		Id: id, Type: "chat", Data: text, Source: &commonv1.ContactLink{ProfileId: userID},
	}
}

func body(t *testing.T, n *notificationv1.Notification) []byte {
	t.Helper()
	raw, err := proto.Marshal(n)
	require.NoError(t, err)
	return raw
}

func (e *inboundEnv) deliver(id, userID, text string) error {
	e.t.Helper()
	return e.handler.Handle(e.ctx, headers(), body(e.t, message(id, userID, text)))
}

// say delivers a new message and returns the one reply it gets.
func (e *inboundEnv) say(userID, text string) string {
	e.t.Helper()
	e.sent++
	before := len(e.messenger.Sent())
	require.NoError(e.t, e.deliver(fmt.Sprintf("auto-%d", e.sent), userID, text))
	sent := e.messenger.Sent()
	require.Len(e.t, sent, before+1, "one message, one reply")
	return sent[before].text
}

func (e *inboundEnv) turn(id string) *models.Turn {
	e.t.Helper()
	turn, err := e.repos.Turn.Get(e.ctx, id)
	require.NoError(e.t, err)
	return turn
}

func (e *inboundEnv) state() *models.ConversationState {
	e.t.Helper()
	s, err := e.repos.State.Get(e.ctx, "alice")
	require.NoError(e.t, err)
	return s
}

func (e *inboundEnv) goal(title string) *models.Goal {
	e.t.Helper()
	g, err := e.goals.CreateGoal(e.rest(), "alice", title, "")
	require.NoError(e.t, err)
	return g
}

func (e *inboundEnv) countEvents(goalID string) map[string]int {
	e.t.Helper()
	events, err := e.repos.Event.ListAllByGoal(e.ctx, goalID)
	require.NoError(e.t, err)
	n := map[string]int{}
	for _, ev := range events {
		n[ev.Type]++
	}
	return n
}

func (e *inboundEnv) onlyGoal() *models.Goal {
	e.t.Helper()
	goals, err := e.goals.ListGoals(e.rest(), "alice", "")
	require.NoError(e.t, err)
	require.Len(e.t, goals, 1)
	return goals[0]
}

type InboundSuite struct {
	frametests.FrameBaseTestSuite
}

func TestInbound(t *testing.T) {
	suite.Run(t, new(InboundSuite))
}

func (s *InboundSuite) SetupSuite() {
	s.InitResourceFunc = func(_ context.Context) []definition.TestResource {
		return []definition.TestResource{
			testpostgres.NewWithOpts("overdo_test", definition.WithUserName("overdo")), testnats.New(),
		}
	}
	s.FrameBaseTestSuite.SetupSuite()
}

// nextTuesdayNoon is a future working day, so offered times are predictable
// ("today 12:15") and still ahead of the real clock.
func nextTuesdayNoon(t *testing.T) time.Time {
	t.Helper()
	nairobi, err := time.LoadLocation("Africa/Nairobi")
	require.NoError(t, err)
	now := time.Now().In(nairobi)
	days := (int(time.Tuesday)-int(now.Weekday())+7)%7 + 7
	return time.Date(now.Year(), now.Month(), now.Day()+days, 12, 0, 0, 0, nairobi)
}

// run gives each test its own migrated database and an inbound handler on it.
func (s *InboundSuite) run(fn func(t *testing.T, e *inboundEnv)) {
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
		e := &inboundEnv{
			db: dbPool, workers: svc.WorkManager(),
			t: t, ctx: ctx, repos: repos, llm: &scriptedCoach{}, messenger: &recordingMessenger{},
			fail: &failOnce{}, now: nextTuesdayNoon(t), queue: &recordingQueue{},
		}
		e.planner = conversation.NewPlanner(conversation.PlannerDeps{
			Goals: repos.Goal, Events: repos.Event, Preferences: repos.UserPreferences,
			Checkins: flakyCheckins{repos.Checkin, e.fail}, Pending: repos.PendingPlan, Queue: e.queue,
			Now: func() time.Time { return e.now },
		})
		events := repository.NewObservedEventRepository(flakyEvents{repos.Event, e.fail}, e.planner)
		e.events = events
		e.goals = business.NewGoalService(repos.Goal, events)
		e.coach = business.NewCoachService(events, repos.Goal, repos.LLMUsage, e.llm, nil, 0)
		e.prefs = business.NewPreferencesService(
			repository.NewObservedPreferencesRepository(repos.UserPreferences, e.planner))
		e.starter = conversation.NewStarter(
			repos.Conversation, e.planner, repos.State, e.prefs, e.messenger, testRoutes, "chat")
		e.deps = conversation.InboundDeps{
			Conversations: flakyConversations{repos.Conversation, e.fail},
			Turns:         flakyTurns{repos.Turn, e.fail},
			States:        flakyStates{repos.State, e.fail},
			Usage:         repos.LLMUsage,
			Goals:         e.goals, Coach: e.coach, Preferences: e.prefs,
			Reviews:     business.NewReviewService(events, repos.Goal, repos.LLMUsage, e.llm, 0),
			Interpreter: e.llm, Messenger: e.messenger, Planner: e.planner,
			Routes: testRoutes, DefaultChannel: "chat", Partitions: []string{tenantID + "/" + partitionID},
			InboundLimit: 100, InboundWindow: 10 * time.Minute,
			RetryFor: time.Nanosecond, // a failure is final for its delivery, like a crash
			Now:      func() time.Time { return e.now },
		}
		e.handler = conversation.NewInboundHandler(e.deps)
		e.firer = conversation.NewFirer(conversation.FirerDeps{
			Planner: e.planner, Goals: e.goals, Conversations: repos.Conversation,
			States: startStates{repos.State, e.fail}, Usage: repos.LLMUsage, Messenger: e.messenger,
		})
		fn(t, e)
	})
}

// start opens alice's conversation from an app in Nairobi.
func (e *inboundEnv) start() {
	e.t.Helper()
	require.NoError(e.t, e.starter.Start(e.rest(), "alice", "Africa/Nairobi", "chat"))
}

func (s *InboundSuite) TestConversationHappyPath() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.llm.steps = []string{"Outline chapter 2.", "Draft section 2.1"}
		e.llm.answers(map[string]business.Intent{
			"Finish my thesis by March": {
				Kind:        "create_goal",
				Title:       "Finish my thesis",
				Description: "by March",
			},
			"done 50, outline drafted": {
				Kind:      "log_session",
				Minutes:   50,
				Completed: true,
				Text:      "outline drafted",
			},
			"pause the thesis until Monday exams": {
				Kind:    "pause",
				GoalRef: "Finish my thesis",
				Until:   new(e.now.AddDate(0, 0, 6)),
			},
		})
		e.start()

		transcript := []string{"Overdo   " + e.messenger.Sent()[0].text}
		talk := func(text string) string {
			reply := e.say("alice", text)
			transcript = append(transcript, "You      "+text,
				"Overdo   "+strings.ReplaceAll(reply, "\n", "\n         "))
			return reply
		}

		require.Equal(t, "Let's start small: outline chapter 2, about 45 min.\nToday 12:15 works — shall I hold it?",
			talk("Finish my thesis by March"))
		goal := e.onlyGoal()
		require.Equal(t, "Finish my thesis", goal.Title)
		require.Equal(t, tenantID, goal.TenantID)
		require.Equal(t, partitionID, goal.PartitionID)
		offered := e.state().OfferedAt
		require.NotNil(t, offered)

		require.Equal(
			t,
			"Great, it's a plan for today 12:15: outline chapter 2, about 45 min.\n"+
				"I'll remind you at 12:15. Tell me how it went afterwards.",
			talk("yes"),
		)
		accepted, err := e.repos.Event.LatestByGoalAndType(e.ctx, goal.GetID(), models.EventTaskAccepted)
		require.NoError(t, err)
		require.Contains(t, string(accepted.Payload), offered.UTC().Format("2006-01-02T"))
		require.WithinDuration(t, e.now.Add(15*time.Minute), *offered, time.Second)
		require.Equal(t, "minutes", e.state().Awaiting, "a bare number now means minutes")

		require.Equal(t, "Nice, 50 min on “Finish my thesis”. Your first session is in.\n"+
			"Next: draft section 2.1, about 45 min.\nToday 12:15 works — shall I hold it?",
			talk("done 50, outline drafted"))
		dash, err := e.coach.GetGoalDashboard(e.rest(), "alice", goal.GetID())
		require.NoError(t, err)
		require.Equal(t, 50, dash.Effort.TotalTimeSpent)
		require.Equal(t, 1, dash.Progress.CompletedTasks)

		require.Equal(t, "Paused “Finish my thesis”. I'll pick it up again on Monday and let you know. "+
			"Say “resume” to start sooner.",
			talk("pause the thesis until Monday exams"))
		require.Contains(t, talk("resume"), "“Finish my thesis” is active again.\nNext: draft section 2.1")
		require.Contains(t, talk("no"), "set that aside")
		t.Logf("sample conversation:\n%s", strings.Join(transcript, "\n"))
	})
}

func (s *InboundSuite) TestRedeliveredTurnAppliesOnce() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		welcome := len(e.messenger.Sent())

		require.NoError(t, e.deliver("m1", "alice", "done 30"))
		require.NoError(t, e.deliver("m1", "alice", "done 30"), "a replied turn is acknowledged")
		require.Len(t, e.messenger.Sent(), welcome+1, "and not answered again")

		e.messenger.failures = 1
		require.Error(t, e.deliver("m2", "alice", "done 20"))
		require.Equal(t, models.TurnApplied, e.turn("m2").Status)
		require.NoError(t, e.deliver("m2", "alice", "done 20"))
		require.Equal(t, models.TurnReplied, e.turn("m2").Status)

		sent := e.messenger.Sent()[welcome+1:]
		require.Len(t, sent, 2)
		require.Equal(t, sent[0], sent[1], "the resend has the same id and text")
		require.Equal(t, "m2", sent[0].parent, "both name the message they answer")
		require.Empty(t, e.messenger.Sent()[0].parent, "a welcome answers none")
		require.Equal(t, 2, e.countEvents(goal.GetID())[models.EventSessionCompleted])
	})
}

// A delivery can die at any step. Whatever the step, and whatever the model
// makes of the message the second time, the message takes effect once.
func (s *InboundSuite) TestRedeliveryAfterFailureAtEachStep() {
	second := business.Intent{Kind: "create_goal", Title: "Something else entirely"}
	steps := []struct {
		name string
		fail string
		// reread is set while the plan was not stored yet, so the message is read again.
		reread bool
	}{
		{"storing the plan", "save plan", true},
		{"recording the goal", "append goal.created", false},
		{"recording the proposal", "append task.proposed", false},
		{"saving the state after the effects", "save state", false},
		{"storing the reply", "mark applied", false},
		{"closing the turn", "mark status", false},
	}
	for _, step := range steps {
		s.Run(step.name, func() {
			s.run(func(t *testing.T, e *inboundEnv) {
				e.start()
				e.messenger.sent = nil
				reads := 0
				e.llm.interpret = func(context.Context, *business.InterpretInput) (*business.Intent, error) {
					reads++
					if reads > 1 {
						return new(second), nil
					}
					return &business.Intent{Kind: "create_goal", Title: "Learn Spanish"}, nil
				}
				e.fail.next(step.fail)
				require.ErrorIs(t, e.deliver("m1", "alice", "I want to learn Spanish"), errDatabase)
				require.NoError(t, e.deliver("m1", "alice", "I want to learn Spanish"),
					"the lease was released, so the redelivery goes ahead at once")

				goal := e.onlyGoal()
				want := "Learn Spanish"
				if step.reread {
					want = second.Title
				}
				require.Equal(t, want, goal.Title)
				events := e.countEvents(goal.GetID())
				require.Equal(t, 1, events[models.EventGoalCreated])
				require.Equal(t, 1, events[models.EventTaskProposed])

				sent := e.messenger.Sent()
				require.NotEmpty(t, sent)
				for _, m := range sent {
					require.Equal(t, sent[0], m, "every send is the same message")
				}
				require.Equal(t, models.TurnReplied, e.turn("m1").Status)
				require.Equal(t, 1, strings.Count(string(e.state().Turns), `"id"`), "remembered once")
			})
		})
	}
}

func (s *InboundSuite) TestNonInboundOrForeignIsDropped() {
	s.run(func(t *testing.T, e *inboundEnv) {
		outbound := message("m1", "alice", "hello")
		outbound.OutBound = true
		foreign := headers()
		foreign["X-TENANT_ID"] = "tenant-b"
		bare := headers()
		delete(bare, "X-TENANT_ID")
		delete(bare, "X-PARTITION_ID")

		tests := []struct {
			name    string
			n       *notificationv1.Notification
			headers map[string]string
		}{
			{"outbound", outbound, headers()},
			{"no profile", message("m1", "", "hello"), headers()},
			{"no message id", message("", "alice", "hello"), headers()},
			{"another tenancy", message("m1", "alice", "hello"), foreign},
			{"no tenancy", message("m1", "alice", "hello"), bare},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				require.NoError(t, e.handler.Handle(e.ctx, tt.headers, body(t, tt.n)), "acknowledged")
				_, err := e.repos.Turn.Get(e.ctx, "m1")
				require.True(t, repository.IsNotFound(err), "nothing is stored")
				require.Empty(t, e.messenger.Sent())
			})
		}
		require.True(t, queue.IsTerminal(e.handler.Handle(e.ctx, headers(), []byte("not a proto"))),
			"a body that cannot be read is not redelivered forever")
	})
}

func (s *InboundSuite) TestLeasedTurnIsNotProcessedTwice() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.messenger.sent = nil
		reading, release := make(chan struct{}), make(chan struct{})
		e.llm.interpret = func(context.Context, *business.InterpretInput) (*business.Intent, error) {
			close(reading)
			<-release
			return &business.Intent{Kind: "smalltalk"}, nil
		}
		first := make(chan error, 1)
		raw := body(t, message("m1", "alice", "hello"))
		go func() { first <- e.handler.Handle(e.ctx, headers(), raw) }()
		<-reading
		require.Error(t, e.deliver("m1", "alice", "hello"), "comes back later")
		require.Empty(t, e.messenger.Sent())
		close(release)
		require.NoError(t, <-first)
		require.NoError(t, e.deliver("m1", "alice", "hello"))
		require.Len(t, e.llm.Inputs(), 1, "one interpretation")
		require.Len(t, e.messenger.Sent(), 1)
	})
}

func (s *InboundSuite) TestCrashedTurnIsTakenOverAfterTheLease() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.goal("Run")
		_, _, err := e.repos.Turn.Insert(e.rest(), &models.Turn{
			MessageID: "m1", UserID: "alice", Channel: "chat", LeasedUntil: e.now.Add(3 * time.Minute),
		})
		require.NoError(t, err)
		e.now = e.now.Add(2 * time.Minute)
		require.Error(t, e.deliver("m1", "alice", "done 30"))
		e.now = e.now.Add(2 * time.Minute)
		require.NoError(t, e.deliver("m1", "alice", "done 30"))
		require.Len(t, e.messenger.Sent(), 1)
	})
}

func (s *InboundSuite) TestConcurrentTurnsSameUserBothApply() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		e.messenger.sent = nil
		e.retrying(20 * time.Second)

		minutes := map[string]int{"ran 10": 10, "ran 20": 20, "ran 30": 30}
		e.llm.interpret = func(_ context.Context, in *business.InterpretInput) (*business.Intent, error) {
			return &business.Intent{Kind: "log_session", Minutes: minutes[in.Text], Text: in.Text}, nil
		}
		var pending []<-chan error
		for text := range minutes {
			pending = append(pending, e.background("m-"+text, text))
		}
		for _, done := range pending {
			require.NoError(t, <-done)
		}
		for i, in := range e.llm.Inputs() {
			require.Len(t, in.Recent, 2*i, "each is read in the light of the ones before")
		}
		require.Len(t, e.llm.Inputs(), 3, "and only once")
		dash, err := e.coach.GetGoalDashboard(e.rest(), "alice", goal.GetID())
		require.NoError(t, err)
		require.Equal(t, 60, dash.Effort.TotalTimeSpent)
		require.Len(t, e.messenger.Sent(), 3)
	})
}

func (s *InboundSuite) TestRestAndConversationShareGoals() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goal := e.goal("Learn the cello")
		require.Contains(t, e.say("alice", "status"), "“Learn the cello”: no sessions yet.")
		e.say("alice", "done 25")
		dash, err := e.coach.GetGoalDashboard(e.rest(), "alice", goal.GetID())
		require.NoError(t, err)
		require.Equal(t, 25, dash.Effort.TotalTimeSpent)
	})
}

func (s *InboundSuite) TestInboundRateLimit() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.deps.InboundLimit = 20
		e.handler = conversation.NewInboundHandler(e.deps)
		e.llm.interpret = func(context.Context, *business.InterpretInput) (*business.Intent, error) {
			return &business.Intent{Kind: "smalltalk"}, nil
		}
		for range 20 {
			e.say("alice", "hello")
		}
		require.Len(t, e.llm.Inputs(), 20)

		e.messenger.failures = 1
		require.Error(t, e.deliver("over-1", "alice", "hello"))
		require.NoError(t, e.deliver("over-1", "alice", "hello"))
		require.NoError(t, e.deliver("over-2", "alice", "hello"))
		require.NoError(t, e.deliver("over-3", "alice", "done 45"))

		sent := e.messenger.Sent()[20:]
		require.Len(t, sent, 2, "the failed send and its retry, then silence")
		require.Equal(t, slowDownText, sent[0].text)
		require.Equal(t, sent[0], sent[1])
		require.Equal(t, models.TurnReplied, e.turn("over-1").Status)
		require.Equal(t, models.TurnDropped, e.turn("over-2").Status)
		require.Len(t, e.llm.Inputs(), 20, "no model call over the limit")

		e.say("bob", "hello") // someone else is not affected
	})
}

func (s *InboundSuite) TestModelDownDefers() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.llm.down = true
		e.messenger.failures = 1
		require.Error(t, e.deliver("m1", "alice", "I want to learn Spanish"))
		require.NoError(t, e.deliver("m1", "alice", "I want to learn Spanish"))
		require.Equal(t, models.TurnDeferred, e.turn("m1").Status)
		require.NoError(t, e.deliver("m1", "alice", "I want to learn Spanish"), "deferred is final")
		sent := e.messenger.Sent()
		require.Len(t, sent, 2)
		require.Equal(t, deferredText, sent[0].text)
		require.Equal(t, sent[0], sent[1])

		// The model can also fail inside a business call.
		goal := e.goal("Run")
		require.Equal(t, deferredText, e.say("alice", "next"))
		require.Equal(t, models.TurnDeferred, e.turn("auto-1").Status)

		// What was done before the model was needed still stands, and is said.
		require.Contains(t, e.say("alice", "done 30"), "Nice, 30 min on “Run”.")
		require.Equal(t, models.TurnReplied, e.turn("auto-2").Status)
		require.Equal(t, 1, e.countEvents(goal.GetID())[models.EventSessionCompleted])
	})
}

func (s *InboundSuite) TestOverQuotaStillDoesSimpleThings() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.goal("Run")
		e.deps.DailyLLMCalls = 1
		e.handler = conversation.NewInboundHandler(e.deps)
		e.llm.answers(map[string]business.Intent{"hello": {Kind: "smalltalk"}})
		e.say("alice", "hello")
		reply := e.say("alice", "hello")
		require.Contains(t, reply, "simple things still work")
		require.Len(t, e.llm.Inputs(), 1, "no model call over the quota")
		require.Contains(t, e.say("alice", "done 45"), "45 min")
	})
}

func (s *InboundSuite) TestAmbiguousGoalAsks() {
	s.run(func(t *testing.T, e *inboundEnv) {
		run, write := e.goal("Run"), e.goal("Write")
		question := e.say("alice", "done 45")
		require.Contains(t, question, "Which goal is that about")
		require.Contains(t, question, "“Run”")
		require.Contains(t, question, "“Write”")
		require.Zero(t, e.countEvents(run.GetID())[models.EventSessionCompleted])
		require.Zero(t, e.countEvents(write.GetID())[models.EventSessionCompleted])
		require.Equal(t, "goal", e.state().Awaiting)

		e.llm.answers(map[string]business.Intent{
			"the running one": {Kind: "log_session", GoalRef: run.GetID(), Minutes: 45, Completed: true},
		})
		require.Contains(t, e.say("alice", "the running one"), "45 min on “Run”")
		input := e.llm.Inputs()[0]
		require.Equal(t, "goal", input.Awaiting)
		require.Equal(t, "done 45", input.Recent[0].Text, "the model sees what the answer is about")
		require.Contains(t, e.say("alice", "done 5"), "“Run”", "the conversation is now about that goal")
	})
}

func (s *InboundSuite) TestReplyOnInboundChannel() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		sms := message("m1", "alice", "help")
		sms.Type = "sms"
		require.NoError(t, e.handler.Handle(e.ctx, headers(), body(t, sms)))
		sent := e.messenger.Sent()
		require.Equal(t, "sms", sent[len(sent)-1].channel)
		conv, err := e.repos.Conversation.Get(e.ctx, "alice")
		require.NoError(t, err)
		require.Equal(t, "sms", conv.Channel, "and it becomes the conversation's channel")
	})
}

func (s *InboundSuite) TestTimezoneAnswer() {
	s.run(func(t *testing.T, e *inboundEnv) {
		require.NoError(t, e.starter.Start(e.rest(), "alice", "", "chat"))
		require.Equal(t, "timezone", e.state().Awaiting)
		e.llm.interpret = func(_ context.Context, in *business.InterpretInput) (*business.Intent, error) {
			if in.Text == "Nairobi" && in.Awaiting == "timezone" {
				return &business.Intent{Kind: "set_timezone", Timezone: "Africa/Nairobi"}, nil
			}
			return &business.Intent{Kind: "unclear"}, nil
		}

		require.Equal(t, "Got it, I'll go by Nairobi time. What's one goal you want real progress on?",
			e.say("alice", "Nairobi"))
		prefs, err := e.prefs.GetOrCreate(e.rest(), "alice")
		require.NoError(t, err)
		require.Equal(t, "Africa/Nairobi", prefs.Timezone)
		conv, err := e.repos.Conversation.Get(e.ctx, "alice")
		require.NoError(t, err)
		require.True(t, conv.TimezoneSet, "marked as chosen")
		require.Empty(t, e.state().Awaiting)
	})
}

func (s *InboundSuite) TestNoTimeIsSuggestedWithoutATimezone() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.llm.steps = []string{"Outline chapter 2"}
		e.llm.answers(map[string]business.Intent{
			"write a thesis": {Kind: "create_goal", Title: "Thesis"},
			"Nairobi":        {Kind: "set_timezone", Timezone: "Africa/Nairobi"},
		})
		require.Equal(t, "Let's start small: outline chapter 2, about 45 min.\n"+
			"Shall we go with that? Tell me your city and I can suggest a time too.", e.say("alice", "write a thesis"))
		require.Equal(t, "Got it, I'll go by Nairobi time.\nNext: outline chapter 2, about 45 min.\n"+
			"Today 12:15 works — shall I hold it?", e.say("alice", "Nairobi"))
		require.Contains(t, e.say("alice", "yes"), "plan for today 12:15")
	})
}

func (s *InboundSuite) TestLateYesGetsANewTime() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.goal("Run")
		e.say("alice", "next")
		state := e.state()
		state.OfferedAt = new(time.Now().Add(-time.Hour))
		require.NoError(t, e.repos.State.Save(e.ctx, state))
		require.Contains(t, e.say("alice", "yes"), "That time has gone by.")
		require.Contains(t, e.say("alice", "yes"), "it's a plan for today 12:15")
	})
}

func (s *InboundSuite) TestYesToAFarTimeGetsAnotherOne() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		e.say("alice", "next")
		state := e.state()
		state.OfferedAt = new(time.Now().AddDate(0, 0, 91))
		require.NoError(t, e.repos.State.Save(e.ctx, state))
		require.Contains(t, e.say("alice", "yes"), "I can plan up to 90 days ahead.")
		require.Zero(t, e.countEvents(goal.GetID())[models.EventTaskAccepted])
		require.Contains(t, e.say("alice", "yes"), "it's a plan for today 12:15")
	})
}

func (s *InboundSuite) TestMinutesAreAskedFor() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		e.say("alice", "next")
		e.say("alice", "yes")
		e.llm.answers(map[string]business.Intent{"worked on it, not finished": {Kind: "log_session"}})
		require.Contains(t, e.say("alice", "worked on it, not finished"), "how many minutes")
		require.Contains(t, e.say("alice", "45"), "Still open: do the next thing.")
		require.Zero(t, e.countEvents(goal.GetID())[models.EventTaskCompleted], "an unfinished task stays open")

		require.Contains(t, e.say("alice", "done"), "how many minutes")
		e.say("alice", "20")
		require.Equal(t, 1, e.countEvents(goal.GetID())[models.EventTaskCompleted])
	})
}

func (s *InboundSuite) TestStopAndPauseTouchOnlyTheConversation() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Run")
		conv := func() *models.Conversation {
			c, err := e.repos.Conversation.Get(e.ctx, "alice")
			require.NoError(t, err)
			return c
		}
		e.say("alice", "stop")
		require.Equal(t, models.ConversationStopped, conv().Status)
		require.Contains(t, e.say("alice", "status"), "Run", "it still answers")
		e.say("alice", "resume")
		require.Equal(t, models.ConversationActive, conv().Status)

		until := e.now.AddDate(0, 0, 3)
		e.llm.answers(map[string]business.Intent{"quiet until Friday": {Kind: "pause", Until: &until}})
		require.Contains(t, e.say("alice", "quiet until Friday"), "before Friday")
		require.WithinDuration(t, until, *conv().PausedUntil, time.Second)
		e.say("alice", "resume")
		require.Nil(t, conv().PausedUntil)

		got, err := e.goals.GetGoal(e.rest(), "alice", goal.GetID())
		require.NoError(t, err)
		require.Equal(t, models.GoalStatusActive, got.Status)
	})
}

// Whatever a person writes gets a useful answer.
func (s *InboundSuite) TestEveryIntentHasAReply() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.goal("Run")
		tests := []struct {
			intent business.Intent
			want   string
		}{
			{business.Intent{Kind: "propose"}, "Next: do the next thing"},
			{business.Intent{Kind: "reject", Reason: "too big"}, "set that aside"},
			{business.Intent{Kind: "accept"}, "nothing waiting for a yes"},
			{business.Intent{Kind: "reject"}, "nothing waiting for a yes"},
			{business.Intent{Kind: "create_goal", Title: "Run"}, "already have “Run”"},
			{business.Intent{Kind: "blocked", Reason: "no time", Category: "time"}, "noted it for “Run”"},
			{business.Intent{Kind: "encourage"}, "That counts."},
			{business.Intent{Kind: "review_answer", Text: "mornings work"}, "One thing to try: Work in the morning."},
			{business.Intent{Kind: "status"}, "“Run”"},
			{business.Intent{Kind: "connect_calendar"}, "aren't available here yet"},
			{business.Intent{Kind: "disconnect_calendar"}, "aren't available here yet"},
			{business.Intent{Kind: "set_preferences", Field: "working_hours_start", Text: "10am"}, "10:00 to 17:00"},
			{
				business.Intent{Kind: "set_preferences", Field: "working_hours_end", Text: "08:00"},
				"couldn't use that time",
			},
			{
				business.Intent{Kind: "set_preferences", Field: "working_days", Text: "Mon-Wed"},
				"Monday, Tuesday, Wednesday",
			},
			{business.Intent{Kind: "set_preferences", Field: "working_days", Text: "whenever"}, "Monday to Friday"},
			{business.Intent{Kind: "set_preferences", Field: "review_frequency", Text: "weekly"}, "now weekly"},
			{
				business.Intent{Kind: "set_preferences", Field: "review_frequency", Text: "hourly"},
				"Which would you like?",
			},
			{business.Intent{Kind: "set_preferences", Field: "review_session_count", Text: "5"}, "every 5 sessions"},
			{business.Intent{Kind: "set_timezone", Timezone: "Europe/Paris"}, "Paris time"},
			{business.Intent{Kind: "set_channel", Channel: "sms"}, "reach you on sms"},
			{business.Intent{Kind: "set_channel", Channel: "telegraph"}, "can't reach you on telegraph yet"},
			{business.Intent{Kind: "smalltalk"}, "move “Run” forward"},
			{business.Intent{Kind: "help"}, "in your own words"},
			{business.Intent{Kind: "unclear", Question: "Which race?"}, "Which race?"},
			{business.Intent{Kind: "nonsense"}, "another way"},
			{business.Intent{Kind: "resume"}, "Nothing is paused"},
			{business.Intent{Kind: "pause"}, "until you say “resume”"},
			{business.Intent{Kind: "resume"}, "Good to have you back"},
			{business.Intent{Kind: "pause", GoalRef: "Run"}, "Paused “Run”"},
			{business.Intent{Kind: "log_session", GoalRef: "Run", Minutes: 5}, "“Run” is paused."},
			{business.Intent{Kind: "propose"}, "All your goals are paused"},
			{business.Intent{Kind: "create_goal", Title: "Run"}, "“Run” is paused."},
			{business.Intent{Kind: "resume"}, "“Run” is active again"},
			{business.Intent{Kind: "stop"}, "won't write to you first"},
		}
		for _, tt := range tests {
			e.llm.interpret = func(context.Context, *business.InterpretInput) (*business.Intent, error) {
				return new(tt.intent), nil
			}
			reply := e.say("alice", "a message in my own words")
			require.Contains(t, reply, tt.want, "%s %s", tt.intent.Kind, tt.intent.Text)
			requirePlain(t, reply)
		}
		require.Contains(t, e.say("alice", "  "), "only read text")
	})
}

func requirePlain(t *testing.T, reply string) {
	t.Helper()
	for _, internal := range []string{"conflict", "invalid argument", "not found", "_", "error", "upstream"} {
		require.NotContains(t, strings.ToLower(reply), internal, "no internal text reaches a person")
	}
}

func (s *InboundSuite) TestFixableErrorsSayWhatToDo() {
	s.run(func(t *testing.T, e *inboundEnv) {
		require.Contains(t, e.say("alice", "done 30"), "You don't have a goal yet")
		require.Contains(t, e.say("alice", "status"), "You don't have a goal yet")
		require.Contains(t, e.say("alice", "next"), "You don't have a goal yet")

		for i := range business.MaxActiveGoalsPerUser {
			e.goal(fmt.Sprintf("Goal %d", i))
		}
		e.llm.answers(map[string]business.Intent{"one more": {Kind: "create_goal", Title: "One more"}})
		reply := e.say("alice", "one more")
		require.Contains(t, reply, "You have 20 goals open")
		requirePlain(t, reply)
	})
}

func (s *InboundSuite) TestDatabaseFailureIsRetriedNotDeferred() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goal := e.goal("Run")
		e.fail.next("append session.completed")
		require.ErrorIs(t, e.deliver("m1", "alice", "done 30"), errDatabase)
		require.Empty(t, e.messenger.Sent(), "nothing is said about it")
		require.Equal(t, models.TurnReceived, e.turn("m1").Status)
		require.NoError(t, e.deliver("m1", "alice", "done 30"))
		require.Equal(t, 1, e.countEvents(goal.GetID())[models.EventSessionCompleted])
	})
}

func (s *InboundSuite) TestUnstorableTextIsCleaned() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.llm.interpret = func(context.Context, *business.InterpretInput) (*business.Intent, error) {
			return &business.Intent{Kind: "smalltalk"}, nil
		}
		e.say("alice", "a\x00b"+strings.Repeat("x", 5000))
		text := e.llm.Inputs()[0].Text
		require.True(t, strings.HasPrefix(text, "ab"))
		require.Len(t, text, business.MaxMessageChars)
	})
}

// captured is what a delivery's handler saw of the caller.
type captured struct {
	claims  *security.AuthenticationClaims
	tenancy *tenancy.Claims
	info    util.TenancyInfo
	skipped bool
	goals   []business.GoalRef
}

// Headers that claim the internal role go through the real queue, with the
// options the service uses.
func (s *InboundSuite) TestInternalRoleHeaderDoesNotCrossTenants() {
	s.run(func(t *testing.T, e *inboundEnv) {
		mine := e.goal("In this tenant")
		_, err := e.goals.CreateGoal(e.as("alice", "tenant-b", "partition-b"), "alice", "In another tenant", "")
		require.NoError(t, err)
		_, err = e.goals.CreateGoal(e.as("bob", "tenant-b", "partition-b"), "bob", "Someone else's", "")
		require.NoError(t, err)

		seen := make(chan captured, 1)
		e.llm.interpret = func(ctx context.Context, in *business.InterpretInput) (*business.Intent, error) {
			seen <- captured{
				security.ClaimsFromContext(ctx), tenancy.ClaimsFromContext(ctx), util.GetTenancy(ctx),
				security.IsTenancyChecksOnClaimSkipped(ctx), in.Goals,
			}
			return &business.Intent{Kind: "smalltalk"}, nil
		}

		uri := "mem://" + util.RandomAlphaNumericString(10)
		var cfg appconfig.Config
		ctx, svc := frame.NewServiceWithContext(t.Context(), append(conversation.QueueTrustOptions(),
			frame.WithName("overdo-queue-test"), frame.WithConfig(&cfg), frametests.WithNoopDriver())...)
		t.Cleanup(func() { svc.Stop(context.Background()) })
		svc.Init(ctx, conversation.SubscriberOptions(uri, e.handler)...)
		require.NoError(t, svc.Run(ctx, ""))

		hostile := headers()
		hostile["roles"], hostile["role"] = "internal", "internal"
		require.NoError(t, svc.QueueManager().Publish(ctx, conversation.InboundQueue,
			body(t, message("m1", "alice", "hello")), hostile))

		select {
		case got := <-seen:
			require.False(t, got.skipped, "tenancy checks stay on")
			require.Equal(t, "alice", got.claims.GetProfileID())
			require.Equal(t, "alice", got.claims.Subject)
			require.Empty(t, got.claims.GetRoles())
			require.Equal(t, tenantID, got.claims.GetTenantID())
			require.Equal(t, &tenancy.Claims{TenantID: tenantID, PartitionIDs: []string{partitionID}}, got.tenancy)
			require.Equal(t, partitionID, got.info.GetPartitionID())
			require.Equal(t, []business.GoalRef{{ID: mine.GetID(), Title: "In this tenant"}}, got.goals)
		case <-time.After(10 * time.Second):
			t.Fatal("the message was not handled")
		}
	})
}

func (s *InboundSuite) TestSkippedTenancyChecksAreRefused() {
	s.run(func(t *testing.T, e *inboundEnv) {
		err := e.handler.Handle(security.SkipTenancyChecksOnClaims(e.ctx), headers(),
			body(t, message("m1", "alice", "status")))
		require.Error(t, err)
		_, getErr := e.repos.Turn.Get(e.ctx, "m1")
		require.True(t, repository.IsNotFound(getErr))
		require.Empty(t, e.messenger.Sent())
	})
}
