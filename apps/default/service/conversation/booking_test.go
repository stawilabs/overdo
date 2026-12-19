package conversation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/queue"
	"github.com/rs/xid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

// fakeCalendar is a provider with one calendar.
type fakeCalendar struct {
	mu     sync.Mutex
	busy   []calendar.TimeSlot
	events map[string]calendar.Event
	// fail are the errors of the next look-ups of free time.
	fail []error
	// slow is how long a look-up takes.
	slow time.Duration
	// stuck look-ups end only with their context.
	stuck bool
	// keep is why events cannot be removed, if they cannot.
	keep error
}

func (f *fakeCalendar) Name() string { return "google" }

func (f *fakeCalendar) GetAuthURL(state, _ string) string {
	return "https://provider.test/auth?state=" + url.QueryEscape(state)
}

func (f *fakeCalendar) ExchangeCode(context.Context, string, string) (*calendar.OAuthTokens, error) {
	return &calendar.OAuthTokens{
		AccessToken: "a", RefreshToken: "r", TokenType: "Bearer", ExpiresAt: time.Now().AddDate(1, 0, 0),
	}, nil
}

func (f *fakeCalendar) RefreshToken(context.Context, string) (*calendar.OAuthTokens, error) {
	return nil, calendar.ErrRevoked
}

func (f *fakeCalendar) BusyPeriods(
	ctx context.Context, _ *calendar.OAuthTokens, _ string, _, _ time.Time,
) ([]calendar.TimeSlot, error) {
	if f.stuck {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	time.Sleep(f.slow)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.fail) > 0 {
		err := f.fail[0]
		f.fail = f.fail[1:]
		return nil, err
	}
	busy := append([]calendar.TimeSlot{}, f.busy...)
	for _, ev := range f.events {
		busy = append(busy, calendar.TimeSlot{Start: ev.Start, End: ev.End})
	}
	return busy, nil
}

func (f *fakeCalendar) CreateEvent(
	_ context.Context, _ *calendar.OAuthTokens, _ string, event *calendar.Event,
) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events[event.IdempotencyKey] = *event
	return event.IdempotencyKey, nil
}

func (f *fakeCalendar) FindEvent(
	_ context.Context, _ *calendar.OAuthTokens, _ string, event *calendar.Event,
) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.events[event.IdempotencyKey]; ok {
		return event.IdempotencyKey, nil
	}
	return "", nil
}

func (f *fakeCalendar) DeleteEvent(_ context.Context, _ *calendar.OAuthTokens, _ string, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.keep == nil {
		delete(f.events, id)
	}
	return f.keep
}

// calendarQueue keeps the calendar work that is published.
type calendarQueue struct {
	mu     sync.Mutex
	bodies [][]byte
}

// take empties the queue.
func (q *calendarQueue) take() [][]byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	bodies := q.bodies
	q.bodies = nil
	return bodies
}

func (q *calendarQueue) Publish(_ context.Context, ref string, payload any, _ ...map[string]string) error {
	if ref != business.CalendarQueue {
		return errors.New("unexpected queue " + ref)
	}
	raw, err := json.Marshal(payload)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.bodies = append(q.bodies, raw)
	return err
}

// calendarEnv is a conversation of someone with a calendar.
type calendarEnv struct {
	*inboundEnv
	google *fakeCalendar
	cal    *business.CalendarService
	ops    *calendarQueue
	worker conversation.BookingDeps
}

