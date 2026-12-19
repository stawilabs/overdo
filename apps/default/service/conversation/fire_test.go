package conversation_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
)

const (
	resultStale       = "stale"
	resultCancelled   = "cancelled"
	resultRescheduled = "rescheduled"
	resultSent        = "sent"
	resultMissed      = "missed"
)

// morningOffset is the person's own share of the hour after 08:00.
func morningOffset(userID string) time.Duration {
	h := fnv.New32a()
	_, _ = h.Write([]byte(userID))
	return time.Duration(h.Sum32()%3600) * time.Second
}

// fire is Trustage calling when the check-in is due.
func (e *inboundEnv) fire(c *models.Checkin) (string, error) {
	e.t.Helper()
	if e.now.Before(c.DueAt) {
		e.now = c.DueAt
	}
	return e.firer.Fire(e.ctx, c.GetID(), c.Version)
}

func (e *inboundEnv) fires(c *models.Checkin, want string) {
	e.t.Helper()
	got, err := e.fire(c)
	require.NoError(e.t, err)
	require.Equal(e.t, want, got)
}

// moveDue makes the check-in due at another time, and it that time now.
func (e *inboundEnv) moveDue(c *models.Checkin, at time.Time) *models.Checkin {
	e.t.Helper()
	require.NoError(e.t, e.db.DB(e.ctx, false).Model(&models.Checkin{}).
		Where("id = ?", c.GetID()).UpdateColumn("due_at", at).Error)
	e.now = at
	return e.stored(c)
}

func (e *inboundEnv) stored(c *models.Checkin) *models.Checkin {
	e.t.Helper()
	row, err := e.repos.Checkin.Get(e.ctx, c.GetID())
	require.NoError(e.t, err)
	return row
}

// lastActivity dates everything that happened to the goal.
func (e *inboundEnv) lastActivity(goalID string, at time.Time) {
	e.t.Helper()
	require.NoError(e.t, e.db.DB(e.ctx, false).Model(&models.Event{}).
		Where("goal_id = ?", goalID).UpdateColumn("created_at", at).Error)
}

// checkins returns the messages Overdo started.
func (e *inboundEnv) checkins() []sentMessage {
	var out []sentMessage
	for _, m := range e.messenger.Sent() {
		if m.template != "" {
			out = append(out, m)
		}
	}
	return out
}

// lastSaid is the text of the last message as the conversation remembers it.
func (e *inboundEnv) lastSaid() string {
	e.t.Helper()
	var turns []struct {
		Overdo string `json:"overdo"`
	}
	require.NoError(e.t, json.Unmarshal(e.state().Turns, &turns))
	require.NotEmpty(e.t, turns)
	return turns[len(turns)-1].Overdo
}

// block has alice agree to a step an hour from now.
func (e *inboundEnv) block() (string, string, *models.Checkin) {
	e.t.Helper()
	e.llm.steps = []string{"Outline chapter 2."}
	e.start()
	goalID := e.goal("Finish my thesis").GetID()
	at := e.now.Add(time.Hour)
	task := e.accept(goalID, &at)
	return goalID, task, e.planned(goalID, models.CheckinBlockStart)
}

func (s *InboundSuite) TestFireSendsDueCheckin() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID, task, c := e.block()
		e.fires(c, resultSent)

		sent := e.checkins()
		require.Len(t, sent, 1)
		require.Equal(t, "overdo_block_start", sent[0].template)
		require.Equal(t, "alice", sent[0].userID)
		require.Equal(t, "chat", sent[0].channel)
		require.Equal(t, map[string]string{
			"goal": "Finish my thesis", "step": "outline chapter 2, about 45 min",
		}, sent[0].vars)
		require.Equal(t, "It's time for “Finish my thesis”: outline chapter 2, about 45 min.\n"+
			"When you're done, reply with the minutes you put in, like “30”.", e.lastSaid())

		row := e.stored(c)
		require.Equal(t, models.CheckinSent, row.Status)
		require.Equal(t, sent[0].id, row.MessageID)
		require.NotNil(t, row.SentAt)

		followUp := e.planned(goalID, models.CheckinBlockFollowup)
		require.Equal(t, task, followUp.SlotKey)
		require.WithinDuration(t, c.DueAt.Add(75*time.Minute), followUp.DueAt, 0, "half an hour after 45 minutes")
		require.Len(t, e.queue.of(followUp.GetID()), 1)

		e.fires(c, resultSent)
		require.Len(t, e.checkins(), 1, "fired again")
		require.Len(t, e.queue.of(followUp.GetID()), 1)

		e.fires(followUp, resultSent)
		require.Equal(t, "How did it go with “Finish my thesis”? The step was: outline chapter 2.\n"+
			"If you got to it, reply with the minutes, like “30”. If not, that's fine: "+
			"say “next” and we'll find something smaller.", e.lastSaid())
		require.Contains(t, e.say("alice", "30"), "Nice, 30 min on “Finish my thesis”.")
	})
}

