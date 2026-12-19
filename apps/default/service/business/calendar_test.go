package business_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/xid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

// connect stores a connection of userID's with Google.
func (e *env) connect(ctx context.Context, t *testing.T, userID string) {
	t.Helper()
	require.NoError(t, e.repos.OAuthToken.Prepare(ctx, userID, models.CalendarProviderGoogle, "c1"))
}

// booker is alice with a calendar that is connected and follows her goals.
type booker struct {
	*env
	t      *testing.T
	ctx    context.Context
	google *fakeGoogle
	cal    *business.CalendarService
	coach  *business.CoachService
	goals  *business.GoalService
}

func (e *env) booker(ctx context.Context, t *testing.T) *booker {
	t.Helper()
	b := &booker{env: e, t: t, ctx: ctx, google: newFakeGoogle()}
	b.cal = e.replica(b.google, time.Millisecond)
	authorize(t, b.cal)
	_, err := e.prefs.Update(ctx, "alice", &business.PreferencesUpdate{WorkingDays: []int{0, 1, 2, 3, 4, 5, 6}})
	require.NoError(t, err)
	b.noTimers(false)
	return b
}

// noTimers is for a service without conversations.
func (b *booker) noTimers(without bool) {
	deps := b.cal.CalendarDeps
	deps.NoTimers = without
	b.cal = business.NewCalendarService(deps)
	events := b.cal.Follow(b.repos.Event)
	b.coach = business.NewCoachService(events, b.repos.Goal, b.repos.LLMUsage, b.llm, b.cal, 0)
	b.goals = business.NewGoalService(b.repos.Goal, events)
}

// tomorrow is a time within working hours, which are from 9 to 17 in UTC.
func tomorrow(hour, minute int) time.Time {
	y, m, d := time.Now().UTC().Date()
	return time.Date(y, m, d+1, hour, minute, 0, 0, time.UTC)
}

// goal creates a goal with an open step, and returns both ids.
func (b *booker) goal(title string) (string, string) {
	b.t.Helper()
	goal, err := b.goals.CreateGoal(b.ctx, "alice", title, "")
	require.NoError(b.t, err)
	proposal, err := b.coach.ProposeNextAction(b.ctx, "alice", goal.GetID(), "")
	require.NoError(b.t, err)
	return goal.GetID(), proposal.TaskEventID
}

func (b *booker) accept(goalID string, at time.Time) *business.AcceptResult {
	b.t.Helper()
	result, err := b.coach.AcceptProposal(b.ctx, "alice", goalID, "", 30, &at)
	require.NoError(b.t, err)
	return result
}

// book carries out what is agreed for the goal, the way its queue's worker does.
func (b *booker) book(goalID string) *business.Booking {
	b.t.Helper()
	booking, err := b.cal.Sync(b.ctx, goalID)
	require.NoError(b.t, err)
	if booking != nil {
		require.NoError(b.t, b.cal.Settle(b.ctx, booking))
	}
	return booking
}

// taken returns what is on the calendar queue, which a worker has dealt with then.
func (b *booker) taken() []business.CalendarOp {
	b.t.Helper()
	ops := b.queue.take()
	for _, op := range ops {
		work, err := b.repos.CalendarWork.Begin(b.ctx, op.Work(), time.Now())
		require.NoError(b.t, err)
		_, err = b.repos.CalendarWork.End(b.ctx, work, time.Now())
		require.NoError(b.t, err)
	}
	return ops
}

// events returns how many events of a type the goal has.
func (b *booker) count(goalID, eventType string) int {
	b.t.Helper()
	events, err := b.repos.Event.ListAllByGoal(b.ctx, goalID)
	require.NoError(b.t, err)
	return countType(events, eventType)
}

func (b *booker) entries(goalID string) []*models.CalendarEntry {
	b.t.Helper()
	entries, err := b.repos.CalendarEntry.ListByGoal(b.ctx, goalID)
	require.NoError(b.t, err)
	return entries
}

func (s *Suite) TestCalendarConnectScheduleCancel() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		err := b.cal.HandleOAuthCallback(ctx, "alice", models.CalendarProviderGoogle,
			stateFor(t, b.cal, "mallory"), "good-code")
		require.ErrorIs(t, err, business.ErrInvalidState, "a link started by someone else is refused")
		_, err = e.repos.OAuthToken.GetByUserAndProvider(ctx, "mallory", models.CalendarProviderGoogle)
		require.True(t, repository.IsNotFound(err), "nothing was attached to mallory")
		stored, err := e.repos.OAuthToken.GetByUserAndProvider(ctx, "alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		require.NotContains(t, stored.AccessToken, "access-1", "tokens are encrypted at rest")

		id, _ := b.goal("Run a marathon")
		b.accept(id, tomorrow(10, 0))
		require.Empty(t, b.google.live(), "nobody waits for the calendar")
		require.Empty(t, b.book(id).Reason)
		live := b.google.live()
		require.Len(t, live, 1)
		require.Equal(t, "Outline Run a marathon", live[0].Summary)
		upcoming, err := b.cal.ListUpcoming(ctx, "alice", 10)
		require.NoError(t, err)
		require.Len(t, upcoming, 1)

		b.taken()
		require.NoError(t, b.coach.RejectProposal(ctx, "alice", id, "", "plans changed"))
		require.Equal(t, []business.CalendarOp{{UserID: "alice", GoalID: id}}, b.taken())
		require.Nil(t, b.book(id))
		require.Empty(t, b.google.live(), "the calendar block is removed")
		upcoming, err = b.cal.ListUpcoming(ctx, "alice", 10)
		require.NoError(t, err)
		require.Empty(t, upcoming)

		require.NoError(t, b.cal.Disconnect(ctx, "alice", models.CalendarProviderGoogle))
		_, err = e.repos.OAuthToken.GetByUserAndProvider(ctx, "alice", models.CalendarProviderGoogle)
		require.True(t, repository.IsNotFound(err))
		id, _ = b.goal("Swim")
		require.Equal(t, business.SchedulingNone, b.accept(id, tomorrow(11, 0)).Scheduling)
		require.Empty(t, b.taken())
		require.Nil(t, b.book(id))
	})
}