// withCalendar starts alice's conversation and connects her calendar.
func (s *InboundSuite) withCalendar(fn func(t *testing.T, e *calendarEnv)) {
	s.run(func(t *testing.T, base *inboundEnv) {
		e := &calendarEnv{
			inboundEnv: base, google: &fakeCalendar{events: map[string]calendar.Event{}}, ops: &calendarQueue{},
		}
		now := func() time.Time { return e.now }
		e.cal = business.NewCalendarService(business.CalendarDeps{
			Entries: e.repos.CalendarEntry, Connections: e.repos.OAuthToken, Preferences: e.repos.UserPreferences,
			Goals: e.repos.Goal, Events: e.events, Queue: e.ops, Work: e.repos.CalendarWork,
			Providers: map[models.CalendarProvider]calendar.Provider{ //nolint:exhaustive // one will do
				models.CalendarProviderGoogle: e.google,
			},
			EncryptionKey: bytes.Repeat([]byte{7}, 32),
			StateSigner:   business.NewOAuthStateSigner(bytes.Repeat([]byte{9}, 32), time.Hour),
			PublicURL:     "https://overdo.test/overdo/calendar", StartTokens: e.repos.StartToken,
			SearchDays: 7, MinInterval: time.Millisecond, CallTimeout: time.Second, Now: now,
		})
		e.coach = business.NewCoachService(
			e.cal.Follow(e.events), e.repos.Goal, e.repos.LLMUsage, e.llm, e.cal, 0)
		e.deps.Coach, e.deps.Calendar = e.coach, e.cal
		e.handler = conversation.NewInboundHandler(e.deps)
		e.worker = conversation.BookingDeps{
			Calendar: e.cal, Goals: e.repos.Goal, Conversations: e.repos.Conversation, States: e.repos.State,
			Preferences: e.prefs, Messenger: e.messenger, RetryFor: time.Nanosecond, Now: now,
		}
		e.firer.Calendar = e.cal
		e.start()
		authURL, err := e.cal.GetAuthURL("alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		parsed, err := url.Parse(authURL)
		require.NoError(t, err)
		require.NoError(t, e.cal.HandleOAuthCallback(
			e.rest(), "alice", models.CalendarProviderGoogle, parsed.Query().Get("state"), "code"))
		fn(t, e)
	})
}

// work delivers all calendar work that is queued, in the queue's own context.
func (e *calendarEnv) work() error {
	e.t.Helper()
	bodies := e.ops.bodies
	e.ops.bodies = nil
	for _, body := range bodies {
		if err := conversation.NewBookingWorker(e.worker).Handle(e.ctx, nil, body); err != nil {
			e.ops.bodies = append(e.ops.bodies, body) // it comes again
			return err
		}
	}
	return nil
}

// told does the work and returns the one message that the person gets for it.
func (e *calendarEnv) told() sentMessage {
	e.t.Helper()
	before := len(e.messenger.Sent())
	require.NoError(e.t, e.work())
	sent := e.messenger.Sent()
	require.Len(e.t, sent, before+1)
	return sent[before]
}

func (s *InboundSuite) TestBookingIsConfirmed() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.google.busy = []calendar.TimeSlot{{Start: e.now, End: e.now.Add(90 * time.Minute)}}
		goal := e.goal("Write")
		require.Contains(t, e.say("alice", "next"), "Today 13:30 works — shall I hold it?", "not while she is busy")
		require.Equal(t, "Great, it's a plan for today 13:30: do the next thing, about 45 min. "+
			"I'm adding it to your calendar.\nI'll remind you at 13:30. Tell me how it went afterwards.",
			e.say("alice", "yes"))
		before := e.state()

		e.messenger.failures = 1
		op := e.ops.bodies[0]
		require.Error(t, e.work())
		sent := e.messenger.Sent()
		lost := sent[len(sent)-1]
		confirmed := e.told()
		require.Equal(t, "It's in your calendar for today 13:30: do the next thing, about 45 min.", confirmed.text)
		require.Equal(t, lost.id, confirmed.id, "the same message as the one that may have arrived")
		_, err := xid.FromString(confirmed.id)
		require.NoError(t, err)
		require.Equal(t, "chat", confirmed.channel)
		after := e.state()
		require.Equal(t, before.Awaiting, after.Awaiting, "what was being talked about stays")
		require.Equal(t, before.OfferedTaskID, after.OfferedTaskID)

		start := e.now.Add(90 * time.Minute)
		require.Len(t, e.google.events, 1)
		for _, ev := range e.google.events {
			require.True(t, start.Equal(ev.Start))
		}
		require.True(t, start.Equal(e.planned(goal.GetID(), models.CheckinBlockStart).AgreedAt),
			"the reminder is for the same time")
		entries, err := e.repos.CalendarEntry.ListByGoal(e.ctx, goal.GetID())
		require.NoError(t, err)
		require.Equal(t, tenantID, entries[0].TenantID)

		count := len(e.messenger.Sent())
		require.NoError(t, conversation.NewBookingWorker(e.worker).Handle(e.ctx, nil, op))
		require.Len(t, e.messenger.Sent(), count, "delivered again, nothing is said again")
		require.ErrorIs(t, conversation.NewBookingWorker(e.worker).Handle(e.ctx, nil, []byte(`{}`)), queue.ErrDecode)
	})
}

func (s *InboundSuite) TestTakenSlotIsAskedAbout() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		goal := e.goal("Write")
		require.Contains(t, e.say("alice", "next"), "Today 12:15 works")
		e.say("alice", "yes")
		e.google.busy = []calendar.TimeSlot{{Start: e.now, End: e.now.Add(2 * time.Hour)}}
		require.Equal(t, "That time is already taken in your calendar — how about today 14:00?", e.told().text)
		require.Equal(t, "accept_slot", e.state().Awaiting)
		require.Empty(t, e.google.events)

		require.Contains(t, e.say("alice", "yes"), "it's a plan for today 14:00")
		require.Contains(t, e.told().text, "It's in your calendar for today 14:00")
		later := e.now.Add(2 * time.Hour)
		c := e.planned(goal.GetID(), models.CheckinBlockStart)
		e.now = c.DueAt
		_, err := e.fire(c)
		require.NoError(t, err)
		require.True(t, later.Equal(e.stored(c).AgreedAt), "reminded of the time they agreed to in the end")
	})
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		goal := e.goal("Write")
		e.say("alice", "next")
		e.say("alice", "yes")
		e.google.busy = []calendar.TimeSlot{{Start: e.now, End: e.now.Add(2 * time.Hour)}}
		e.told()
		require.Equal(t, "OK, then I'll leave it out of your calendar. Our plan stands.", e.say("alice", "no"))
		require.Zero(t, e.countEvents(goal.GetID())[models.EventTaskRejected], "the step was not what they declined")
		require.Contains(t, e.say("alice", "45"), "Nice, 45 min")
	})
}