func (s *InboundSuite) TestStaleTimerIsNoop() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID, _, c := e.block()
		old := *c
		old.Version = c.Version + 1
		e.fires(&old, resultStale)
		e.fires(&models.Checkin{BaseModel: old.BaseModel}, resultStale)
		unknown, err := e.firer.Fire(e.ctx, util.IDString(), 1)
		require.NoError(t, err)
		require.Equal(t, resultStale, unknown)

		e.transition(goalID, models.GoalStatusCompleted)
		e.fires(c, resultStale)
		require.Empty(t, e.checkins())
	})
}

func (s *InboundSuite) TestWindowAcrossDST() {
	s.run(func(t *testing.T, e *inboundEnv) {
		london, err := time.LoadLocation("Europe/London")
		require.NoError(t, err)
		require.NoError(t, e.starter.Start(e.rest(), "alice", "Europe/London", "chat"))
		goalID := e.goal("Run").GetID()

		// The last Sunday of March: 01:30 UTC is half an hour into summer time.
		sunday := time.Date(time.Now().Year()+1, time.March, 31, 1, 30, 0, 0, time.UTC)
		sunday = sunday.AddDate(0, 0, -int(sunday.Weekday()))
		c := e.moveDue(e.planned(goalID, models.CheckinStalled), sunday)
		e.fires(c, resultRescheduled)

		row := e.stored(c)
		require.Equal(t, models.CheckinScheduled, row.Status)
		require.Equal(t, c.Version+1, row.Version)
		eight := time.Date(sunday.Year(), time.March, sunday.Day(), 8, 0, 0, 0, london)
		require.Equal(t, 7, eight.UTC().Hour())
		require.WithinDuration(t, eight.Add(morningOffset("alice")), row.DueAt, 0)
		timers := e.queue.of(c.GetID())
		require.Equal(t, row.Version, timers[len(timers)-1].Version)
		require.Empty(t, e.checkins())

		e.fires(c, resultStale)
		e.fires(row, resultSent)
	})
}

// The window opens at 08:00 and closes at 20:00, whatever the day.
func (s *InboundSuite) TestWindowEdges() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		c := e.planned(goalID, models.CheckinStalled)
		at := func(day, hour, minute int) time.Time {
			return time.Date(e.now.Year(), e.now.Month(), day, hour, minute, 0, 0, nextTuesdayNoon(t).Location())
		}
		today := e.now.Day()
		for _, tt := range []struct{ due, next time.Time }{
			{at(today, 7, 59), at(today, 8, 0)},
			{at(today, 20, 0), at(today+1, 8, 0)},
		} {
			c = e.moveDue(c, tt.due)
			e.fires(c, resultRescheduled)
			c = e.stored(c)
			require.WithinDuration(t, tt.next.Add(morningOffset("alice")), c.DueAt, 0)
		}
		e.fires(e.moveDue(c, at(today+1, 19, 59)), resultSent)
	})
}

// statuses returns those of the goal's check-ins, by kind.
func (e *inboundEnv) statuses(goalID string, kinds ...string) []string {
	e.t.Helper()
	var out []string
	for _, kind := range kinds {
		out = append(out, e.planned(goalID, kind).Status)
	}
	return out
}

// Without a timezone there is no knowing when the person may be written to, so
// the timers end rather than look again every day. Setting it brings them back.
func (s *InboundSuite) TestNoTimezoneEndsTimers() {
	s.run(func(t *testing.T, e *inboundEnv) {
		require.NoError(t, e.starter.Start(e.rest(), "alice", "", "chat"))
		goalID, paused := e.goal("Run").GetID(), e.goal("Swim").GetID()
		kinds := []string{models.CheckinStalled, models.CheckinReviewDue}
		end := func() {
			t.Helper()
			for _, kind := range kinds {
				c := e.planned(goalID, kind)
				e.fires(c, resultCancelled)
				e.fires(c, resultStale)
				e.fires(e.stored(c), resultStale)
			}
			require.Equal(t, []string{models.CheckinCancelled, models.CheckinCancelled}, e.statuses(goalID, kinds...))
		}
		live := []string{models.CheckinScheduled, models.CheckinScheduled}
		end()
		e.fires(e.planned(paused, models.CheckinStalled), resultCancelled)
		e.transition(paused, models.GoalStatusPaused)

		// In chat, when the app opens the conversation, and over the API.
		e.llm.answers(map[string]business.Intent{"Nairobi": {Kind: "set_timezone", Timezone: "Africa/Nairobi"}})
		require.Contains(t, e.say("alice", "Nairobi"), "Nairobi time")
		require.Equal(t, live, e.statuses(goalID, kinds...))
		require.WithinDuration(t, e.now.Add(3*day+aliceJitter()), e.planned(goalID, models.CheckinStalled).DueAt,
			time.Second)
		require.Equal(t, models.CheckinCancelled, e.planned(paused, models.CheckinStalled).Status, "not active")

		unset := func() {
			t.Helper()
			for model, values := range map[any]map[string]any{
				&models.Conversation{}:    {"timezone_set": false},
				&models.UserPreferences{}: {"timezone": "UTC"},
			} {
				require.NoError(t, e.db.DB(e.ctx, false).Model(model).Where("1 = 1").UpdateColumns(values).Error)
			}
			end()
		}
		unset()
		require.NoError(t, e.starter.Start(e.rest(), "alice", "Africa/Nairobi", "chat"))
		require.Equal(t, live, e.statuses(goalID, kinds...))
		unset()
		_, err := e.prefs.Update(e.rest(), "alice", &business.PreferencesUpdate{Timezone: "Africa/Nairobi"})
		require.NoError(t, err)
		require.Equal(t, live, e.statuses(goalID, kinds...))
		unset()
		e.fail.next("schedule")
		_, err = e.prefs.Update(e.rest(), "alice", &business.PreferencesUpdate{Timezone: "Africa/Nairobi"})
		require.ErrorIs(t, err, errDatabase, "who sets it has to try again")
		require.Empty(t, e.checkins())
	})
}