// What was agreed is booked at exactly that time and for that long, once, however
// often it is accepted, queued or carried out.
func (s *Suite) TestAcceptEnqueuesExactSlot() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		at := tomorrow(13, 20)
		id, task := b.goal("Write")
		want := business.CalendarOp{UserID: "alice", GoalID: id, TaskEventID: task, Start: &at, Minutes: 30}

		e.queue.err = errors.New("broker down")
		turn := business.WithTurnKey(ctx, "turn-1", turnStart)
		_, err := b.coach.AcceptProposal(turn, "alice", id, "", 30, &at)
		require.ErrorIs(t, err, business.ErrTryAgain)
		e.queue.err = nil
		turn = business.WithTurnKey(ctx, "turn-1", turnStart)
		result, err := b.coach.AcceptProposal(turn, "alice", id, "", 30, &at)
		require.NoError(t, err)
		require.Equal(t, business.SchedulingPending, result.Scheduling)
		require.Equal(t, []business.CalendarOp{want}, e.queue.take(), "an accept that did not get that far queues it")
		require.Equal(t, business.SchedulingPending, b.accept(id, at).Scheduling)
		require.Empty(t, e.queue.take(), "one message for it is enough")
		require.Equal(t, 1, b.count(id, models.EventTaskAccepted))

		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				booking, syncErr := e.replica(b.google, time.Millisecond).Sync(ctx, id)
				if syncErr == nil && booking != nil {
					assert.Empty(t, booking.Reason)
				}
			})
		}
		wg.Wait()
		require.Empty(t, b.book(id).Reason)
		require.Nil(t, b.book(id), "it is settled")
		live := b.google.live()
		require.Len(t, live, 1)
		require.True(t, at.Equal(live[0].Start))
		require.True(t, at.Add(30*time.Minute).Equal(live[0].End))
		require.Equal(t, 1, b.count(id, models.EventCalendarCreated))

		id, _ = b.goal("Read")
		result, err = b.coach.AcceptProposal(ctx, "alice", id, "", 30, nil)
		require.NoError(t, err)
		require.Equal(t, business.SchedulingNone, result.Scheduling, "no time, nothing to book")
		require.Empty(t, e.queue.take())
	})
}

// Without maintenance, what ends a step is refused while its event cannot be queued
// for removal, and making the request again does all of it.
func (s *Suite) TestEndingWaitsForTheQueue() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		b.noTimers(true)
		for name, end := range map[string]func(id string) error{
			"rejected": func(id string) error { return b.coach.RejectProposal(ctx, "alice", id, "", "") },
			"done":     func(id string) error { return b.coach.CompleteSession(ctx, "alice", id, "", 30, "", true) },
			"goal completed": func(id string) error {
				_, err := b.goals.TransitionGoal(ctx, "alice", id, models.GoalStatusCompleted, "")
				return err
			},
		} {
			id, _ := b.goal(name)
			b.accept(id, tomorrow(10, 0))
			require.Empty(t, b.book(id).Reason, name)
			b.taken()
			e.queue.err = errors.New("broker down")
			require.ErrorIs(t, end(id), business.ErrTryAgain, name)
			e.queue.err = nil
			require.NoError(t, end(id), name)
			require.NotEmpty(t, b.taken(), name)
			require.Nil(t, b.book(id), name)
			require.Empty(t, b.google.live(), name)
			require.LessOrEqual(t, b.count(id, models.EventSessionCompleted), 1, name)
			if name == "goal completed" {
				require.Equal(t, 1, b.count(id, models.EventGoalCompleted))
				require.NoError(t, end(id))
				require.Equal(t, 1, b.count(id, models.EventGoalCompleted))
			}
		}

		// With maintenance, it goes on.
		b.noTimers(false)
		id, _ := b.goal("maintained")
		b.accept(id, tomorrow(10, 0))
		require.Empty(t, b.book(id).Reason)
		b.taken()
		e.queue.err = errors.New("broker down")
		require.NoError(t, b.coach.RejectProposal(ctx, "alice", id, "", ""))
	})
}

// A request that ends between noting its message and sending it, with no chance to
// take that back, does not keep the next one from sending it.
func (s *Suite) TestUnsentMessageIsSentByTheRepeat() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		for _, without := range []bool{false, true} {
			b.noTimers(without)
			id, _ := b.goal(strconv.FormatBool(without))
			at := tomorrow(10, 0)
			request, cancel := context.WithCancel(ctx)
			e.queue.during = cancel
			_, err := b.coach.AcceptProposal(request, "alice", id, "", 30, &at)
			require.ErrorIs(t, err, business.ErrTryAgain)
			e.queue.during = nil
			require.Empty(t, e.queue.take())
			require.Equal(t, business.SchedulingPending, b.accept(id, at).Scheduling)
			require.Len(t, e.queue.take(), 1)

			b.accept(id, at)
			require.Empty(t, e.queue.take(), "one that was sent is enough")

			// Without conversations nothing brings back work that waits for a timer.
			require.NoError(t, b.waits(id, models.IngestDone, time.Now().Add(time.Hour), time.Now()))
			b.accept(id, at)
			require.Len(t, e.queue.take(), map[bool]int{false: 0, true: 1}[without])
		}

		// The same for work whose timer is not there.
		b.noTimers(false)
		id, _ := b.goal("Read")
		at := tomorrow(12, 0)
		b.accept(id, at)
		e.queue.take()
		for _, c := range []struct {
			ingest   string
			due, set time.Duration
			sent     int
		}{
			{models.IngestDone, time.Hour, -time.Hour, 0},
			{models.IngestDone, -time.Hour, -time.Hour, 1},
			{models.IngestPending, time.Hour, 0, 0},
			{models.IngestPending, time.Hour, -time.Hour, 1},
		} {
			require.NoError(t, b.waits(id, c.ingest, time.Now().Add(c.due), time.Now().Add(c.set)))
			b.accept(id, at)
			require.Len(t, e.queue.take(), c.sent, "%+v", c)
		}
	})
}

// waits makes the work for a goal wait for a timer.
func (b *booker) waits(goalID, ingest string, due, set time.Time) error {
	return b.pool.DB(b.ctx, false).
		Table(models.Checkin{}.TableName()).
		Where("goal_id = ? AND kind = ?", goalID, models.CheckinCalendar).
		Updates(map[string]any{
			"status": models.CheckinScheduled, "ingest_status": ingest, "due_at": due, "modified_at": set,
		}).
		Error
}

// A step accepted for another time moves, and back again.
func (s *Suite) TestAcceptForAnotherTimeMovesTheEvent() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		for _, at := range []time.Time{tomorrow(10, 0), tomorrow(10, 15), tomorrow(10, 0)} {
			require.True(t, at.Equal(*b.accept(id, at).ScheduledAt))
			require.Empty(t, b.book(id).Reason, "its own earlier event is not in the way")
			live := b.google.live()
			require.Len(t, live, 1)
			require.True(t, at.Equal(live[0].Start))
		}
		again, err := b.coach.AcceptProposal(ctx, "alice", id, "", 0, nil)
		require.NoError(t, err)
		require.True(t, tomorrow(10, 0).Equal(*again.ScheduledAt), "without a time nothing changes")
		require.Equal(t, 3, b.count(id, models.EventTaskAccepted))
		require.Len(t, b.entries(id), 1)
	})
}

