package conversation_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/conversation"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/pkg/calendar"
)

func (e *inboundEnv) status(goalID string) models.GoalStatus {
	e.t.Helper()
	g, err := e.repos.Goal.GetByID(e.ctx, goalID)
	require.NoError(e.t, err)
	return g.Status
}

// liveCheckins counts what is still to be said about a goal.
func (e *inboundEnv) liveCheckins(goalID string) int {
	e.t.Helper()
	rows, err := e.repos.Checkin.ListByGoal(e.ctx, "alice", goalID)
	require.NoError(e.t, err)
	n := 0
	for _, c := range rows {
		if live(c) && c.Kind != models.CheckinCalendar {
			n++
		}
	}
	return n
}

func (s *InboundSuite) TestFinishedGoalIsCompleted() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		goal := e.goal("Finish my thesis")
		e.goal("Run")
		e.deps.Goals = business.NewGoalService(e.repos.Goal, e.cal.Follow(e.events))
		e.handler = conversation.NewInboundHandler(e.deps)
		e.llm.answers(map[string]business.Intent{
			"next for the thesis":    {Kind: "propose", GoalRef: goal.GetID()},
			"I finished my thesis!":  {Kind: "complete_goal", GoalRef: goal.GetID()},
			"I think I'm done with…": {Kind: "complete_goal", GoalRef: goal.GetID(), Confidence: 0.7},
			"I reached it":           {Kind: "complete_goal"},
		})
		e.say("alice", "next for the thesis")
		e.say("alice", "yes")
		require.Contains(t, e.told().text, "It's in your calendar")
		require.NotZero(t, e.liveCheckins(goal.GetID()))

		e.say("alice", "I think I'm done with…")
		require.Equal(t, models.GoalStatusActive, e.status(goal.GetID()), "not plain enough")
		require.Contains(t, e.say("alice", "I reached it"), "Which goal is that about")
		require.Equal(t, models.GoalStatusActive, e.status(goal.GetID()))

		require.NoError(t, e.deliver("m1", "alice", "I finished my thesis!"))
		sent := e.messenger.Sent()
		require.Contains(t, sent[len(sent)-1].text, "Congratulations! “Finish my thesis” is done")
		require.NoError(t, e.deliver("m1", "alice", "I finished my thesis!"))
		require.Equal(t, models.GoalStatusCompleted, e.status(goal.GetID()))
		require.Equal(t, 1, e.countEvents(goal.GetID())[models.EventGoalCompleted])
		require.Zero(t, e.liveCheckins(goal.GetID()))
		require.NoError(t, e.work())
		require.Empty(t, e.google.events, "the block is out of the calendar")
	})
}

// Without a name, even the only goal may not be the one that is meant.
func (s *InboundSuite) TestUnnamedGoalIsConfirmedBeforeItIsCompleted() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goal := e.goal("Learn Spanish")
		e.llm.answers(map[string]business.Intent{"I did it, marathon finished": {Kind: "complete_goal"}})
		require.Equal(t, "Is “Learn Spanish” done, the whole goal?", e.say("alice", "I did it, marathon finished"))
		require.Contains(t, e.say("alice", "no"), "“Learn Spanish” stays open")
		require.Equal(t, models.GoalStatusActive, e.status(goal.GetID()))
		e.say("alice", "I did it, marathon finished")
		require.Contains(t, e.say("alice", "yes"), "Congratulations!")
		require.Equal(t, models.GoalStatusCompleted, e.status(goal.GetID()))
	})
}

func (s *InboundSuite) TestGivingUpAGoalIsAskedOnce() {
	s.run(func(t *testing.T, e *inboundEnv) {
		spanish, run := e.goal("Learn Spanish"), e.goal("Run")
		e.llm.answers(map[string]business.Intent{
			"delete the Spanish goal": {Kind: "abandon_goal", GoalRef: spanish.GetID()},
			"drop it":                 {Kind: "abandon_goal"},
			"yes":                     {Kind: "accept"}, // when nothing waits for it
		})
		ask := "Give up on “Learn Spanish”? I'll stop asking about it, and it can't be reopened."
		require.Contains(t, e.say("alice", "drop it"), "Which goal is that about")
		require.Equal(t, ask, e.say("alice", "delete the Spanish goal"))
		require.Equal(t, models.GoalStatusActive, e.status(spanish.GetID()))
		require.Contains(t, e.say("alice", "no"), "“Learn Spanish” stays open")
		e.say("alice", "yes")
		require.Equal(t, models.GoalStatusActive, e.status(spanish.GetID()), "the question was answered")

		// It changed since the question.
		e.say("alice", "delete the Spanish goal")
		require.NoError(t, e.coach.CompleteSession(e.rest(), "alice", spanish.GetID(), "", 30, "", false))
		require.Equal(t, ask, e.say("alice", "yes"))
		require.Equal(t, models.GoalStatusActive, e.status(spanish.GetID()))

		// The answer is cut short after the goal was closed.
		e.fail.next("append goal.abandoned")
		require.Error(t, e.deliver("m1", "alice", "yes"))
		require.NoError(t, e.deliver("m1", "alice", "yes"))
		sent := e.messenger.Sent()
		require.Contains(t, sent[len(sent)-1].text, "“Learn Spanish” is closed")
		require.Equal(t, models.GoalStatusAbandoned, e.status(spanish.GetID()))
		require.Equal(t, 1, e.countEvents(spanish.GetID())[models.EventGoalAbandoned])
		require.Zero(t, e.liveCheckins(spanish.GetID()))

		e.say("alice", "yes")
		require.Equal(t, models.GoalStatusActive, e.status(run.GetID()), "another yes ends nothing")
	})
}