func (s *InboundSuite) TestDailyCap() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		noon := e.now
		var last *models.Checkin
		for i := range 4 {
			c := e.moveDue(e.planned(e.goal(fmt.Sprintf("Goal %d", i)).GetID(), models.CheckinStalled), noon)
			if i < 3 {
				e.fires(c, resultSent)
				continue
			}
			e.fires(c, resultRescheduled)
			last = e.stored(c)
		}
		require.Len(t, e.checkins(), 3)
		tomorrow := time.Date(noon.Year(), noon.Month(), noon.Day()+1, 8, 0, 0, 0, noon.Location())
		require.WithinDuration(t, tomorrow.Add(morningOffset("alice")), last.DueAt, 0)
		e.fires(last, resultSent)
	})
}

// "stop" has no end, so the timers end too; "resume" brings them back.
func (s *InboundSuite) TestStoppedConversationEndsTimers() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		e.say("alice", "stop")
		e.fires(e.planned(goalID, models.CheckinStalled), resultCancelled)
		e.fires(e.planned(goalID, models.CheckinReviewDue), resultCancelled)

		e.fail.next("schedule")
		require.ErrorIs(t, e.deliver("m1", "alice", "resume"), errDatabase)
		require.NoError(t, e.deliver("m1", "alice", "resume"))
		require.WithinDuration(t, e.now.Add(3*day+aliceJitter()), e.planned(goalID, models.CheckinStalled).DueAt,
			time.Second)
		require.True(t, live(e.planned(goalID, models.CheckinReviewDue)))
		require.Empty(t, e.checkins())
	})
}

// A silence with an end is waited for, to the minute the person gave.
func (s *InboundSuite) TestSilenceWithAnEndIsWaitedFor() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		noon := e.now
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		at := func(days, hour int) time.Time {
			return time.Date(noon.Year(), noon.Month(), noon.Day()+days, hour, 0, 0, 0, noon.Location())
		}
		for _, tt := range []struct{ until, next time.Time }{
			{at(0, 14).Add(time.Millisecond), at(0, 14).Add(time.Second)},
			{at(3, 8), at(3, 8)},
			{at(3, 3), at(3, 8).Add(morningOffset("alice"))},
			{at(3, 20), at(4, 8).Add(morningOffset("alice"))},
		} {
			require.NoError(t, e.repos.Conversation.SetStatus(e.ctx, "alice", models.ConversationActive, &tt.until))
			c = e.moveDue(c, noon)
			e.fires(c, resultRescheduled)
			c = e.stored(c)
			require.WithinDuration(t, tt.next, c.DueAt, 0)
		}
		require.Empty(t, e.checkins())
		e.fires(c, resultSent)
	})
}

// A start that may not be said has no point later.
func (s *InboundSuite) TestSilencedBlockStartIsDropped() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID, _, c := e.block()
		e.say("alice", "stop")
		e.fires(c, resultCancelled)
		require.NoError(t, e.planner.PlanGoal(e.ctx, goalID))
		require.Equal(t, models.CheckinCancelled, e.stored(c).Status)
		require.Nil(t, e.checkin(goalID, models.CheckinBlockFollowup))
		require.Empty(t, e.checkins())
	})
}

func (s *InboundSuite) TestBlockStartIgnoresWindow() {
	s.run(func(t *testing.T, e *inboundEnv) {
		// Nobody knows the timezone either, and three were sent today.
		require.NoError(t, e.starter.Start(e.rest(), "alice", "", "chat"))
		goalID := e.goal("Run").GetID()
		at := time.Date(e.now.Year(), e.now.Month(), e.now.Day()+1, 2, 0, 0, 0, time.UTC)
		for range 3 {
			require.True(t, e.claim(&models.Checkin{UserID: "alice", Kind: models.CheckinStalled}, at))
		}
		e.accept(goalID, &at)
		e.fires(e.planned(goalID, models.CheckinBlockStart), resultSent)
		require.Len(t, e.checkins(), 1)
	})
}

// What a check-in is about can have ended without its timer noticing.
func (s *InboundSuite) TestBlockOnlyForTheAcceptedStep() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID, _, c := e.block()
		e.fail.next("cancel")
		e.propose(goalID) // takes the place of the accepted step
		require.Equal(t, models.CheckinScheduled, e.stored(c).Status)
		e.fires(c, resultCancelled)

		other := e.goal("Swim").GetID()
		at := e.now.Add(time.Hour)
		e.accept(other, &at)
		late := e.planned(other, models.CheckinBlockStart)
		e.now = at.Add(45 * time.Minute)
		e.fires(late, resultMissed)

		third := e.goal("Read").GetID()
		at = e.now.Add(time.Hour)
		e.accept(third, &at)
		started := e.planned(third, models.CheckinBlockStart)
		e.fires(started, resultSent)
		followUp := e.planned(third, models.CheckinBlockFollowup)
		e.accept(third, nil) // moved on, with no time: the block took place all the same
		e.fires(followUp, resultSent)
		require.Len(t, e.checkins(), 2)
	})
}