// Whatever ends a step takes its event out of the calendar, and nothing else.
func (s *Suite) TestEndedStepsLeaveTheCalendar() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		b.google.events["theirs"] = &googleEvent{Start: tomorrow(16, 0), End: tomorrow(16, 30)}
		for name, end := range map[string]func(goalID string) error{
			"replaced": func(id string) error {
				_, err := b.coach.ProposeNextAction(ctx, "alice", id, "")
				return err
			},
			"done early": func(id string) error { return b.coach.CompleteSession(ctx, "alice", id, "", 20, "", true) },
			"goal completed": func(id string) error {
				_, err := b.goals.TransitionGoal(ctx, "alice", id, models.GoalStatusCompleted, "")
				return err
			},
			"goal given up": func(id string) error {
				_, err := b.goals.TransitionGoal(ctx, "alice", id, models.GoalStatusAbandoned, "")
				return err
			},
		} {
			id, _ := b.goal(name)
			b.accept(id, tomorrow(10, 0))
			require.Empty(t, b.book(id).Reason, name)
			require.Len(t, b.google.live(), 2)
			b.taken()
			require.NoError(t, end(id), name)
			require.Len(t, b.taken(), 1, name)
			require.Nil(t, b.book(id))
			require.Len(t, b.google.live(), 1, name)
			require.Equal(t, models.CalendarStatusCancelled, b.entries(id)[0].Status)
		}
		require.False(t, b.google.events["theirs"].Removed)
	})
}

func (s *Suite) TestTakenSlotOffersNext() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, task := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		// Busy from now until tomorrow 11:30, but for what cannot hold 30 minutes.
		b.google.busy = []calendar.TimeSlot{
			{Start: time.Now().Add(-time.Hour), End: tomorrow(10, 10)},
			{Start: tomorrow(10, 30), End: tomorrow(11, 30)},
		}
		booking := b.book(id)
		require.Equal(t, models.ReasonSlotTaken, booking.Reason)
		require.NotNil(t, booking.NextSlot)
		require.True(t, tomorrow(11, 30).Equal(*booking.NextSlot), booking.NextSlot)
		require.Empty(t, b.google.live(), "never moved without asking")
		failed, err := e.repos.Event.LatestByGoalAndType(ctx, id, models.EventCalendarSyncFailed)
		require.NoError(t, err)
		var payload models.CalendarSyncFailedPayload
		require.NoError(t, json.Unmarshal(failed.Payload, &payload))
		require.Equal(t, "slot_taken", payload.Reason)
		require.Equal(t, task, payload.TaskEventID)
		require.True(t, booking.NextSlot.Equal(*payload.NextSlot))

		b.accept(id, *booking.NextSlot)
		require.Empty(t, b.book(id).Reason)
		require.Len(t, b.google.live(), 1)
	})
}

func (s *Suite) TestDailyEventCap() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		// In Auckland, tomorrow's working hours are on two days of UTC.
		_, err := e.prefs.Update(ctx, "alice", &business.PreferencesUpdate{Timezone: "Pacific/Auckland"})
		require.NoError(t, err)
		loc, err := time.LoadLocation("Pacific/Auckland")
		require.NoError(t, err)
		y, m, d := time.Now().In(loc).Date()
		at := func(day, hour int) time.Time { return time.Date(y, m, d+day, hour, 0, 0, 0, loc) }

		var ids []string
		for i, hour := range []int{9, 10, 15, 16} {
			id, _ := b.goal(strconv.Itoa(i))
			b.accept(id, at(2, hour))
			require.Empty(t, b.book(id).Reason)
			ids = append(ids, id)
		}
		// Fill up tomorrow, so that the next free time is after the full day.
		b.google.busy = []calendar.TimeSlot{{Start: time.Now().Add(-time.Hour), End: at(2, 0)}}
		id, _ := b.goal("one too many")
		b.accept(id, at(2, 12))
		booking := b.book(id)
		require.Equal(t, models.ReasonDayFull, booking.Reason)
		require.True(t, at(3, 9).Equal(*booking.NextSlot), booking.NextSlot)
		require.Len(t, b.google.live(), 4)
		suggested, err := b.cal.SuggestSlot(ctx, "alice", 30)
		require.NoError(t, err)
		require.True(t, at(3, 9).Equal(*suggested), "a full day is not suggested either")

		require.NoError(t, b.coach.RejectProposal(ctx, "alice", ids[0], "", ""))
		require.Nil(t, b.book(ids[0]))
		b.accept(id, at(2, 13))
		require.Empty(t, b.book(id).Reason, "there is room again")
	})
}

func (s *Suite) TestOutsideWorkingHoursIsNotBooked() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		for name, at := range map[string]time.Time{
			"before": tomorrow(8, 45), "past the end": tomorrow(16, 45), "night": tomorrow(23, 0),
		} {
			id, _ := b.goal(name)
			b.accept(id, at)
			booking := b.book(id)
			require.Equal(t, models.ReasonOutsideHours, booking.Reason, name)
			require.NotNil(t, booking.NextSlot)
		}
		require.Empty(t, b.google.live())
	})
}

// A throttled booking is not given up: it fails, so that it comes again, and makes
// no call before its time.
func (s *Suite) TestThrottledOpRedelivers() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		b.google.answer = func(string, string) *http.Response {
			return status(http.StatusTooManyRequests, "Retry-After", "1")
		}
		var throttled *calendar.ThrottledError
		_, err := b.cal.Sync(ctx, id)
		require.ErrorAs(t, err, &throttled)
		require.Equal(t, time.Second, throttled.RetryAfter)
		b.google.answer = nil
		require.Zero(t, b.count(id, models.EventCalendarSyncFailed))
		require.Empty(t, b.book(id).Reason)
		require.Len(t, b.google.live(), 1)
		last := len(b.google.began) - 1
		require.GreaterOrEqual(t, b.google.began[last-1].Sub(b.google.began[last-2]), 900*time.Millisecond)
	})
}

func (s *Suite) TestRevokedConnection() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		b.google.revoked = true
		booking := b.book(id)
		require.Equal(t, models.ReasonDisconnected, booking.Reason)
		var row models.OAuthToken
		require.NoError(t, e.pool.DB(ctx, false).Where("user_id = ?", "alice").First(&row).Error)
		require.Equal(t, models.ConnectionRevoked, row.Status)
		require.Empty(t, row.AccessToken+row.RefreshToken)
		require.Equal(t, 1, b.count(id, models.EventCalendarSyncFailed))
		require.Equal(t, business.SchedulingNone, b.accept(id, tomorrow(11, 0)).Scheduling)
	})
}

