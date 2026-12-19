package conversation

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

// maxListedGoals bounds how many goals one reply names.
const maxListedGoals = 5

// Fixed replies. Each says what the person can do next.
const (
	deferredText  = "I couldn't think that through just now — try again in a minute."
	slowDownText  = "You're sending a lot — give me a moment."
	burstText     = "That was a lot at once. I'm answering the first ones; please send the rest again."
	overQuotaText = "I've done all the thinking I can for today, but the simple things still work: " +
		"“yes”, “no”, “done 45”, “status” or “stop”. Ask me the rest tomorrow."
	givenUpText    = "Sorry, something went wrong with your message and I couldn't finish it. Could you send it again?"
	textOnlyText   = "I can only read text for now. Could you write that out for me?"
	askGoalText    = "What's one goal you want real progress on?"
	noGoalText     = "You don't have a goal yet. " + askGoalText
	askNextText    = "Say “next” when you want the next step."
	askMinutesText = "Nice! About how many minutes did you put in?"
	rejectedText   = "No problem, I've set that aside. Say “next” for another idea, or tell me what would fit better."
	tellMeText     = "Tell me how it went afterwards."
	// sameStepLead opens a question about a step when the answer given was not
	// clearly about that one.
	sameStepLead   = "Just to be sure we mean the same step: "
	noProposalText = "There's nothing waiting for a yes right now. Say “next” and I'll suggest a step."
	titleTakenText = "You already have a goal with that name. Say “status” to see your goals."
	goalGoneText   = "That goal isn't open any more. Say “status” to see the ones that are."
	allPausedText  = "All your goals are paused. Say “resume” to pick one up again, or tell me a new one."

	nothingPausedText = "Nothing is paused, we're good to go. " + askNextText
	resumedText       = "Good to have you back! I can write to you first again. " + askNextText
	stoppedText       = "OK, I won't write to you first any more. Your goals are safe, and I'll still answer when you " +
		"write. Say “resume” when you want me back."
	reviewSavedText = "Thanks for looking back, your review is saved. I couldn't work out what to change just now: " +
		"say “next” a bit later and we'll pick a step."
	stillQuietText   = " I still won't write to you first; say just “resume” to change that."
	calendarLostText = "I've lost access to your calendar, so I can't keep it up to date. " +
		"Our plan stands. Say “connect my calendar” to link it again."
	calendarRefusedText = "Your calendar didn't accept this, so it's not in there. Our plan stands. " +
		"To link it again, or another one, say “connect my calendar”."
	askOtherTimeText    = "What day and time do you mean? Something like “tomorrow 15:00” is best."
	pastTimeText        = "That time has gone by already. What day and time would suit you?"
	askCityText         = "Which city are you in? Then I know what time that is for you."
	leftAsItWasText     = "OK, I'll leave it as it was. " + askNextText
	keepTimeText        = "OK, then I'll leave it out of your calendar. Our plan stands."
	noCalendarText      = "Calendars aren't available here yet. We can still agree on times together: say “next”."
	connectCalendarText = "Open this link in your browser to connect your calendar. " +
		"It's only for you, and works once in the next 10 minutes."
	disconnectedText = "Your calendar isn't connected any more, and I've deleted my access to it. " +
		"What I put in it stays there."

	helpText = "Tell me things in your own words, or use these:\n" +
		"• a goal, like “finish my thesis by March”\n" +
		"• “next” for the next step, then “yes” or “no”\n" +
		"• “done 45” after a session, or what got in the way\n" +
		"• “status” to see where you are\n" +
		"• “I finished my thesis” or “give up on my thesis” when a goal is over\n" +
		"• “pause” a goal, “stop” to silence me, “resume” to carry on"
)

var tooManyGoalsText = fmt.Sprintf("You have %d goals open, which is as many as I can hold. "+
	"Tell me if one of them is finished, or which one to give up on. Say “status” to see them.", business.MaxActiveGoalsPerUser)

// askText asks for a yes to a step, at the suggested time when there is one.
func (r *request) askText(at *time.Time) string {
	switch {
	case at != nil:
		return capitalize(r.when(*at)) + " works — shall I hold it?"
	case timezoneKnown(r.conv, r.prefs):
		return "Shall we go with that?"
	default:
		return "Shall we go with that? Tell me your city and I can suggest a time too."
	}
}