// The question is about the step of the block, and so is the answer, also when
// the next step is on the table already.
func (s *InboundSuite) TestFollowUpIsAboutItsOwnStep() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID, task, c := e.block()
		e.fires(c, resultSent)
		e.llm.steps = []string{"Draft section 2.1"}
		next := e.propose(goalID)
		e.fires(e.planned(goalID, models.CheckinBlockFollowup), resultSent)
		require.Contains(t, e.lastSaid(), "The step was: outline chapter 2.\n")

		e.llm.steps = []string{"Draft section 2.2"}
		require.Contains(t, e.say("alice", "30"), "Nice, 30 min on “Finish my thesis”.")
		events, err := e.repos.Event.ListAllByGoal(e.ctx, goalID)
		require.NoError(t, err)
		for _, ev := range events {
			if ev.Type == models.EventTaskCompleted || ev.Type == models.EventSessionCompleted {
				require.Contains(t, string(ev.Payload), task, ev.Type)
				require.NotContains(t, string(ev.Payload), next, ev.Type)
			}
		}
		require.Equal(t, 1, e.countEvents(goalID)[models.EventTaskCompleted])
	})
}

// After an outage a block is not announced as if it began now, but how it went
// is still asked.
func (s *InboundSuite) TestLateBlockStartIsSkipped() {
	for _, tt := range []struct {
		late time.Duration
		want string
	}{{15 * time.Minute, resultSent}, {15*time.Minute + time.Second, resultMissed}, {5 * time.Hour, resultMissed}} {
		late, want := tt.late, tt.want
		s.Run(late.String(), func() {
			s.run(func(t *testing.T, e *inboundEnv) {
				goalID, _, c := e.block()
				start := c.DueAt
				if want == resultMissed {
					// It died after the start was found to be late.
					e.now = start.Add(late)
					e.fail.next("schedule")
					_, err := e.fire(c)
					require.ErrorIs(t, err, errDatabase)
				}
				e.now = start.Add(late)
				e.fires(c, want)
				followUp := e.planned(goalID, models.CheckinBlockFollowup)
				require.WithinDuration(t, start.Add(75*time.Minute), followUp.DueAt, 0)
				if want == resultSent {
					return
				}
				require.Empty(t, e.messenger.Sent()[1:], "only the welcome")
				e.fires(followUp, resultSent)
				require.Contains(t, e.lastSaid(), "How did it go")
			})
		})
	}
}

// A short block can be over before the 15 minutes are.
func (s *InboundSuite) TestBlockStartIsNotSaidAfterItsEnd() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		at := e.now.Add(time.Hour)
		_, err := e.coach.AcceptProposal(e.rest(), "alice", goalID, e.propose(goalID), 10, &at)
		require.NoError(t, err)
		c := e.planned(goalID, models.CheckinBlockStart)
		e.now = at.Add(10 * time.Minute)
		e.fires(c, resultMissed)
		require.NotNil(t, e.checkin(goalID, models.CheckinBlockFollowup))
	})
}

// A block moved later keeps its timer, which then waits again.
func (s *InboundSuite) TestBlockMovedLaterIsRearmed() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID, task, c := e.block()
		later := c.DueAt.Add(2 * time.Hour)
		e.agree(goalID, task, later)
		e.fires(c, resultRescheduled)
		c = e.stored(c)
		require.WithinDuration(t, later, c.DueAt, time.Second)
		e.fires(c, resultSent)
	})
}

// The message id belongs to the time that was agreed. One that may be out
// already is used again for that time, and never for another.
func (s *InboundSuite) TestMessageIDBelongsToTheAgreedTime() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		at := e.now.Add(time.Hour)
		task := e.propose(goalID)
		_, err := e.coach.AcceptProposal(e.rest(), "alice", goalID, task, 120, &at)
		require.NoError(t, err)
		c := e.planned(goalID, models.CheckinBlockStart)
		e.fail.next("mark sent")
		_, err = e.fire(c)
		require.ErrorIs(t, err, errDatabase)
		first := e.stored(c).MessageID
		require.NotEmpty(t, first)

		// An hour later its timer counts as lost.
		require.NoError(t, e.repos.Checkin.MarkIngested(e.ctx, c.GetID(), c.Version))
		e.now = at.Add(61 * time.Minute)
		_, err = e.maintainer(0).Run(e.ctx) // once: for the database it is still today
		require.NoError(t, err)
		c = e.stored(c)
		require.EqualValues(t, 2, c.Version)
		require.NoError(t, e.planner.PlanGoal(e.ctx, goalID))
		c = e.stored(c)
		require.EqualValues(t, 2, c.Version, "the plan has not changed")
		require.Equal(t, first, c.MessageID)
		require.WithinDuration(t, at, c.AgreedAt, time.Second)
		e.fires(c, resultMissed)
		require.Len(t, e.checkins(), 1)
		require.NotNil(t, e.checkin(goalID, models.CheckinBlockFollowup))
	})
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID, task, c := e.block()
		e.fail.next("mark sent")
		_, err := e.fire(c)
		require.ErrorIs(t, err, errDatabase)
		later := c.DueAt.Add(2 * time.Hour)
		e.agree(goalID, task, later)
		e.fires(c, resultRescheduled)
		c = e.stored(c)
		require.Empty(t, c.MessageID)
		e.fires(c, resultSent)
		sent := e.checkins()
		require.Len(t, sent, 2)
		require.NotEqual(t, sent[0].id, sent[1].id, "another time is another message")
	})
}