// Agreeing to the same time again, after it could not be booked, is a new agreement.
func (s *Suite) TestAcceptingAgainAfterAFailure() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		at := tomorrow(10, 0)
		id, _ := b.goal("Write")
		b.accept(id, at)
		b.google.revoked = true
		require.Equal(t, models.ReasonDisconnected, b.book(id).Reason)

		b.google.revoked = false
		authorize(t, b.cal)
		b.taken()
		require.Equal(t, business.SchedulingPending, b.accept(id, at).Scheduling)
		require.Len(t, b.taken(), 1)
		require.Equal(t, 2, b.count(id, models.EventTaskAccepted))
		b.accept(id, at)
		require.Equal(t, 2, b.count(id, models.EventTaskAccepted), "this one is still to be booked")
		require.Empty(t, b.book(id).Reason)
		require.Len(t, b.google.live(), 1)
		b.accept(id, at)
		require.Equal(t, 2, b.count(id, models.EventTaskAccepted), "and is booked now")

		// Also without naming the time once more.
		b.google.live()[0].Removed = true
		entry := b.entries(id)[0]
		entry.Status, entry.Reason = models.CalendarStatusFailed, models.ReasonRemoved
		require.NoError(t, e.repos.CalendarEntry.Save(ctx, entry))
		_, err := b.coach.AcceptProposal(ctx, "alice", id, "", 0, nil)
		require.NoError(t, err)
		require.Empty(t, b.book(id).Reason)
		require.Len(t, b.google.live(), 1)
	})
}

// The person is told that the connection is over also when that comes out while an
// event is removed.
func (s *Suite) TestRevokedWhileRemoving() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		require.Empty(t, b.book(id).Reason)
		require.NoError(t, b.coach.RejectProposal(ctx, "alice", id, "", ""))
		b.google.revoked = true
		booking := b.book(id)
		require.Equal(t, models.ReasonDisconnected, booking.Reason)
		_, err := xid.FromString(booking.MessageID)
		require.NoError(t, err)
		require.Nil(t, b.book(id))
	})
}

// What the person has to know of an event that stays is returned until it is
// settled, whatever was agreed since and wherever an attempt stops.
func (s *Suite) TestRefusedRemovalIsNotForgotten() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		refuse := func(method, _ string) *http.Response {
			if method == http.MethodDelete {
				return status(http.StatusForbidden)
			}
			return nil
		}
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		require.Empty(t, b.book(id).Reason)
		b.accept(id, tomorrow(11, 0))
		b.google.answer = refuse
		first, err := b.cal.Sync(ctx, id)
		require.NoError(t, err)
		require.Equal(t, models.ReasonNotRemoved, first.Reason)
		b.accept(id, tomorrow(12, 0)) // before that was sent
		again := b.book(id)
		require.Equal(t, first.MessageID, again.MessageID, "the same message")
		require.True(t, tomorrow(10, 0).Equal(again.Start))
		moved := b.book(id)
		require.Empty(t, moved.Reason)
		require.True(t, tomorrow(12, 0).Equal(moved.Start))
		require.NotEqual(t, first.MessageID, moved.MessageID)
		require.Nil(t, b.book(id))

		// A booking that found the connection over, and then another time.
		b.google.answer = nil
		lost, _ := b.goal("Read")
		b.accept(lost, tomorrow(14, 0))
		b.google.revoked = true
		booking, err := b.cal.Sync(ctx, lost)
		require.NoError(t, err)
		require.Equal(t, models.ReasonDisconnected, booking.Reason)
		b.accept(lost, tomorrow(15, 0))
		require.Equal(t, models.ReasonDisconnected, b.book(lost).Reason)
		require.Nil(t, b.book(lost))

		// The other events stay too, which is not the same message again.
		require.NoError(t, b.coach.RejectProposal(ctx, "alice", id, "", ""))
		require.Equal(t, models.ReasonNotRemoved, b.book(id).Reason)
		require.Nil(t, b.book(id))
	})
}

// A process that dies between finding out that a connection is over and storing
// that does not keep it from the person.
func (s *Suite) TestLostConnectionSurvivesACrash() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		b.google.revoked = true
		crashing := business.NewCalendarService(b.cal.CalendarDeps)
		crashing.Entries = &failingEntries{CalendarEntryRepository: e.repos.CalendarEntry, failAt: 2}
		_, err := crashing.Sync(ctx, id)
		require.ErrorIs(t, err, errCrash)
		require.Equal(t, models.ReasonDisconnected, b.book(id).Reason)
	})
}

// Someone who disconnected a calendar knows that.
func (s *Suite) TestDisconnectIsNoLoss() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		booked, _ := b.goal("Read")
		b.accept(booked, tomorrow(9, 0))
		require.Empty(t, b.book(booked).Reason)
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		b.google.answer = func(string, string) *http.Response { return status(http.StatusInternalServerError) }
		_, err := b.cal.Sync(ctx, id)
		require.Error(t, err)
		require.NoError(t, b.cal.Disconnect(ctx, "alice", models.CalendarProviderGoogle))
		require.Equal(t, models.ReasonNotConnected, b.book(id).Reason)
		require.NoError(t, b.coach.RejectProposal(ctx, "alice", booked, "", ""))
		require.Nil(t, b.book(booked))
	})
}

// Wherever an attempt stops, the next one ends with one event and one outcome.
func (s *Suite) TestBookingSurvivesACrash() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		saves := &failingEntries{CalendarEntryRepository: e.repos.CalendarEntry}
		for failAt := 1; failAt <= 4; failAt++ { // reserve, before and after the event, settle
			id, _ := b.goal("Write " + strconv.Itoa(failAt))
			b.accept(id, tomorrow(9+failAt, 0))
			saves.failAt, saves.saves = failAt, 0
			crashing := business.NewCalendarService(b.cal.CalendarDeps)
			crashing.Entries = saves
			booking, err := crashing.Sync(ctx, id)
			if err == nil {
				err = crashing.Settle(ctx, booking)
			}
			require.ErrorIs(t, err, errCrash, "save %d", failAt)

			again := b.book(id)
			require.NotNil(t, again, "the person was not told yet")
			require.Empty(t, again.Reason)
			require.Len(t, b.google.live(), failAt)
			require.Equal(t, 1, b.count(id, models.EventCalendarCreated))
			if booking != nil {
				require.Equal(t, booking.MessageID, again.MessageID, "the same message")
			}
		}
	})
}

// A step that ends while it is being booked is not left in the calendar.
func (s *Suite) TestStepEndsWhileItIsBooked() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		b.taken()
		rejected := false
		var rejectErr, busyErr error
		b.google.answer = func(method, path string) *http.Response {
			if method == http.MethodPost && strings.HasSuffix(path, "/events") && !rejected {
				rejected = true
				rejectErr = b.coach.RejectProposal(ctx, "alice", id, "", "")
				_, busyErr = b.cal.Sync(ctx, id)
			}
			return nil
		}
		b.book(id)
		require.True(t, rejected)
		require.NoError(t, rejectErr)
		require.ErrorIs(t, busyErr, business.ErrBookingBusy)
		require.Len(t, b.taken(), 1, "so the removal is queued")
		require.Nil(t, b.book(id))
		require.Empty(t, b.google.live())
	})
}