func (s *InboundSuite) TestOtherBookingOutcomes() {
	for _, tc := range []struct{ name, want string }{
		{"revoked", "I've lost access to your calendar, so I can't keep it up to date. " +
			"Our plan stands. Say “connect my calendar” to link it again."},
		{"unusable", "Your calendar didn't accept this, so it's not in there. Our plan stands. " +
			"To link it again, or another one, say “connect my calendar”."},
		{"no room", "That time is already taken in your calendar, and I see no free time in the coming days. " +
			"Our plan stands, just not in your calendar."},
		{"refused", "It's in your calendar for today 12:15: do the next thing, about 45 min."},
		{"disconnected by them", ""},
		{"too late", "I couldn't get the block for today 12:15 into your calendar in time. Our plan stands."},
		{"quiet, just asked", "It's in your calendar for "},
		{"quiet, long ago", ""},
		{"no conversations", ""},
	} {
		s.withCalendar(func(t *testing.T, e *calendarEnv) {
			goal := e.goal("Write")
			e.say("alice", "next")
			e.say("alice", "yes")
			switch tc.name {
			case "revoked":
				e.google.fail = []error{calendar.ErrUnauthorized}
			case "unusable":
				e.google.fail = []error{calendar.ErrUnusable}
			case "too late":
				e.now = e.now.Add(time.Hour)
			case "disconnected by them":
				e.google.fail = []error{errors.New("away")}
				require.Error(t, e.work())
				require.NoError(t, e.cal.DisconnectAll(e.ctx, "alice"))
			case "no room":
				e.google.busy = []calendar.TimeSlot{{Start: e.now, End: e.now.AddDate(0, 0, 20)}}
			case "refused":
				e.messenger.failures, e.messenger.failure = 1, conversation.ErrRefused
			case "quiet, just asked":
				e.say("alice", "stop")
				e.worker.Now = time.Now
			case "quiet, long ago":
				e.say("alice", "stop")
			case "no conversations":
				e.worker.Conversations = nil
			}
			if tc.want != "" {
				require.Contains(t, e.told().text, tc.want, tc.name)
			} else {
				before := len(e.messenger.Sent())
				require.NoError(t, e.work())
				require.Len(t, e.messenger.Sent(), before, tc.name)
			}
			entries, err := e.repos.CalendarEntry.ListByGoal(e.ctx, goal.GetID())
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.NotNil(t, entries[0].SettledAt, tc.name)
		})
	}
}

// Both what became of the old time and of the new one is said, also when the first
// message does not get through at once.
func (s *InboundSuite) TestRefusedRemovalIsSaidToo() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		goal := e.goal("Write")
		e.say("alice", "next")
		e.say("alice", "yes")
		require.Contains(t, e.told().text, "It's in your calendar for today 12:15")
		later := e.now.Add(3 * time.Hour)
		_, err := e.coach.AcceptProposal(e.rest(), "alice", goal.GetID(), "", 0, &later)
		require.NoError(t, err)
		e.google.keep = calendar.ErrUnusable
		e.messenger.failures = 1
		require.Error(t, e.work())
		before := len(e.messenger.Sent())
		require.NoError(t, e.work())
		sent := e.messenger.Sent()[before-1:]
		require.Len(t, sent, 3)
		require.Equal(t, "I couldn't take the block for today 12:15 out of your calendar. "+
			"Please delete it there yourself.", sent[1].text)
		require.Equal(t, sent[0], sent[1], "the same message as the one that may have arrived")
		require.Contains(t, sent[2].text, "It's in your calendar for today 15:00")
	})
}

// An offer does without a calendar that is slow, fails or is gone.
func (s *InboundSuite) TestOfferDoesNotWaitForTheCalendar() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.goal("Write")
		e.google.busy = []calendar.TimeSlot{{Start: e.now, End: e.now.Add(3 * time.Hour)}}
		e.google.stuck = true
		began := time.Now()
		require.Contains(t, e.say("alice", "next"), "Today 12:15 works")
		require.Less(t, time.Since(began), 4*time.Second)
		e.google.stuck = false
		require.Contains(t, e.say("alice", "next"), "Today 15:00 works", "and the next one may ask again")

		e.google.fail = []error{&calendar.ThrottledError{RetryAfter: time.Hour}}
		require.Contains(t, e.say("alice", "next"), "Today 12:15 works")
		e.google.fail = []error{calendar.ErrUnauthorized}
		reply := e.say("alice", "next")
		require.Contains(t, reply, "I've lost access to your calendar")
		require.Contains(t, reply, "Today 12:15 works")
		require.NotContains(t, e.say("alice", "next"), "calendar", "said once")
	})
}