// So does that of a check-in nobody agreed to: what happens to the goal makes
// it another one, and it must not be taken for the one that went out.
func (s *InboundSuite) TestActivityMakesAnotherMessage() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		c := e.planned(goalID, models.CheckinStalled)
		e.fail.next("mark sent")
		_, err := e.fire(c)
		require.ErrorIs(t, err, errDatabase)
		e.lastActivity(goalID, e.now)
		e.fires(c, resultRescheduled)
		c = e.stored(c)
		e.fires(c, resultSent)
		sent := e.checkins()
		require.Len(t, sent, 2)
		require.NotEqual(t, sent[0].id, sent[1].id)
	})
}

// The goal is back when the person said; they hear of it when they may be
// written to, however many messages they had that day.
func (s *InboundSuite) TestResumeGoalResumes() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		pause := func(at time.Time) *models.Checkin {
			t.Helper()
			e.transition(goalID, models.GoalStatusPaused)
			require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goalID, at))
			return e.planned(goalID, models.CheckinResumeGoal)
		}
		midnight := time.Date(e.now.Year(), e.now.Month(), e.now.Day()+1, 0, 0, 0, 0, e.now.Location())
		c := pause(midnight)
		e.fires(c, resultRescheduled)
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
		require.Equal(t, 1, e.countEvents(goalID)[models.EventGoalResumed])
		require.Empty(t, e.checkins())

		require.NoError(t, e.planner.PlanGoal(e.ctx, goalID))
		c = e.stored(c)
		require.True(t, live(c), "it is still to be said")
		require.WithinDuration(t, midnight.Add(8*time.Hour+morningOffset("alice")), c.DueAt, 0)
		for range 3 {
			require.True(t, e.claim(&models.Checkin{UserID: "alice", Kind: models.CheckinStalled}, c.DueAt))
		}
		e.fires(c, resultSent)
		require.Equal(t, "overdo_resumed", e.checkins()[0].template)
		require.Equal(t, "“Run” is active again, as we agreed.\nSay “next” and we'll start with something small.",
			e.lastSaid())
		e.fires(c, resultSent)
		require.Len(t, e.checkins(), 1)
		require.Equal(t, 1, e.countEvents(goalID)[models.EventGoalResumed])

		// By day it is said at once, and not when the person paused again before
		// they were told.
		e.fires(pause(midnight.Add(36*time.Hour)), resultSent)
		require.Len(t, e.checkins(), 2)
		c = pause(midnight.Add(2 * day))
		e.fires(c, resultRescheduled)
		e.transition(goalID, models.GoalStatusPaused)
		e.fires(e.stored(c), resultCancelled)
		require.Equal(t, models.GoalStatusPaused, e.onlyGoal().Status)
		e.transition(goalID, models.GoalStatusActive)

		// The pause ends when it was to end, also for those who want no messages.
		c = pause(midnight.Add(3 * day))
		e.say("alice", "stop")
		e.fires(c, resultCancelled)
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
		require.Len(t, e.checkins(), 2)
	})
}

// Someone who picks the goal up before the pause ends needs no telling.
func (s *InboundSuite) TestEarlyResumeDropsTheEndOfThePause() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		e.transition(goalID, models.GoalStatusPaused)
		require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goalID, e.now.Add(time.Hour)))
		e.transition(goalID, models.GoalStatusActive)
		require.Equal(t, models.CheckinCancelled, e.planned(goalID, models.CheckinResumeGoal).Status)
	})
}

// A resume can die between any two of its steps.
func (s *InboundSuite) TestResumeSurvivesCrashes() {
	for _, op := range []string{"claim message", "save check-in", "append goal.resumed", "mark sent", "send"} {
		s.Run(op, func() {
			s.run(func(t *testing.T, e *inboundEnv) {
				e.start()
				goalID := e.goal("Run").GetID()
				e.transition(goalID, models.GoalStatusPaused)
				require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goalID, e.now.Add(time.Hour)))
				c := e.planned(goalID, models.CheckinResumeGoal)
				// Our clock may be a little behind that of the timer.
				e.now = e.now.Add(time.Hour - time.Second)
				if op == "send" {
					e.messenger.failures = 1
				} else {
					e.fail.next(op)
				}
				_, err := e.firer.Fire(e.ctx, c.GetID(), c.Version)
				require.Error(t, err)
				result, err := e.firer.Fire(e.ctx, c.GetID(), c.Version)
				require.NoError(t, err)
				require.Equal(t, resultSent, result)
				require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
				require.Equal(t, 1, e.countEvents(goalID)[models.EventGoalResumed])
				require.False(t, live(e.stored(c)))
				e.oneMessage()
			})
		})
	}
}