// An event that was created when its entry had gone to another time is removed, even
// if that does not work at once.
func (s *Suite) TestEventWithoutAnEntryIsRemoved() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		taken, failed := false, false
		var takeErr error
		b.google.answer = func(method, _ string) *http.Response {
			if method == http.MethodPost && len(b.google.events) == 0 && !taken {
				entries, err := e.repos.CalendarEntry.ListByGoal(ctx, id)
				if taken = err == nil && len(entries) == 1 && entries[0].Version > 1; !taken {
					return nil // only the look-up so far
				}
				// Another worker, long after this one seemed to be gone.
				b.accept(id, tomorrow(11, 0))
				var latest *models.Event
				latest, takeErr = e.repos.Event.LatestByGoalAndType(ctx, id, models.EventTaskAccepted)
				if takeErr != nil {
					return nil
				}
				entries[0].AcceptedEventID, entries[0].StartsAt = latest.GetID(), tomorrow(11, 0)
				entries[0].EndsAt = tomorrow(11, 30)
				takeErr = e.repos.CalendarEntry.Save(ctx, entries[0])
			}
			if method == http.MethodDelete && !failed {
				failed = true
				return status(http.StatusInternalServerError)
			}
			return nil
		}
		_, err := b.cal.Sync(ctx, id)
		require.Error(t, err)
		require.NoError(t, takeErr)
		require.True(t, taken && failed)
		require.Len(t, b.google.live(), 1)
		require.Len(t, b.entries(id), 2)

		require.Empty(t, b.book(id).Reason)
		live := b.google.live()
		require.Len(t, live, 1)
		require.True(t, tomorrow(11, 0).Equal(live[0].Start), "what is agreed")
	})
}

// A time that another goal is just being booked for is taken, before the calendar
// shows it.
func (s *Suite) TestTimeOfAnotherBookingIsTaken() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		first, _ := b.goal("Write")
		second, _ := b.goal("Run")
		b.accept(first, tomorrow(10, 0))
		b.accept(second, tomorrow(10, 15))
		asked := false
		var live []*models.CalendarEntry
		var err error
		b.google.answer = func(method, path string) *http.Response {
			if method == http.MethodPost && strings.HasSuffix(path, "/events") && !asked {
				asked = true
				live, err = e.repos.CalendarEntry.ListLive(ctx, "alice", tomorrow(0, 0), tomorrow(23, 0))
			}
			return nil
		}
		require.Empty(t, b.book(first).Reason)
		require.True(t, asked)
		require.NoError(t, err)
		require.Len(t, live, 1, "it counts while it is being created")
		clear(b.google.events) // as if it did not show yet
		require.Equal(t, models.ReasonSlotTaken, b.book(second).Reason)
	})
}

// An answer that will not change ends the booking, after one request.
func (s *Suite) TestPermanentAnswersEndTheBooking() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		refuse := func(code int, reason string) func(string, string) *http.Response {
			return func(string, string) *http.Response {
				return reply(code, map[string]any{"error": map[string]any{
					"code": code, "errors": []map[string]string{{"reason": reason}},
				}})
			}
		}
		unknown := func(string, string) *http.Response {
			return reply(http.StatusOK, map[string]any{"calendars": map[string]any{
				"primary": map[string]any{"errors": []map[string]string{{"reason": "notFound"}}},
			}})
		}
		for name, answer := range map[string]func(string, string) *http.Response{
			"400": refuse(400, "invalid"), "403": refuse(403, "forbidden"), "404": refuse(404, "notFound"),
			"410": refuse(410, "gone"), "unknown calendar": unknown,
		} {
			id, _ := b.goal(name)
			b.accept(id, tomorrow(10, 0))
			b.google.answer = answer
			before := b.google.count("")
			booking := b.book(id)
			require.NotNil(t, booking, name)
			require.Equal(t, models.ReasonUnusable, booking.Reason, name)
			require.Nil(t, b.book(id), name)
			require.Equal(t, before+1, b.google.count(""), name)
			require.Equal(t, 1, b.count(id, models.EventCalendarSyncFailed), name)
			b.google.answer = nil
		}
		for name, code := range map[string]int{"500": 500, "502": 502} {
			id, _ := b.goal(name)
			b.accept(id, tomorrow(10, 0))
			b.google.answer = refuse(code, "backendError")
			_, err := b.cal.Sync(ctx, id)
			require.Error(t, err, name)
			b.google.answer = nil
			require.Zero(t, b.count(id, models.EventCalendarSyncFailed), name)
			require.Empty(t, b.book(id).Reason, name)
			require.NoError(t, b.coach.RejectProposal(ctx, "alice", id, "", ""))
			require.Nil(t, b.book(id))
		}

		// The same when the tokens are refused, unless that is for now or Overdo's fault.
		expire := func() {
			require.NoError(t, e.pool.DB(ctx, false).Table("oauth_tokens").Where("user_id = ?", "alice").
				Update("expires_at", time.Now().Add(-time.Hour)).Error)
		}
		for _, tc := range []struct {
			code   int
			reason string
			want   string
		}{
			{400, "invalid_request", models.ReasonUnusable}, {401, "unauthorized_client", models.ReasonUnusable},
			{401, "invalid_client", ""}, {408, "", ""}, {429, "", ""}, {500, "", ""},
		} {
			id, _ := b.goal("tokens " + strconv.Itoa(tc.code) + tc.reason)
			b.accept(id, tomorrow(10, 0))
			expire()
			b.google.answer = func(string, string) *http.Response {
				return reply(tc.code, map[string]any{"error": tc.reason})
			}
			booking, err := b.cal.Sync(ctx, id)
			b.google.answer = nil
			if tc.want == "" {
				require.Error(t, err, tc)
				time.Sleep(2 * time.Second) // what a 429 without a time may ask for
				booking, err = b.cal.Sync(ctx, id)
			}
			require.NoError(t, err, tc)
			require.NoError(t, b.cal.Settle(ctx, booking))
			require.Equal(t, tc.want, booking.Reason, tc)
			require.NoError(t, b.coach.RejectProposal(ctx, "alice", id, "", ""))
			require.Nil(t, b.book(id))
		}

		// The same when the event is refused, or cannot be removed.
		id, _ := b.goal("remove")
		b.accept(id, tomorrow(10, 0))
		require.Empty(t, b.book(id).Reason)
		require.NoError(t, b.coach.RejectProposal(ctx, "alice", id, "", ""))
		b.google.answer = refuse(403, "forbidden")
		before := b.google.count("")
		require.Equal(t, models.ReasonNotRemoved, b.book(id).Reason)
		require.Nil(t, b.book(id))
		require.Equal(t, before+1, b.google.count(""))

		// Connecting again goes back to the account's main calendar.
		b.google.answer = nil
		_, err := e.prefs.Update(ctx, "alice", &business.PreferencesUpdate{CalendarID: "someone-elses"})
		require.NoError(t, err)
		id, _ = b.goal("other calendar")
		b.accept(id, tomorrow(12, 0))
		require.Equal(t, models.ReasonUnusable, b.book(id).Reason)
		authorize(t, b.cal)
		b.accept(id, tomorrow(12, 15))
		require.Empty(t, b.book(id).Reason)
	})
}