// One delivery waits for as long as the provider asks, if that is not long.
func (s *InboundSuite) TestThrottledBookingWaits() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.goal("Write")
		e.say("alice", "next")
		e.say("alice", "yes")
		e.worker.RetryFor = 10 * time.Second
		began := time.Now()
		e.google.fail = []error{&calendar.ThrottledError{RetryAfter: time.Hour}}
		require.Error(t, e.work(), "that is for the queue")
		require.Less(t, time.Since(began), 2*time.Second)

		began = time.Now()
		e.google.fail = []error{&calendar.ThrottledError{RetryAfter: 2 * time.Second}}
		require.Contains(t, e.told().text, "It's in your calendar")
		require.GreaterOrEqual(t, time.Since(began), 2*time.Second)
	})
}

// A block that moves after it was announced is announced again.
func (s *InboundSuite) TestMovedBlockIsAnnouncedAgain() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID, task, c := e.block()
		e.now = c.DueAt
		e.fires(c, resultSent)
		later := e.now.Add(3 * time.Hour)
		e.agree(goalID, task, later)
		require.NoError(t, e.planner.PlanGoal(e.ctx, goalID))
		c = e.planned(goalID, models.CheckinBlockStart)
		require.True(t, live(c))
		require.True(t, later.Equal(c.AgreedAt))
		e.now = later
		e.fires(c, resultSent)
		require.True(t, live(e.planned(goalID, models.CheckinBlockFollowup)))
	})
}

// Work that never reached the queue is queued by maintenance.
func (s *InboundSuite) TestMaintenanceQueuesMissedBookings() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		goal := e.goal("Write")
		e.say("alice", "next")
		e.say("alice", "yes")
		e.ops.bodies = nil
		begun, err := e.repos.CalendarWork.Begin(e.ctx, e.waiting(goal.GetID()), e.now)
		require.NoError(t, err)
		_, err = e.repos.CalendarWork.End(e.ctx, begun, e.now)
		require.NoError(t, err)
		e.now = time.Now().Add(20 * time.Minute)
		report, err := conversation.NewMaintainer(conversation.MaintainerDeps{
			Planner: e.planner, Retention: e.repos.Retention, Workers: e.workers, Calendar: e.cal,
		}).Run(e.ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, report.Done[conversation.StepCalendar])
		require.Contains(t, string(e.ops.bodies[0]), goal.GetID())
	})
}

// The links are in the message only: not in what is stored, nor in what the model
// gets to see.
func (s *InboundSuite) TestCalendarLinksAreOnlySent() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		id := xid.New().String()
		e.messenger.failures = 1
		require.Error(t, e.deliver(id, "alice", "connect my calendar"))
		require.NoError(t, e.deliver(id, "alice", "connect my calendar"))
		sent := e.messenger.Sent()
		last, lost := sent[len(sent)-1], sent[len(sent)-2]
		require.Equal(t, lost.id, last.id)
		token := regexp.MustCompile(`https://overdo\.test/overdo/calendar/start\?t=(\S{43})`).
			FindStringSubmatch(last.text)
		require.Len(t, token, 2, last.text)
		require.NotContains(t, last.text, "[link")
		link, err := e.cal.StartLink(e.ctx, token[1])
		require.NoError(t, err)
		require.Equal(t, "alice", link.UserID)
		require.Equal(t, tenantID, link.TenantID)
		require.NotContains(t, e.turn(id).ReplyText, token[1])
		require.NotContains(t, string(e.state().Turns), token[1])

		require.Contains(t, e.say("alice", "Disconnect."), "isn't connected any more")
		_, err = e.repos.OAuthToken.GetByUserAndProvider(e.ctx, "alice", models.CalendarProviderGoogle)
		require.True(t, repository.IsNotFound(err))
	})
}

// otherCalendar is a second provider.
type otherCalendar struct{ *fakeCalendar }

func (otherCalendar) Name() string { return "microsoft" }