// acceptedText confirms a step. reminder is whether its start will be announced.
func (r *request) acceptedText(
	task *business.CurrentTaskView,
	result *business.AcceptResult,
	reminder bool,
) string {
	text := "Great, it's a plan: " + stepText(task.Description, task.EstimatedMinutes) + "."
	if result.ScheduledAt != nil {
		text = fmt.Sprintf("Great, it's a plan for %s: %s.",
			r.when(*result.ScheduledAt), stepText(task.Description, task.EstimatedMinutes))
	}
	if result.Scheduling == business.SchedulingPending {
		text += " I'm adding it to your calendar."
	}
	text += "\n"
	if reminder {
		text += fmt.Sprintf("I'll remind you at %s. ", r.clock(*result.ScheduledAt))
	}
	return text + tellMeText
}

// maxQuotedChars bounds how much of a person's message is quoted back.
const maxQuotedChars = 40

// skippedText answers a message that came back after a newer one was done.
func skippedText(text string) string {
	skipped := "the one before it"
	if words := strings.Join(strings.Fields(text), " "); words != "" {
		quote := truncate(words, maxQuotedChars)
		if quote != words {
			quote += "…"
		}
		skipped = "“" + quote + "”"
	}
	return fmt.Sprintf("I answered your later message first, so I skipped %s. "+
		"Send it again if you still want it.", skipped)
}

func loggedText(minutes int, d *business.GoalDashboard) string {
	tally := "Your first session is in."
	if d.Effort.WorkSessions > 1 {
		tally = fmt.Sprintf("That's %d sessions and %d min so far.", d.Effort.WorkSessions, d.Effort.TotalTimeSpent)
	}
	return fmt.Sprintf("Nice, %d min on “%s”. %s", minutes, d.Goal.Title, tally)
}

func stillOpenText(task *business.CurrentTaskView) string {
	return fmt.Sprintf("Still open: %s. Say “done” when you finish it.", step(task.Description))
}

func blockedText(title string) string {
	return fmt.Sprintf(
		"Thanks for telling me. I've noted it for “%s”. Say “next” and I'll look for a step around it.",
		title,
	)
}

func goalExistsText(title string) string {
	return fmt.Sprintf("You already have “%s”, so let's keep going with it. %s", title, askNextText)
}

func goalSavedText(title string) string {
	return fmt.Sprintf("“%s” is saved as your goal. I couldn't work out a first step just now: "+
		"say “next” a bit later and we'll find one.", title)
}

func pausedGoalText(title string) string {
	if title == "" {
		return goalGoneText
	}
	return fmt.Sprintf("“%s” is paused. Say “resume” to pick it up again.", title)
}

// endGoalText asks whether to end a goal.
func endGoalText(kind, title string) string {
	if kind == business.IntentCompleteGoal {
		return fmt.Sprintf("Is “%s” done, the whole goal?", title)
	}
	return fmt.Sprintf("Give up on “%s”? I'll stop asking about it, and it can't be reopened.", title)
}

func goalEndedText(kind string, d *business.GoalDashboard) string {
	if kind == business.IntentAbandonGoal {
		return fmt.Sprintf("OK, “%s” is closed. Tell me when there's something new you want to work on.", d.Goal.Title)
	}
	effort := ""
	if n := d.Effort.WorkSessions; n > 1 {
		effort = fmt.Sprintf(" You put %d sessions and %d min into it.", n, d.Effort.TotalTimeSpent)
	}
	return fmt.Sprintf("Congratulations! “%s” is done.%s Tell me when you have a new goal.", d.Goal.Title, effort)
}

func (r *request) goalPausedText(title string, until *time.Time) string {
	if until == nil {
		return fmt.Sprintf("Paused “%s”. Say “resume” when you're ready to pick it up again.", title)
	}
	if r.quiet() {
		return fmt.Sprintf("Paused “%s”. It starts again %s. Say “resume” to start sooner.", title, r.day(*until))
	}
	return fmt.Sprintf("Paused “%s”. I'll pick it up again %s and let you know. Say “resume” to start sooner.",
		title, r.day(*until))
}

func (r *request) quietText(until *time.Time) string {
	if until == nil {
		return "OK, I won't write to you first until you say “resume”. I'll still answer when you write."
	}
	end := strings.TrimPrefix(r.day(*until), "on ")
	if r.daysUntil(*until) == 0 {
		end = r.when(*until)
	}
	return fmt.Sprintf("OK, I won't write to you first before %s. I'll still answer when you write.", end)
}

func smalltalkText(title string) string {
	if title == "" {
		return "Good to hear from you! " + askNextText
	}
	return fmt.Sprintf("Good to hear from you! Want to move “%s” forward? %s", title, askNextText)
}

func whichGoalText(goals []*models.Goal) string {
	var names []string
	for _, g := range goals[:min(len(goals), maxListedGoals)] {
		names = append(names, "“"+g.Title+"”")
	}
	if len(goals) > maxListedGoals {
		names = append(names, "another one")
	}
	last := len(names) - 1
	return "Which goal is that about: " + strings.Join(names[:last], ", ") + " or " + names[last] + "?"
}