// oneMessage checks that all sends of check-ins were of the same message.
func (e *inboundEnv) oneMessage() {
	e.t.Helper()
	sent := e.checkins()
	require.NotEmpty(e.t, sent)
	for _, m := range sent {
		require.Equal(e.t, sent[0], m, "the notification service shows one per id")
	}
}

func (s *InboundSuite) TestStalledRearmsLazily() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.llm.steps = []string{"Put your shoes on"}
		goalID := e.goal("Run").GetID()
		c := e.planned(goalID, models.CheckinStalled)
		e.propose(goalID)
		active := c.DueAt.Add(-time.Hour)
		e.lastActivity(goalID, active)
		e.fires(c, resultRescheduled)
		c = e.stored(c)
		require.WithinDuration(t, active.Add(3*day+aliceJitter()), c.DueAt, time.Second)
		e.fires(c, resultSent)
		require.Equal(t, "“Run” is here whenever you're ready. "+
			"The step we had in mind: put your shoes on, about 45 min.\n"+
			"Say “next” and I'll suggest something small for today.", e.lastSaid())

		// Waiting for an agreed time is not being stuck.
		swim := e.goal("Swim").GetID()
		at := e.now.Add(5 * day)
		e.accept(swim, &at)
		c = e.planned(swim, models.CheckinStalled)
		e.fires(c, resultRescheduled)
		require.WithinDuration(t, at.Add(45*time.Minute+3*day+aliceJitter()), e.stored(c).DueAt, time.Second)
	})
}

func (s *InboundSuite) TestReviewIsCheckedAgain() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		c := e.planned(goalID, models.CheckinReviewDue)
		reviewed := c.DueAt.Add(-2 * day)
		e.append(goalID, models.EventReviewCompleted, map[string]string{})
		e.lastActivity(goalID, reviewed)
		e.fires(c, resultRescheduled)
		c = e.stored(c)
		require.WithinDuration(t, reviewed.Add(7*day+aliceJitter()), c.DueAt, time.Second)

		e.fires(e.moveDue(c, c.DueAt.Add(4*time.Hour)), resultSent)
		require.Equal(t, "review", e.state().Awaiting)
		require.Equal(t, goalID, e.state().FocusGoalID)
		require.Contains(t, e.lastSaid(), "What's one thing that would make the next stretch easier?")

		manual := e.goal("Swim").GetID()
		c = e.planned(manual, models.CheckinReviewDue)
		_, err := e.prefs.Update(e.rest(), "alice", &business.PreferencesUpdate{ReviewFrequency: "manual"})
		require.NoError(t, err)
		e.fires(c, resultCancelled)
	})
}

func (s *InboundSuite) TestNothingForGoalsThatRest() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		c := e.planned(goalID, models.CheckinStalled)
		e.transition(goalID, models.GoalStatusPaused)
		e.fires(c, resultCancelled)
		require.Empty(t, e.checkins())
	})
}

// People who only use the API have nowhere to get a message.
func (s *InboundSuite) TestNoConversationNoMessage() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID := e.goal("Run").GetID()
		e.fires(e.planned(goalID, models.CheckinStalled), resultCancelled)
		require.Empty(t, e.messenger.Sent())
		e.transition(goalID, models.GoalStatusPaused)
		require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goalID, e.now.Add(time.Hour)))
		e.fires(e.planned(goalID, models.CheckinResumeGoal), resultCancelled)
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
	})
}

func (s *InboundSuite) TestMorningOffsetSpreads() {
	s.run(func(t *testing.T, e *inboundEnv) {
		due := map[time.Time]bool{}
		for _, user := range []string{"alice", "bob", "carol"} {
			ctx := e.as(user, tenantID, partitionID)
			require.NoError(t, e.starter.Start(ctx, user, "Africa/Nairobi", "chat"))
			goal, err := e.goals.CreateGoal(ctx, user, "Run", "")
			require.NoError(t, err)
			rows, err := e.repos.Checkin.ListByGoal(e.ctx, user, goal.GetID())
			require.NoError(t, err)
			for _, c := range rows {
				if c.Kind != models.CheckinStalled {
					continue
				}
				night := time.Date(2099, 5, 5, 23, 0, 0, 0, e.now.Location())
				c = e.moveDue(c, night)
				e.fires(c, resultRescheduled)
				got := e.stored(c).DueAt
				require.WithinDuration(t, night.Add(9*time.Hour+morningOffset(user)), got, 0)
				due[got] = true
			}
		}
		require.Len(t, due, 3)
	})
}

// A fire can die between any two of its steps. Trustage then fires again.
func (s *InboundSuite) TestFireSurvivesCrashes() {
	for _, op := range []string{"claim message", "save check-in", "send", "mark sent", "schedule"} {
		s.Run(op, func() {
			s.run(func(t *testing.T, e *inboundEnv) {
				goalID, _, c := e.block()
				if op == "send" {
					e.messenger.failures = 1
				} else {
					e.fail.next(op) // "schedule" is that of the follow-up
				}
				_, err := e.fire(c)
				require.Error(t, err)
				e.fires(c, resultSent)
				e.oneMessage()
				require.Equal(t, e.checkins()[0].id, e.stored(c).MessageID)
				require.NotNil(t, e.checkin(goalID, models.CheckinBlockFollowup))
			})
		})
	}
}