// agreedBy connects a calendar of someone new and returns a goal with a time that
// they agreed on, and the message to book it.
func (e *calendarEnv) agreedBy(user string, provider models.CalendarProvider, title string) (string, []byte) {
	e.t.Helper()
	ctx := e.as(user, tenantID, partitionID)
	if _, err := e.repos.OAuthToken.GetByUserAndProvider(ctx, user, provider); err != nil {
		authURL, urlErr := e.cal.GetAuthURL(user, provider)
		require.NoError(e.t, urlErr)
		parsed, urlErr := url.Parse(authURL)
		require.NoError(e.t, urlErr)
		require.NoError(e.t, e.cal.HandleOAuthCallback(ctx, user, provider, parsed.Query().Get("state"), "code"))
	}
	goal, err := e.goals.CreateGoal(ctx, user, title, "")
	require.NoError(e.t, err)
	_, err = e.coach.ProposeNextAction(ctx, user, goal.GetID(), "")
	require.NoError(e.t, err)
	at := e.now.Add(3 * time.Hour)
	_, err = e.coach.AcceptProposal(ctx, user, goal.GetID(), "", 0, &at)
	require.NoError(e.t, err)
	require.Len(e.t, e.ops.bodies, 1)
	body := e.ops.bodies[0]
	e.ops.bodies = nil
	return goal.GetID(), body
}

// connectingLink has alice use a link, and returns its id and the message about it.
func (e *calendarEnv) connectingLink() (string, []byte) {
	e.t.Helper()
	link, err := e.cal.CreateStartLink(e.rest(), "alice", models.CalendarProviderGoogle)
	require.NoError(e.t, err)
	token, err := url.Parse(link)
	require.NoError(e.t, err)
	stored, err := e.cal.StartLink(e.ctx, token.Query().Get("t"))
	require.NoError(e.t, err)
	ok, err := e.repos.StartToken.Claim(e.ctx, stored, e.now)
	require.NoError(e.t, err)
	require.True(e.t, ok)
	require.NoError(e.t, e.cal.Requeue(e.rest(), business.CalendarOp{UserID: "alice", LinkID: stored.GetID()}))
	op := e.ops.bodies[0]
	e.ops.bodies = nil
	return stored.GetID(), op
}

func (e *calendarEnv) waiting(goalID string) *models.Checkin {
	e.t.Helper()
	goal, err := e.repos.Goal.GetByID(e.ctx, goalID)
	require.NoError(e.t, err)
	return e.workOf(goal.UserID, goalID)
}

func (e *calendarEnv) workOf(user, id string) *models.Checkin {
	e.t.Helper()
	rows, err := e.repos.Checkin.ListByGoal(e.ctx, user, id)
	require.NoError(e.t, err)
	for _, c := range rows {
		if c.Kind == models.CheckinCalendar {
			return c
		}
	}
	e.t.Fatal("no calendar work")
	return nil
}

// Work that has to wait leaves the queue, whoever and whatever holds it up, and a
// timer brings it back.
func (s *InboundSuite) TestWaitingWorkLeavesTheQueue() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		away := otherCalendar{&fakeCalendar{events: map[string]calendar.Event{}}}
		for range 30 {
			away.fail = append(away.fail, &calendar.ThrottledError{RetryAfter: 3 * time.Minute})
		}
		e.cal.Providers[models.CalendarProviderMicrosoft] = away
		e.worker.Planner, e.worker.RetryFor = e.planner, 0
		worker := conversation.NewBookingWorker(e.worker)

		began := time.Now()
		var held []string
		for i := range 10 { // many people, and one with many goals
			id, op := e.agreedBy(fmt.Sprintf("user-%d", i), models.CalendarProviderMicrosoft, "Write")
			require.NoError(t, worker.Handle(e.ctx, nil, op), "acknowledged")
			again, op := e.agreedBy("mallory", models.CalendarProviderMicrosoft, fmt.Sprintf("Goal %d", i))
			require.NoError(t, worker.Handle(e.ctx, nil, op), "acknowledged")
			held = append(held, id, again)
		}
		id, op := e.agreedBy("bob", models.CalendarProviderGoogle, "Write")
		require.NoError(t, worker.Handle(e.ctx, nil, op))
		require.Len(t, e.google.events, 1)
		require.Equal(t, models.CheckinCancelled, e.waiting(id).Status, "done")
		require.Less(t, time.Since(began), 15*time.Second, "nobody was waited for")

		for _, goalID := range held {
			c := e.waiting(goalID)
			require.Equal(t, models.CheckinScheduled, c.Status)
			require.Equal(t, models.IngestPending, c.IngestStatus)
			require.Equal(t, tenantID, c.TenantID)
			require.GreaterOrEqual(t, c.DueAt.Sub(e.now), 3*time.Minute-time.Second, "as asked")
			require.Less(t, c.DueAt.Sub(e.now), 4*time.Minute)
			require.NoError(t, e.repos.Checkin.MarkIngested(e.ctx, c.GetID(), c.Version))
		}

		// Agreeing once more adds no message, and planning check-ins ends no work.
		c := e.waiting(held[0])
		at := e.now.Add(3 * time.Hour)
		_, err := e.coach.AcceptProposal(e.rest(), c.UserID, held[0], "", 0, &at)
		require.NoError(t, err)
		require.Empty(t, e.ops.bodies)
		require.NoError(t, e.planner.PlanGoal(e.ctx, held[0]))
		require.Equal(t, c.Version, e.waiting(held[0]).Version)

		// Nor does the end of the goal, whose event is to be removed.
		ended, err := e.repos.Goal.GetByID(e.ctx, held[1])
		require.NoError(t, err)
		ended.Status = models.GoalStatusCompleted
		_, err = e.repos.Goal.Update(e.ctx, ended, "status")
		require.NoError(t, err)
		require.NoError(t, e.planner.PlanGoal(e.ctx, held[1]))
		require.Equal(t, models.CheckinScheduled, e.waiting(held[1]).Status)

		e.now = c.DueAt
		away.fail = nil
		result, err := e.firer.Fire(e.ctx, c.GetID(), c.Version)
		require.NoError(t, err)
		require.Equal(t, conversation.FireQueued, result)
		require.Len(t, e.ops.bodies, 1)
		require.NoError(t, worker.Handle(e.ctx, nil, e.ops.bodies[0]))
		require.Len(t, away.events, 1)
		require.Equal(t, models.CheckinCancelled, e.waiting(held[0]).Status)
		result, err = e.firer.Fire(e.ctx, c.GetID(), c.Version)
		require.NoError(t, err)
		require.Equal(t, conversation.FireStale, result)
	})
}