func statusText(dashboards []*business.GoalDashboard, total int) string {
	var lines []string
	for _, d := range dashboards {
		line := "“" + d.Goal.Title + "”: "
		switch d.Effort.WorkSessions {
		case 0:
			line += "no sessions yet."
		case 1:
			line += fmt.Sprintf("1 session, %d min.", d.Effort.TotalTimeSpent)
		default:
			line += fmt.Sprintf("%d sessions, %d min.", d.Effort.WorkSessions, d.Effort.TotalTimeSpent)
		}
		switch {
		case d.Goal.Status == models.GoalStatusPaused:
			line += " Paused."
		case d.CurrentTask != nil && d.CurrentTask.Accepted:
			line += " Doing now: " + step(d.CurrentTask.Description) + "."
		case d.CurrentTask != nil:
			line += " Suggested: " + step(d.CurrentTask.Description) + "."
		}
		lines = append(lines, line)
	}
	if more := total - len(dashboards); more > 0 {
		lines = append(lines, fmt.Sprintf("And %d more.", more))
	}
	return strings.Join(append(lines, askNextText), "\n")
}

func timezoneSetText(tz string) string {
	place := strings.ReplaceAll(tz[strings.LastIndex(tz, "/")+1:], "_", " ")
	return fmt.Sprintf("Got it, I'll go by %s time.", place)
}

func channelSetText(channel string) string {
	return fmt.Sprintf("OK, I'll reach you on %s. If you write to me somewhere else, I'll answer you there.", channel)
}

func unknownChannelText(channel string, routes map[string]string) string {
	var names []string
	for name := range routes {
		names = append(names, name)
	}
	slices.Sort(names)
	return fmt.Sprintf("I can't reach you on %s yet. I can write to you on: %s.", channel, strings.Join(names, ", "))
}

// stepText names a step inside a sentence: "outline chapter 2, about 45 min".
func stepText(action string, minutes int) string {
	if minutes <= 0 {
		return step(action)
	}
	return fmt.Sprintf("%s, about %d min", step(action), minutes)
}

// step fits the model's sentence into ours: no final stop, and no capital
// unless the first word is an acronym or a name like "I".
func step(action string) string {
	runes := []rune(strings.TrimRight(strings.TrimSpace(action), ".! "))
	if len(runes) > 1 && unicode.IsLower(runes[1]) {
		runes[0] = unicode.ToLower(runes[0])
	}
	return string(runes)
}

// sentence makes the model's text end like a sentence.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s[len(s)-1:], ".!?") {
		return s
	}
	return s + "."
}

// clock is the time of day of t: "9:00".
func (r *request) clock(t time.Time) string {
	local := t.In(r.location())
	return strconv.Itoa(local.Hour()) + local.Format(":04")
}

// when names a time the way a person would: "tomorrow 9:00", "Monday 9:00".
func (r *request) when(t time.Time) string {
	local, clock := t.In(r.location()), r.clock(t)
	switch days := r.daysUntil(t); {
	case days == 0:
		return "today " + clock
	case days == 1:
		return "tomorrow " + clock
	case days > 1 && days < daysPerWeek:
		return local.Format("Monday ") + clock
	default:
		return local.Format("Monday 2 January ") + clock
	}
}

// day names the day of t: "tomorrow", "on Monday", "on Monday 4 January".
func (r *request) day(t time.Time) string {
	switch days := r.daysUntil(t); {
	case days == 0:
		return "later today"
	case days == 1:
		return "tomorrow"
	case days > 1 && days < daysPerWeek:
		return t.In(r.location()).Format("on Monday")
	default:
		return t.In(r.location()).Format("on Monday 2 January")
	}
}

const (
	daysPerWeek = 7
	hoursPerDay = 24
)

// daysUntil counts calendar days from now to t in the person's timezone.
func (r *request) daysUntil(t time.Time) int {
	date := func(t time.Time) time.Time {
		y, m, d := t.In(r.location()).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	return int(date(t).Sub(date(r.now)).Hours() / hoursPerDay)
}

func (r *request) location() *time.Location {
	loc, err := time.LoadLocation(r.prefs.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// shorten cuts s to at most n characters, at the end of a word when there is one.
func shorten(s string, n int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= n {
		return string(runes)
	}
	cut := n - 1
	for i := cut; i > 0; i-- {
		if unicode.IsSpace(runes[i]) {
			cut = i
			break
		}
	}
	short := strings.TrimRightFunc(string(runes[:cut]), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	})
	return short + "…"
}

func capitalize(s string) string {
	runes := []rune(s)
	if len(runes) > 0 {
		runes[0] = unicode.ToUpper(runes[0])
	}
	return string(runes)
}
