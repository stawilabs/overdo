package conversation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/queue"
	"github.com/rs/xid"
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

func (f *fakeCalendar) Account(context.Context, *calendar.OAuthTokens) (string, error) {
	return "alice@example.com", nil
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
type calendarQueue struct{ bodies [][]byte }

func (q *calendarQueue) Publish(_ context.Context, ref string, payload any, _ ...map[string]string) error {
	if ref != business.CalendarQueue {
		return errors.New("unexpected queue " + ref)
	}
	raw, err := json.Marshal(payload)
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
			Goals: e.repos.Goal, Events: e.events, Queue: e.ops,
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
		require.Equal(t, "That time just filled up — how about today 14:00?", e.told().text)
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
		{"no room", "That time just filled up, and I see no free time in the coming days. " +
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