// A time that passes before it could be booked is said to have passed, unless the
// event is there after all.
// forgetfulEntries fails the first look at a goal's entries after one was taken over.
type forgetfulEntries struct {
	repository.CalendarEntryRepository

	conflict, failed bool
}

func (f *forgetfulEntries) Save(ctx context.Context, entry *models.CalendarEntry) error {
	err := f.CalendarEntryRepository.Save(ctx, entry)
	f.conflict = f.conflict || errors.Is(err, repository.ErrConflict)
	return err
}

func (f *forgetfulEntries) ListByGoal(ctx context.Context, goalID string) ([]*models.CalendarEntry, error) {
	if f.conflict && !f.failed {
		f.failed = true
		return nil, errCrash
	}
	return f.CalendarEntryRepository.ListByGoal(ctx, goalID)
}

// An event is removed too if another worker gave up the same acceptance while it was
// being created, and if the database fails just then.
func (s *Suite) TestEventOfAnEndedBookingIsRemoved() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		taken := false
		var takeErr error
		b.google.answer = func(method, _ string) *http.Response {
			if method == http.MethodPost && !taken {
				entries, err := e.repos.CalendarEntry.ListByGoal(ctx, id)
				if taken = err == nil && len(entries) == 1 && entries[0].Version > 1; taken {
					at := time.Now()
					entries[0].Status, entries[0].Reason = models.CalendarStatusFailed, models.ReasonDayFull
					entries[0].SettledAt = &at
					takeErr = e.repos.CalendarEntry.Save(ctx, entries[0])
				}
			}
			return nil
		}
		entries := &forgetfulEntries{CalendarEntryRepository: e.repos.CalendarEntry}
		deps := b.cal.CalendarDeps
		deps.Entries = entries
		booking, err := business.NewCalendarService(deps).Sync(ctx, id)
		require.NoError(t, err)
		require.Nil(t, booking)
		require.NoError(t, takeErr)
		require.True(t, taken && entries.failed)
		require.NotEmpty(t, b.google.events, "it was created")
		require.Empty(t, b.google.live())
	})
}

// Who connects a calendar after the agreed time hears nothing about that time.
func (s *Suite) TestNoNewsOfATimeBeforeConnecting() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		require.NoError(t, b.cal.DisconnectAll(ctx, "alice"))
		id, _ := b.goal("Write")
		require.Equal(t, business.SchedulingNone, b.accept(id, tomorrow(10, 0)).Scheduling)
		later := business.NewCalendarService(b.cal.CalendarDeps)
		later.Now = func() time.Time { return tomorrow(10, 1) }
		authorize(t, later)
		booking, err := later.Sync(ctx, id)
		require.NoError(t, err)
		require.Nil(t, booking)
		require.Empty(t, b.entries(id))
	})
}

func (s *Suite) TestTooLateToBook() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		later := business.NewCalendarService(b.cal.CalendarDeps)
		later.Now = func() time.Time { return tomorrow(10, 1) }

		tried, _ := b.goal("tried")
		b.accept(tried, tomorrow(10, 0))
		b.google.answer = func(string, string) *http.Response { return status(http.StatusInternalServerError) }
		_, err := b.cal.Sync(ctx, tried)
		require.Error(t, err)
		waited, _ := b.goal("waited")
		b.accept(waited, tomorrow(10, 0))
		for _, id := range []string{tried, waited} {
			booking, syncErr := later.Sync(ctx, id)
			require.NoError(t, syncErr)
			require.NotNil(t, booking)
			require.Equal(t, models.ReasonTooLate, booking.Reason)
			require.NoError(t, later.Settle(ctx, booking))
		}
		b.google.answer = nil

		created, _ := b.goal("created")
		b.accept(created, tomorrow(10, 0))
		crashing := business.NewCalendarService(b.cal.CalendarDeps)
		crashing.Entries = &failingEntries{CalendarEntryRepository: e.repos.CalendarEntry, failAt: 3}
		_, err = crashing.Sync(ctx, created)
		require.ErrorIs(t, err, errCrash)
		booking, err := later.Sync(ctx, created)
		require.NoError(t, err)
		require.Empty(t, booking.Reason)
	})
}

// An event that an earlier try created counts, whatever the person's hours and day
// look like by now.
func (s *Suite) TestCreatedEventOutlivesNewHours() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		crashing := business.NewCalendarService(b.cal.CalendarDeps)
		crashing.Entries = &failingEntries{CalendarEntryRepository: e.repos.CalendarEntry, failAt: 3}
		_, err := crashing.Sync(ctx, id)
		require.ErrorIs(t, err, errCrash)
		require.Len(t, b.google.live(), 1)

		hours := "11:00"
		_, err = e.prefs.Update(ctx, "alice", &business.PreferencesUpdate{WorkingHoursStart: hours})
		require.NoError(t, err)
		require.Empty(t, b.book(id).Reason)
		require.Equal(t, 1, b.count(id, models.EventCalendarCreated))
	})
}

// However far ahead a block is, the calendar is asked only for the days that are
// searched and for the block itself.
func (s *Suite) TestFarBlocksAskForLittle() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		tooFar := time.Now().AddDate(0, 0, 91)
		_, err := b.coach.AcceptProposal(ctx, "alice", id, "", 30, &tooFar)
		require.ErrorIs(t, err, business.ErrTooFarAhead)
		require.ErrorIs(t, err, business.ErrInvalidArgument)
		require.Zero(t, b.count(id, models.EventTaskAccepted))

		at := tomorrow(10, 0).AddDate(0, 0, 88)
		b.accept(id, at)
		require.Empty(t, b.book(id).Reason)
		require.Equal(t, []time.Duration{30 * time.Minute}, b.google.ranges)

		taken, _ := b.goal("Run")
		b.google.ranges = nil
		b.accept(taken, at)
		require.Equal(t, models.ReasonSlotTaken, b.book(taken).Reason)
		require.Len(t, b.google.ranges, 1, "what is stored already says so")
		require.LessOrEqual(t, b.google.ranges[0], 15*24*time.Hour+time.Hour)

		// One that was stored before there was a limit ends as well.
		old, task := b.goal("Old")
		far := tomorrow(10, 0).AddDate(2, 0, 0)
		raw, err := json.Marshal(models.TaskAcceptedPayload{TaskEventID: task, ScheduledAt: &far, DurationMinutes: 30})
		require.NoError(t, err)
		goal, err := e.repos.Goal.GetByID(ctx, old)
		require.NoError(t, err)
		seq, err := e.repos.Event.NextSeq(ctx, old)
		require.NoError(t, err)
		event := &models.Event{UserID: "alice", GoalID: old, Type: models.EventTaskAccepted, Payload: raw, Seq: seq}
		event.CopyPartitionInfo(&goal.BaseModel)
		require.NoError(t, e.repos.Event.Append(ctx, event))
		b.google.ranges = nil
		require.Empty(t, b.book(old).Reason)
		require.Equal(t, []time.Duration{30 * time.Minute}, b.google.ranges)
	})
}