// A person has only so much calendar work going on at a time; the rest waits for its
// timer. Without one it stays on the queue.
func (s *InboundSuite) TestOnePersonsWorkIsCapped() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		for i := range 3 {
			_, err := e.repos.CalendarWork.Begin(e.ctx,
				business.CalendarOp{UserID: "alice", GoalID: fmt.Sprintf("busy-%d", i)}.Work(), e.now)
			require.NoError(t, err)
		}
		e.google.stuck = true // would not return
		id, op := e.agreedBy("alice", models.CalendarProviderGoogle, "One more")
		require.Error(t, conversation.NewBookingWorker(e.worker).Handle(e.ctx, nil, op))
		e.worker.Planner = e.planner
		require.NoError(t, conversation.NewBookingWorker(e.worker).Handle(e.ctx, nil, op))
		c := e.waiting(id)
		require.Equal(t, models.CheckinScheduled, c.Status)
		require.GreaterOrEqual(t, c.DueAt.Sub(e.now), time.Minute-time.Second)

		// What was left behind by a crash does not count for ever.
		e.google.stuck = false
		e.now = e.now.Add(6 * time.Minute)
		require.NoError(t, conversation.NewBookingWorker(e.worker).Handle(e.ctx, nil, op))
		require.Len(t, e.google.events, 1)

		// The same for a message about a calendar that is still being connected.
		link, op := e.connectingLink()
		require.NoError(t, conversation.NewBookingWorker(e.worker).Handle(e.ctx, nil, op))
		c = e.workOf("alice", link)
		require.Equal(t, models.CheckinScheduled, c.Status)
		require.NoError(t, e.cal.Resume(e.ctx, c))
		require.JSONEq(t, string(op), string(e.ops.bodies[0]))
	})
}

// watchedWork counts the workers on each piece of work.
type watchedWork struct {
	repository.CalendarWorkRepository

	mu           sync.Mutex
	active, most map[string]int
}

func (w *watchedWork) Begin(ctx context.Context, work *models.Checkin, now time.Time) (*models.Checkin, error) {
	w.mu.Lock() // so that what is counted is in the order it happened
	defer w.mu.Unlock()
	begun, err := w.CalendarWorkRepository.Begin(ctx, work, now)
	if begun != nil {
		w.active[begun.GoalID]++
		w.most[begun.GoalID] = max(w.most[begun.GoalID], w.active[begun.GoalID])
	}
	return begun, err
}

func (w *watchedWork) End(ctx context.Context, begun *models.Checkin, now time.Time) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.active[begun.GoalID]--
	return w.CalendarWorkRepository.End(ctx, begun, now)
}

// Someone who keeps agreeing on other times for one goal keeps one worker busy, and
// the last time counts.
func (s *InboundSuite) TestOneWorkerForAGoal() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		work := &watchedWork{
			CalendarWorkRepository: e.repos.CalendarWork, active: map[string]int{}, most: map[string]int{},
		}
		e.cal.Work = work
		e.google.slow = 20 * time.Millisecond
		e.worker.Planner, e.worker.RetryFor = e.planner, 10*time.Second
		worker := conversation.NewBookingWorker(e.worker)
		id, op := e.agreedBy("alice", models.CalendarProviderGoogle, "Write")
		_, bobs := e.agreedBy("bob", models.CalendarProviderGoogle, "Read")

		var wg sync.WaitGroup
		deliver := func(body []byte) {
			wg.Go(func() { assert.NoError(t, worker.Handle(e.ctx, nil, body)) })
		}
		deliver(op)
		var last time.Time
		for i := range 50 {
			last = e.now.Add(time.Duration(60+i) * time.Minute)
			_, err := e.coach.AcceptProposal(e.rest(), "alice", id, "", 0, &last)
			require.NoError(t, err)
			deliver(op) // as if each accept had sent one
			if i == 10 {
				deliver(bobs)
			}
		}
		for {
			wg.Wait()
			bodies := e.ops.take()
			if len(bodies) == 0 {
				break
			}
			for _, body := range bodies {
				deliver(body)
			}
		}
		require.Equal(t, 1, work.most[id])
		require.Equal(t, models.CheckinCancelled, e.waiting(id).Status)
		require.Len(t, e.google.events, 2)
		starts := map[int64]bool{}
		for _, ev := range e.google.events {
			starts[ev.Start.Unix()] = true
		}
		require.True(t, starts[last.Unix()], "the last time")
		require.True(t, starts[e.now.Add(3*time.Hour).Unix()], "bob's")
	})
}