// A message that may be out already is never sent as another one, and counts once.
func (s *InboundSuite) TestRetryKeepsMessageAndClaim() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		c = e.moveDue(c, time.Date(e.now.Year(), e.now.Month(), e.now.Day(), 19, 59, 0, 0, e.now.Location()))
		e.fail.next("mark sent")
		_, err := e.fire(c)
		require.ErrorIs(t, err, errDatabase)

		e.now = e.now.Add(time.Minute) // the window has closed
		e.fires(c, resultRescheduled)
		c = e.stored(c)
		e.now = c.DueAt
		for range 3 {
			require.True(t, e.claim(&models.Checkin{UserID: "alice", Kind: models.CheckinReviewDue}, e.now))
		}
		e.fires(c, resultSent)
		require.Len(t, e.checkins(), 2)
		e.oneMessage()

		// The next time is another message.
		require.NoError(t, e.planner.PlanGoal(e.ctx, c.GoalID))
		require.Empty(t, e.stored(c).MessageID)
	})
}

func (s *InboundSuite) TestRefusedCheckinEnds() {
	s.run(func(t *testing.T, e *inboundEnv) {
		_, _, c := e.block()
		e.messenger.failures, e.messenger.failure = 1, conversation.ErrRefused
		e.fires(c, resultCancelled)
		e.fires(c, resultStale)
		require.Len(t, e.checkins(), 1)

		// The person never saw it, so "30" or "yes" is no answer to it.
		state, err := e.repos.State.Get(e.ctx, "alice")
		require.NoError(t, err)
		require.Empty(t, state.Awaiting)
		require.Empty(t, state.OfferedTaskID)
		e.llm.answers(map[string]business.Intent{"hello": {Kind: "smalltalk"}})
		e.say("alice", "hello")
		require.Empty(t, e.llm.Inputs()[0].Recent)
	})
}

func (s *InboundSuite) TestConcurrentFiresSendOneMessage() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID, _, c := e.block()
		e.now = c.DueAt
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Go(func() { _, errs[i] = e.firer.Fire(e.ctx, c.GetID(), c.Version) })
		}
		wg.Wait()
		// One that lost too often to save is retried by Trustage.
		_ = errors.Join(errs...)
		e.fires(c, resultSent)
		e.oneMessage()
		require.Len(t, e.queue.of(e.planned(goalID, models.CheckinBlockFollowup).GetID()), 1)
	})
}

// Asking about a block days later would be odd; by then the goal counts as stalled.
func (s *InboundSuite) TestLateFollowUpIsDropped() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goalID, _, c := e.block()
		e.fires(c, resultSent)
		followUp := e.planned(goalID, models.CheckinBlockFollowup)
		e.fires(e.moveDue(followUp, followUp.DueAt.Add(3*day)), resultCancelled)
		require.Len(t, e.checkins(), 1)
	})
}

func (s *InboundSuite) TestRefusedResumeStillResumes() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		e.transition(goalID, models.GoalStatusPaused)
		require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goalID, e.now.Add(time.Hour)))
		e.messenger.failures, e.messenger.failure = 1, conversation.ErrRefused
		e.fires(e.planned(goalID, models.CheckinResumeGoal), resultCancelled)
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
	})
}

// The model is shown what Overdo said first, and no empty message before it.
func (s *InboundSuite) TestAnswerToCheckinIsReadInContext() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.fires(e.planned(e.goal("Run").GetID(), models.CheckinReviewDue), resultSent)
		e.llm.answers(map[string]business.Intent{"start earlier": {Kind: "review_answer", Text: "start earlier"}})
		require.Contains(t, e.say("alice", "start earlier"), "Thanks for looking back.")
		in := e.llm.Inputs()[0]
		require.Equal(t, "review", in.Awaiting)
		require.Len(t, in.Recent, 1)
		require.Equal(t, "overdo", in.Recent[0].Role)
		require.Contains(t, in.Recent[0].Text, "“Run”")
	})
}

// A reminder is promised only when there will be one.
func (s *InboundSuite) TestPromisesOnlyPlannedReminders() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		const promise = "I'll remind you at 12:15. Tell me how it went afterwards."
		agree := func() string {
			e.say("alice", "next")
			return e.say("alice", "yes")
		}
		require.Contains(t, agree(), promise)
		require.NotEmpty(t, e.liveSlots(goalID, models.CheckinBlockStart))

		e.say("alice", "next")
		e.fail.next("schedule")
		text := e.say("alice", "yes")
		require.NotContains(t, text, "remind", "it was not planned")
		require.Contains(t, text, "Great, it's a plan for today 12:15")

		e.say("alice", "stop")
		require.NotContains(t, agree(), "remind")
		e.llm.answers(map[string]business.Intent{"pause running": {
			Kind: "pause", GoalRef: "Run", Until: new(e.now.AddDate(0, 0, 6)),
		}})
		require.Equal(t, "Paused “Run”. It starts again on Monday. Say “resume” to start sooner.",
			e.say("alice", "pause running"))
	})
}