// An event that the person deleted stays deleted.
func (s *Suite) TestRemovedEventIsNotBookedAgain() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		id, _ := b.goal("Write")
		b.accept(id, tomorrow(10, 0))
		_, err := b.cal.Sync(ctx, id)
		require.NoError(t, err)
		b.google.live()[0].Removed = true
		entry := b.entries(id)[0]
		entry.Status, entry.ExternalEventID = models.CalendarStatusBooking, ""
		require.NoError(t, e.repos.CalendarEntry.Save(ctx, entry))
		require.Equal(t, models.ReasonRemoved, b.book(id).Reason)
		require.Empty(t, b.google.live())
	})
}

// Maintenance finds what never reached the queue, and nothing else.
func (s *Suite) TestMissedCalendarWorkIsFound() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		b := e.booker(ctx, t)
		missed, _ := b.goal("accepted")
		b.accept(missed, tomorrow(10, 0))
		done, _ := b.goal("booked")
		b.accept(done, tomorrow(11, 0))
		b.book(done)
		ended, _ := b.goal("ended")
		b.accept(ended, tomorrow(12, 0))
		b.book(ended)
		require.NoError(t, b.coach.RejectProposal(ctx, "alice", ended, "", ""))
		untimed, _ := b.goal("no time")
		_, err := b.coach.AcceptProposal(ctx, "alice", untimed, "", 0, nil)
		require.NoError(t, err)
		other, err := e.goals.CreateGoal(ctx, "bob", "no calendar", "")
		require.NoError(t, err)
		_, err = e.coach.ProposeNextAction(ctx, "bob", other.GetID(), "")
		require.NoError(t, err)
		at := tomorrow(10, 0)
		_, err = e.coach.AcceptProposal(ctx, "bob", other.GetID(), "", 0, &at)
		require.NoError(t, err)

		b.taken()
		now := time.Now()
		n, err := b.cal.SyncMissed(ctx, now.Add(-2*time.Hour), now.Add(-time.Minute), 100)
		require.NoError(t, err)
		require.Zero(t, n, "what just happened may be on its way")
		n, err = b.cal.SyncMissed(ctx, now.Add(-2*time.Hour), now.Add(time.Minute), 100)
		require.NoError(t, err)
		require.EqualValues(t, 2, n)
		require.ElementsMatch(t, []business.CalendarOp{
			{UserID: "alice", GoalID: missed}, {UserID: "alice", GoalID: ended},
		}, b.taken())
	})
}

var errCrash = errors.New("crashed")

// failingEntries fails one of the writes, like a process that dies there.
type failingEntries struct {
	repository.CalendarEntryRepository
	failAt, saves int
}

func (r *failingEntries) Save(ctx context.Context, entry *models.CalendarEntry) error {
	if r.saves++; r.saves == r.failAt {
		return errCrash
	}
	return r.CalendarEntryRepository.Save(ctx, entry)
}

// Every request for a person, whatever it is for and whichever replica makes it,
// waits for the one before it and keeps its distance.
func (s *Suite) TestCallsForOnePersonAreSpaced() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		const interval = 100 * time.Millisecond
		google := newFakeGoogle()
		google.delay = 20 * time.Millisecond
		authorize(t, e.replica(google, interval))

		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				_, err := e.replica(google, interval).SuggestSlot(ctx, "alice", 30)
				assert.NoError(t, err)
			})
		}
		wg.Wait()
		require.Len(t, google.began, 5, "the code exchange counts too")
		require.Equal(t, 1, google.most, "one request at a time")
		for i := 1; i < len(google.began); i++ {
			// Less the time between taking the turn and sending.
			require.Greater(t, google.began[i].Sub(google.began[i-1]), interval/2)
		}

		// A call that had to wait for its replica's limiter counts from then on.
		limiter := calendar.NewLimiter(1/(3*interval).Seconds(), 1)
		require.NoError(t, limiter.Wait(ctx))
		busy, idle := e.limitedReplica(google, interval, limiter), e.replica(google, interval)
		before := len(google.began)
		_, err := busy.SuggestSlot(ctx, "alice", 30)
		require.NoError(t, err)
		_, err = idle.SuggestSlot(ctx, "alice", 30)
		require.NoError(t, err)
		require.Greater(t, google.began[before+1].Sub(google.began[before]), interval*9/10)
	})
}

// releasesFail is a database that is away for a while when a call ends.
type releasesFail struct {
	repository.OAuthTokenRepository
	left int
}

func (r *releasesFail) ReleaseCall(
	ctx context.Context, userID, provider string, reservedUntil, next time.Time,
) error {
	if r.left > 0 {
		r.left--
		return errCrash
	}
	return r.OAuthTokenRepository.ReleaseCall(ctx, userID, provider, reservedUntil, next)
}

// What the provider asked for reaches the other replicas also when storing it fails
// at first.
func (s *Suite) TestRetryAfterIsStoredInTheEnd() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		google := newFakeGoogle()
		authorize(t, e.replica(google, time.Millisecond))
		google.answer = func(string, string) *http.Response {
			return status(http.StatusTooManyRequests, "Retry-After", "3600")
		}
		deps := e.replica(google, time.Millisecond).CalendarDeps
		deps.Connections = &releasesFail{e.repos.OAuthToken, 2}
		var throttled *calendar.ThrottledError
		_, err := business.NewCalendarService(deps).SuggestSlot(ctx, "alice", 30)
		require.ErrorAs(t, err, &throttled)
		row, err := e.repos.OAuthToken.Get(ctx, "alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		require.Greater(t, time.Until(row.NextAllowedAt), 59*time.Minute)

		// Without such a wish the call's lease is enough.
		google.answer = nil
		require.NoError(t, e.repos.OAuthToken.ReleaseCall(ctx, "alice", "google", row.NextAllowedAt, time.Now()))
		failing := &releasesFail{e.repos.OAuthToken, 1}
		deps.Connections = failing
		began := time.Now()
		_, err = business.NewCalendarService(deps).SuggestSlot(ctx, "alice", 30)
		require.NoError(t, err)
		require.Zero(t, failing.left)
		require.Less(t, time.Since(began), 400*time.Millisecond)
	})
}