// A worker that is gone is replaced after a while. If it was only slow, it changes
// nothing any more.
func (s *InboundSuite) TestGoneWorkerIsReplaced() {
	s.run(func(t *testing.T, e *inboundEnv) {
		rows := e.repos.CalendarWork
		op := business.CalendarOp{UserID: "alice", GoalID: "g"}
		first, err := rows.Begin(e.ctx, op.Work(), e.now)
		require.NoError(t, err)
		refused, err := rows.Begin(e.ctx, op.Work(), e.now.Add(3*time.Minute))
		require.NoError(t, err)
		require.Nil(t, refused)
		later := e.now.Add(5 * time.Minute) // the first time the queue delivers it again
		second, err := rows.Begin(e.ctx, op.Work(), later)
		require.NoError(t, err)
		require.NotNil(t, second)

		more, err := rows.End(e.ctx, first, later)
		require.NoError(t, err)
		require.False(t, more)
		_, err = e.repos.Checkin.Schedule(e.ctx, first, "")
		require.ErrorIs(t, err, repository.ErrConflict)
		needed, err := rows.Queue(e.ctx, op.Work(), later, false)
		require.NoError(t, err)
		require.Nil(t, needed, "the second one is still at it")
		more, err = rows.End(e.ctx, second, later)
		require.NoError(t, err)
		require.True(t, more)
		needed, err = rows.Queue(e.ctx, op.Work(), later, false)
		require.NoError(t, err)
		require.Nil(t, needed, "End's caller sends the message")
		third, err := rows.Begin(e.ctx, op.Work(), later)
		require.NoError(t, err)
		more, err = rows.End(e.ctx, third, later)
		require.NoError(t, err)
		require.False(t, more)
	})
}

// lostAnswers stores the first Begin, but says that it failed.
type lostAnswers struct {
	repository.CalendarWorkRepository

	lost bool
}

func (w *lostAnswers) Begin(ctx context.Context, work *models.Checkin, now time.Time) (*models.Checkin, error) {
	begun, err := w.CalendarWorkRepository.Begin(ctx, work, now)
	if !w.lost {
		w.lost = true
		return nil, errors.New("connection reset")
	}
	return begun, err
}

// A worker that took up work without learning of it does not leave it to itself.
func (s *InboundSuite) TestBegunWithoutAnAnswer() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.worker.Planner, e.worker.RetryFor = e.planner, 10*time.Second
		worker := conversation.NewBookingWorker(e.worker)
		id, booking := e.agreedBy("alice", models.CalendarProviderGoogle, "Write")
		link, notice := e.connectingLink()
		for goalOrLink, op := range map[string][]byte{id: booking, link: notice} {
			e.cal.Work = &lostAnswers{CalendarWorkRepository: e.repos.CalendarWork}
			require.ErrorContains(t, worker.Handle(e.ctx, nil, op), "connection reset")
			e.now = e.now.Add(5 * time.Minute) // when the queue delivers it again
			require.NoError(t, worker.Handle(e.ctx, nil, op))
			require.Equal(t, models.CheckinCancelled, e.workOf("alice", goalOrLink).Status)
		}
		require.Len(t, e.google.events, 1)
	})
}

// Work whose timer could not be handed on stays on the queue.
func (s *InboundSuite) TestWaitNeedsItsTimer() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.worker.Planner = e.planner
		worker := conversation.NewBookingWorker(e.worker)
		_, op := e.agreedBy("alice", models.CalendarProviderGoogle, "Write")
		e.google.fail = []error{errors.New("unavailable")}
		e.queue.down = true
		require.ErrorContains(t, worker.Handle(e.ctx, nil, op), "broker down")
		require.NoError(t, worker.Handle(e.ctx, nil, op))
		require.Len(t, e.google.events, 1)
	})
}