// "Say next and we'll find something smaller" is kept.
func (s *InboundSuite) TestNextAsksForSomethingSmaller() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.llm.steps = []string{"Outline chapter 2"}
		e.llm.answers(map[string]business.Intent{"next": {Kind: "propose_next"}})
		goalID := e.goal("Finish my thesis").GetID()
		e.say("alice", "next")
		require.Empty(t, e.llm.undone)
		e.agree(goalID, e.propose(goalID), time.Now().Add(-2*time.Hour))
		e.say("alice", "next")
		require.Equal(t, "Outline chapter 2", e.llm.undone)
	})
}

// Titles and steps may be far longer than a message should be.
func (s *InboundSuite) TestLongTextsAreShortened() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.llm.steps = []string{strings.Repeat("write a page ", 20)}
		goalID := e.goal(strings.TrimSpace(strings.Repeat("finish the thesis ", 10))).GetID()
		at := e.now.Add(time.Hour)
		e.accept(goalID, &at)
		e.fires(e.planned(goalID, models.CheckinBlockStart), resultSent)
		e.fires(e.planned(goalID, models.CheckinBlockFollowup), resultSent)
		for _, sent := range e.checkins() {
			require.True(t, strings.HasSuffix(sent.vars["goal"], "thesis finish…"), sent.vars["goal"])
			require.LessOrEqual(t, utf8.RuneCountInString(sent.vars["goal"]), 80)
			step, _, _ := strings.Cut(sent.vars["step"], ", about")
			require.True(t, strings.HasSuffix(step, "…"), step)
			require.LessOrEqual(t, utf8.RuneCountInString(step), 160)
		}
		require.Contains(t, e.checkins()[0].vars["step"], "…, about 45 min")
	})
}

// "Quiet until Monday" also ends a "stop", so the timers that ended come back.
func (s *InboundSuite) TestQuietUntilAfterStopPlansAgain() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		e.say("alice", "stop")
		for _, kind := range []string{models.CheckinStalled, models.CheckinReviewDue} {
			e.fires(e.planned(goalID, kind), resultCancelled)
		}
		until := time.Date(e.now.Year(), e.now.Month(), e.now.Day()+12, 10, 0, 0, 0, e.now.Location())
		e.llm.answers(map[string]business.Intent{"quiet until Monday": {Kind: "pause", Until: &until}})
		e.fail.next("schedule")
		_ = e.deliver("m1", "alice", "quiet until Monday")
		_ = e.deliver("m1", "alice", "quiet until Monday") // redelivered if planning failed

		c := e.planned(goalID, models.CheckinStalled)
		require.Equal(t, models.CheckinScheduled, c.Status)
		require.True(t, live(e.planned(goalID, models.CheckinReviewDue)))
		e.fires(c, resultRescheduled)
		require.Empty(t, e.checkins(), "nothing before the end")
		c = e.stored(c)
		require.WithinDuration(t, until, c.DueAt, 0)
		e.fires(c, resultSent)
	})
}

// Someone who set goals without a conversation had their timers end. Opening one,
// in the app or with a first message, starts them. Maintenance starts those of a goal
// that could not be planned then.
func (s *InboundSuite) TestFirstOpeningPlansTheGoalsThereAre() {
	open := map[string]func(e *inboundEnv) error{
		"app":     func(e *inboundEnv) error { return e.starter.Start(e.rest(), "alice", "", "chat") },
		"message": func(e *inboundEnv) error { e.sent++; return e.deliver(fmt.Sprint("m", e.sent), "alice", "no") },
	}
	kinds := []string{models.CheckinStalled, models.CheckinReviewDue}
	for name, opened := range open {
		s.Run(name, func() {
			s.run(func(t *testing.T, e *inboundEnv) {
				_, err := e.prefs.Update(e.rest(), "alice", &business.PreferencesUpdate{Timezone: "Africa/Nairobi"})
				require.NoError(t, err)
				goals := []string{e.goal("Run").GetID(), e.goal("Swim").GetID()}
				for _, goalID := range goals {
					for _, kind := range kinds {
						e.fires(e.planned(goalID, kind), resultCancelled)
					}
				}
				e.fail.next("schedule")
				require.NoError(t, opened(e), "they can talk all the same")
				e.now = time.Now()
				e.age(&models.PendingPlan{}, "pending_at", e.now.Add(-11*time.Minute))
				e.maintain()
				versions := map[string]uint{}
				for _, goalID := range goals {
					for _, kind := range kinds {
						c := e.planned(goalID, kind)
						require.Equal(t, models.CheckinScheduled, c.Status)
						versions[c.GetID()] = c.Version
					}
				}
				require.NoError(t, opened(e))
				require.NoError(t, e.starter.Start(e.rest(), "alice", "Africa/Nairobi", "chat"))
				for _, goalID := range goals {
					for _, kind := range kinds {
						c := e.planned(goalID, kind)
						require.Equal(t, versions[c.GetID()], c.Version, "planned once")
					}
				}
			})
		})
	}
}