func (s *InboundSuite) TestAnotherTimeIsAgreed() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		goal := e.goal("Write")
		day := e.now.Format("2006-01-02T")
		tomorrow := e.now.AddDate(0, 0, 1)
		e.llm.answers(map[string]business.Intent{
			"yes, but at 3pm":       {Kind: "accept", At: day + "15:00"},
			"move it to tomorrow 7": {Kind: "accept", At: tomorrow.Format("2006-01-02T") + "19:00"},
			"yes but later":         {Kind: "accept", At: "unclear"},
			"yes at 10":             {Kind: "accept", At: day + "10:00"},
			"ok 4pm":                {Kind: "accept"}, // the model lost the time
			"yes please":            {Kind: "accept"},
			"never mind":            {Kind: "reject"},
		})
		accepted := func() int { return e.countEvents(goal.GetID())[models.EventTaskAccepted] }
		require.Contains(t, e.say("alice", "next"), "Today 12:15 works")
		for _, text := range []string{"ok 4pm", "yes but later", "yes please"} {
			require.Contains(t, e.say("alice", text), "What day and time", text)
		}
		require.Contains(t, e.say("alice", "yes at 10"), "gone by")
		require.Contains(t, e.say("alice", "never mind"), "leave it as it was")
		require.Zero(t, accepted())

		require.Contains(t, e.say("alice", "next"), "Today 12:15 works")
		require.Contains(t, e.say("alice", "yes, but at 3pm"), "it's a plan for today 15:00")
		require.Equal(t, 15, e.planned(goal.GetID(), models.CheckinBlockStart).AgreedAt.In(e.now.Location()).Hour())
		require.Contains(t, e.say("alice", "move it to tomorrow 7"), "it's a plan for tomorrow 19:00")
		c := e.planned(goal.GetID(), models.CheckinBlockStart)
		e.now = c.DueAt
		e.fires(c, conversation.FireRescheduled)
		require.Equal(t, 19, e.planned(goal.GetID(), models.CheckinBlockStart).AgreedAt.In(tomorrow.Location()).Hour())
		require.Equal(t, 2, accepted())
	})
}

func (s *InboundSuite) TestAnotherTimeNeedsATimezone() {
	s.run(func(t *testing.T, e *inboundEnv) {
		goal := e.goal("Write")
		e.llm.answers(map[string]business.Intent{"yes at 3pm": {
			Kind: "accept", At: e.now.Format("2006-01-02T") + "15:00",
		}})
		e.say("alice", "next")
		require.Contains(t, e.say("alice", "yes at 3pm"), "Which city")
		require.Zero(t, e.countEvents(goal.GetID())[models.EventTaskAccepted])
	})
}

func (s *InboundSuite) TestBusyTimeOfTheirChoiceIsSaid() {
	s.withCalendar(func(t *testing.T, e *calendarEnv) {
		e.goal("Write")
		e.llm.answers(map[string]business.Intent{"yes, at 3pm": {
			Kind: "accept", At: e.now.Format("2006-01-02T") + "15:00",
		}})
		e.google.busy = []calendar.TimeSlot{{Start: e.now.Add(3 * time.Hour), End: e.now.Add(4 * time.Hour)}}
		e.say("alice", "next")
		e.say("alice", "yes, at 3pm")
		require.Contains(t, e.told().text, "That time is already taken in your calendar — how about")
		require.Empty(t, e.google.events)
	})
}

// Asking for silence is heard however much a person wrote before.
func (s *InboundSuite) TestStopIsHeardOverTheLimit() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		e.deps.InboundLimit = 1
		e.handler = conversation.NewInboundHandler(e.deps)
		e.say("alice", "help")
		require.Equal(t, slowDownText, e.say("alice", "help"))
		require.Contains(t, e.say("alice", " Stop! "), "I won't write to you first")
		conv, err := e.repos.Conversation.Get(e.ctx, "alice")
		require.NoError(t, err)
		require.Equal(t, models.ConversationStopped, conv.Status)
	})
}

func (s *InboundSuite) TestTwoGoalsAreNotOfferedTheSameHour() {
	s.run(func(t *testing.T, e *inboundEnv) {
		e.start()
		write, run := e.goal("Write"), e.goal("Run")
		e.llm.answers(map[string]business.Intent{
			"next for writing": {Kind: "propose", GoalRef: write.GetID()},
			"next for running": {Kind: "propose", GoalRef: run.GetID()},
		})
		require.Contains(t, e.say("alice", "next for writing"), "Today 12:15 works")
		e.say("alice", "yes")
		require.Contains(t, e.say("alice", "next for running"), "Today 13:00 works")
		require.Contains(t, e.say("alice", "next for writing"), "Today 12:15 works", "its own block is no obstacle")
	})
}