// Connecting a calendar is a reason to look at once at what was waiting.
func (s *InboundSuite) TestConnectingWakesWaitingWork() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.worker.Planner = e.planner
		worker := conversation.NewBookingWorker(e.worker)
		id, op := e.agreedBy("alice", models.CalendarProviderGoogle, "Write")
		bobs, bobsOp := e.agreedBy("bob", models.CalendarProviderGoogle, "Read")
		for goalID, body := range map[string][]byte{id: op, bobs: bobsOp} {
			e.google.fail = []error{&calendar.ThrottledError{RetryAfter: 10 * time.Hour}}
			require.NoError(t, worker.Handle(e.ctx, nil, body))
			wait := e.waiting(goalID).DueAt.Sub(e.now)
			require.GreaterOrEqual(t, wait, 10*time.Hour-time.Second)
			require.LessOrEqual(t, wait, 10*time.Hour+3*time.Minute, "spread a little only")
		}

		authURL, err := e.cal.GetAuthURL("alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		parsed, err := url.Parse(authURL)
		require.NoError(t, err)
		e.now = e.now.Add(time.Minute)
		require.NoError(t, e.cal.HandleOAuthCallback(
			e.rest(), "alice", models.CalendarProviderGoogle, parsed.Query().Get("state"), "code"))
		require.WithinDuration(t, e.now, e.waiting(id).DueAt, time.Millisecond)
		require.Greater(t, e.waiting(bobs).DueAt.Sub(e.now), 9*time.Hour)
		bodies := e.ops.take()
		require.Len(t, bodies, 1)
		require.NoError(t, worker.Handle(e.ctx, nil, bodies[0]))
		require.Len(t, e.google.events, 1)
	})
}

// Without timers, work that has to wait stays on the queue, as one message however
// often the person asks again.
func (s *InboundSuite) TestOneMessageWaitsWithoutTimers() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.cal.NoTimers = true
		worker := conversation.NewBookingWorker(e.worker)
		id, op := e.agreedBy("alice", models.CalendarProviderGoogle, "Write")
		var last time.Time
		for i := range 30 {
			if i%10 == 0 { // it comes again, while the provider is given a rest
				e.google.fail = []error{&calendar.ThrottledError{RetryAfter: 5 * time.Minute}}
				require.Error(t, worker.Handle(e.ctx, nil, op))
			}
			last = e.now.Add(time.Duration(60+i) * time.Minute)
			_, err := e.coach.AcceptProposal(e.rest(), "alice", id, "", 0, &last)
			require.NoError(t, err)
			require.Empty(t, e.ops.take())
		}
		require.NoError(t, worker.Handle(e.ctx, nil, op))
		require.Len(t, e.google.events, 1)
		for _, ev := range e.google.events {
			require.True(t, last.Equal(ev.Start))
		}
	})
}

// Work that a message was lost for, or that a worker left behind, is queued again by
// maintenance, until it is done or there is nothing left that it is for.
func (s *InboundSuite) TestMaintenanceQueuesLostWork() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.worker.Planner = e.planner
		worker := conversation.NewBookingWorker(e.worker)
		requeued := func() int64 {
			report, err := conversation.NewMaintainer(conversation.MaintainerDeps{
				Planner: e.planner, Retention: e.repos.Retention, Workers: e.workers, Calendar: e.cal,
			}).Run(e.ctx)
			require.NoError(t, err)
			return report.Done[conversation.StepRequeue]
		}
		// One whose timer came late, and whose message was not sent by the next request.
		late, _ := e.agreedBy("alice", models.CalendarProviderGoogle, "Late")
		unsent, err := e.repos.CalendarWork.Queue(e.ctx, e.waiting(late), e.now.Add(11*time.Minute), false)
		require.NoError(t, err)
		require.Equal(t, models.IngestPending, unsent.IngestStatus)
		lost, _ := e.agreedBy("bob", models.CalendarProviderGoogle, "Lost")
		left, _ := e.agreedBy("carol", models.CalendarProviderGoogle, "Left")
		_, err = e.repos.CalendarWork.Begin(e.ctx, e.waiting(left), e.now)
		require.NoError(t, err)
		gone := business.CalendarOp{UserID: "dave", GoalID: xid.New().String()}
		_, err = e.repos.CalendarWork.Begin(e.ctx, gone.Work(), e.now)
		require.NoError(t, err)

		e.now = e.now.Add(9 * time.Minute)
		require.Zero(t, requeued(), "they may still come")
		e.now = e.now.Add(13 * time.Minute)
		require.EqualValues(t, 4, requeued())
		require.Equal(t, tenantID, e.waiting(lost).TenantID)
		bodies := e.ops.take()
		require.Len(t, bodies, 4)
		for _, body := range bodies {
			require.NoError(t, worker.Handle(e.ctx, nil, body))
		}
		for _, id := range []string{late, lost, left} {
			require.Equal(t, models.CheckinCancelled, e.waiting(id).Status, "done")
		}
		e.now = e.now.Add(11 * time.Minute)
		require.Zero(t, requeued())
	})
}
