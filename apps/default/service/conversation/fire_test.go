package conversation_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"testing"
	"time"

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

func (s *InboundSuite) TestNoTimezoneReschedules() {
	s.run(func(t *testing.T, e *inboundEnv) {
		require.NoError(t, e.starter.Start(e.rest(), "alice", "", "chat"))
		c := e.planned(e.goal("Run").GetID(), models.CheckinStalled)
		e.fires(c, resultRescheduled)
		row := e.stored(c)
		require.WithinDuration(t, c.DueAt.Add(day), row.DueAt, 0)
		require.Empty(t, e.checkins())

		require.NoError(t, e.repos.Conversation.MarkTimezoneSet(e.ctx, "alice"))
		e.fires(e.moveDue(row, time.Date(e.now.Year(), e.now.Month(), e.now.Day(), 12, 0, 0, 0, time.UTC)), resultSent)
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

func (s *InboundSuite) TestStoppedConversationReschedules() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		noon := e.now
		morning := func(days int) time.Time {
			return time.Date(noon.Year(), noon.Month(), noon.Day()+days, 8, 0, 0, 0, noon.Location()).
				Add(morningOffset("alice"))
		}
		e.say("alice", "stop")
		c := e.moveDue(e.planned(goalID, models.CheckinStalled), noon)
		e.fires(c, resultRescheduled)
		c = e.stored(c)
		require.WithinDuration(t, morning(1), c.DueAt, 0)

		until := noon.Add(3 * day)
		require.NoError(t, e.repos.Conversation.SetStatus(e.ctx, "alice", models.ConversationActive, &until))
		e.fires(c, resultRescheduled)
		c = e.stored(c)
		require.WithinDuration(t, morning(4), c.DueAt, 0, "the first morning after the silence")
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
		e.fires(late, resultCancelled)

		third := e.goal("Read").GetID()
		at = e.now.Add(time.Hour)
		e.accept(third, &at)
		started := e.planned(third, models.CheckinBlockStart)
		e.fires(started, resultSent)
		followUp := e.planned(third, models.CheckinBlockFollowup)
		e.accept(third, nil) // moved on, with no time
		e.fires(followUp, resultCancelled)
		require.Len(t, e.checkins(), 1)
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

func (s *InboundSuite) TestResumeGoalResumes() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goalID := e.goal("Run").GetID()
		pause := func(at time.Time) *models.Checkin {
			e.transition(goalID, models.GoalStatusPaused)
			require.NoError(t, e.planner.PlanResume(e.ctx, "alice", goalID, at))
			return e.planned(goalID, models.CheckinResumeGoal)
		}
		midnight := time.Date(e.now.Year(), e.now.Month(), e.now.Day()+1, 0, 0, 0, 0, e.now.Location())
		c := pause(midnight)
		e.fires(c, resultSent)
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
		require.Equal(t, 1, e.countEvents(goalID)[models.EventGoalResumed])
		require.Equal(t, "overdo_resumed", e.checkins()[0].template)
		require.Equal(t, "“Run” is active again, as we agreed.\nSay “next” and we'll start with something small.",
			e.lastSaid())
		_, err := e.fire(c)
		require.NoError(t, err)
		require.Len(t, e.checkins(), 1)
		require.Equal(t, 1, e.countEvents(goalID)[models.EventGoalResumed])

		// The pause ends when it was to end, also for those who want no messages.
		c = pause(midnight.Add(day))
		e.say("alice", "stop")
		e.fires(c, resultCancelled)
		require.Equal(t, models.GoalStatusActive, e.onlyGoal().Status)
		require.Len(t, e.checkins(), 1)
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
				if op == "send" {
					e.messenger.failures = 1
				} else {
					e.fail.next(op)
				}
				_, err := e.fire(c)
				require.Error(t, err)
				_, err = e.fire(c)
				require.NoError(t, err)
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
		const promise = "I'll remind you at 9:00. Tell me how it went afterwards."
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
		require.Contains(t, text, "Great, it's a plan for tomorrow 9:00")

		e.say("alice", "stop")
		require.NotContains(t, agree(), "remind")
		e.llm.answers(map[string]business.Intent{"pause running": {
			Kind: "pause", GoalRef: "Run", Until: new(e.now.AddDate(0, 0, 6)),
		}})
		require.Equal(t, "Paused “Run”. It starts again on Monday. Say “resume” to start sooner.",
			e.say("alice", "pause running"))
	})
}