// What a provider asks one replica to wait for, the others keep to as well, also
// when the person connects again.
func (s *Suite) TestRetryAfterHoldsOnAllReplicas() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		google := newFakeGoogle()
		one, other := e.replica(google, time.Millisecond), e.replica(google, time.Millisecond)
		authorize(t, one)
		google.answer = func(string, string) *http.Response {
			return status(http.StatusTooManyRequests, "Retry-After", "120")
		}
		var throttled *calendar.ThrottledError
		_, err := one.SuggestSlot(ctx, "alice", 30)
		require.ErrorAs(t, err, &throttled)
		require.Equal(t, 2*time.Minute, throttled.RetryAfter)

		google.answer = nil
		made := len(google.requests)
		_, err = other.SuggestSlot(ctx, "alice", 30)
		require.ErrorAs(t, err, &throttled)
		require.InDelta(t, 120, throttled.RetryAfter.Seconds(), 5)
		require.NoError(t, other.Disconnect(ctx, "alice", models.CalendarProviderGoogle))
		err = other.HandleOAuthCallback(ctx, "alice", models.CalendarProviderGoogle,
			stateFor(t, other, "alice"), "good-code")
		require.ErrorAs(t, err, &throttled)
		require.Len(t, google.requests, made)
	})
}

// An access token that is refused is replaced once; when that does not help the
// connection is over and its tokens are gone.
func (s *Suite) TestRefusedTokens() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		google := newFakeGoogle()
		cal := e.replica(google, time.Millisecond)
		authorize(t, cal)
		google.access = "another"
		_, err := cal.SuggestSlot(ctx, "alice", 30)
		require.NoError(t, err)
		require.Equal(t, 2, google.count("POST /token"), "the code, and one refresh")

		google.answer = func(_, path string) *http.Response {
			if path == "/token" {
				return nil
			}
			return status(http.StatusUnauthorized)
		}
		_, err = cal.SuggestSlot(ctx, "alice", 30)
		require.ErrorIs(t, err, calendar.ErrRevoked)
		require.Equal(t, 3, google.count("POST /token"))
		var row models.OAuthToken
		require.NoError(t, e.pool.DB(ctx, false).Where("user_id = ?", "alice").First(&row).Error)
		require.Equal(t, models.ConnectionRevoked, row.Status)
		require.Empty(t, row.AccessToken+row.RefreshToken)

		google.answer = nil
		authorize(t, cal)
		_, err = cal.SuggestSlot(ctx, "alice", 30)
		require.NoError(t, err, "connecting again makes it work")
	})
}

// A code that the app brings is not stored after a disconnect either.
func (s *Suite) TestDisconnectStopsTheApp() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		google := newFakeGoogle()
		cal := e.replica(google, time.Millisecond)
		var disconnectErr error
		google.answer = func(_, path string) *http.Response {
			if path == "/token" {
				disconnectErr = cal.Disconnect(ctx, "alice", models.CalendarProviderGoogle)
			}
			return nil
		}
		err := cal.HandleOAuthCallback(ctx, "alice", models.CalendarProviderGoogle,
			stateFor(t, cal, "alice"), "good-code")
		require.ErrorIs(t, err, business.ErrInvalidState)
		require.NoError(t, disconnectErr)
		_, err = e.repos.OAuthToken.GetByUserAndProvider(ctx, "alice", models.CalendarProviderGoogle)
		require.True(t, repository.IsNotFound(err))
		google.answer = nil
		authorize(t, cal)
	})
}

// A refresh that ends late leaves the tokens of a newer connection alone.
func (s *Suite) TestLateRefreshKeepsNewerTokens() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		e.connect(ctx, t, "alice")
		save := func(refresh, replaces string) bool {
			t.Helper()
			saved, err := e.repos.OAuthToken.SaveTokens(ctx, &models.OAuthToken{
				UserID: "alice", Provider: models.CalendarProviderGoogle, AccessToken: "a", RefreshToken: refresh,
				ExpiresAt: time.Now().Add(time.Hour),
			}, replaces)
			require.NoError(t, err)
			return saved
		}
		require.True(t, save("first", ""))
		require.True(t, save("newer", ""))
		require.False(t, save("late", "first"))
		ended, err := e.repos.OAuthToken.End(ctx, "alice", models.CalendarProviderGoogle,
			models.ConnectionRevoked, "first")
		require.NoError(t, err)
		require.False(t, ended)
		stored, err := e.repos.OAuthToken.GetByUserAndProvider(ctx, "alice", models.CalendarProviderGoogle)
		require.NoError(t, err)
		require.Equal(t, "newer", stored.RefreshToken)
	})
}

// Only one replica at a time may call a provider for a person, and not again
// before the interval is over or the provider allows it.
func (s *Suite) TestReserveCallSpacing() {
	s.run(0, func(t *testing.T, ctx context.Context, e *env) {
		google := string(models.CalendarProviderGoogle)
		now := time.Now().UTC().Truncate(time.Microsecond)
		reserve := func(userID string, at time.Time) bool {
			t.Helper()
			ok, err := e.repos.OAuthToken.ReserveCall(ctx, userID, google, at, time.Second)
			require.NoError(t, err)
			return ok
		}
		require.False(t, reserve("alice", now), "there is no connection")
		e.connect(ctx, t, "alice")
		e.connect(ctx, t, "bob")

		var won atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if ok, err := e.repos.OAuthToken.ReserveCall(ctx, "alice", google, now, time.Second); err == nil && ok {
					won.Add(1)
				}
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, won.Load())
		require.True(t, reserve("bob", now), "another person is not affected")
		require.False(t, reserve("alice", now.Add(999*time.Millisecond)))
		require.True(t, reserve("alice", now.Add(time.Second)))

		release := func(reservedUntil, next time.Time) {
			t.Helper()
			require.NoError(t, e.repos.OAuthToken.ReleaseCall(ctx, "alice", google, reservedUntil, next))
		}
		release(now, now)
		require.False(t, reserve("alice", now.Add(time.Second)), "a call that lost its turn frees nobody else's")
		release(now.Add(2*time.Second), now.Add(1500*time.Millisecond))
		require.True(t, reserve("alice", now.Add(1500*time.Millisecond)))
		release(now, now.Add(time.Hour))
		require.False(t, reserve("alice", now.Add(59*time.Minute)), "but what the provider asked for counts")
		require.True(t, reserve("alice", now.Add(time.Hour)))
	})
}
