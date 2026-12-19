package conversation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/pkg/calendar"
)

// neutralConfidence stands in for the 1-5 rating a review needs, which a
// person answering in their own words does not give.
const neutralConfidence = 3

// plan is an intent with everything decided that depended on the state of the
// conversation. It is stored on the turn before it is applied, so a redelivery
// does the same thing whatever the model would say the second time.
type plan struct {
	Intent business.Intent `json:"intent"`
	// Until is Intent.Until, which Intent leaves out of its JSON.
	Until  *time.Time `json:"until,omitempty"`
	GoalID string     `json:"goal_id,omitempty"`
	// InFocus marks that GoalID is the goal the conversation was about.
	InFocus bool `json:"in_focus,omitempty"`
	// TaskID and At are the step and time that were offered for GoalID when
	// the message was read: what a "yes" or "no" answers. Empty when none was.
	TaskID string     `json:"task_id,omitempty"`
	At     *time.Time `json:"at,omitempty"`
	// OwnTime marks that the person named At themselves.
	OwnTime bool `json:"own_time,omitempty"`
	// Sure marks that the goal may be ended without asking; after a yes to that, Seen
	// is the last thing that had happened to the goal when it was asked.
	Sure bool   `json:"sure,omitempty"`
	Seen string `json:"seen,omitempty"`
	// Again is askedAgain, for when the question to end the goal is put once more.
	Again bool `json:"again,omitempty"`
	// Text is the message, kept so that the turn can be finished without it.
	Text string `json:"text,omitempty"`
	// Model marks that the model read the message or thought of the answer.
	Model bool `json:"model,omitempty"`
	// Ask, when set, is the question to put to the person instead of acting.
	Ask string `json:"ask,omitempty"`
	// Awaiting is what the coach waits for after asking, or still waits for
	// after an intent that answers something else.
	Awaiting string `json:"awaiting,omitempty"`
}

// outcome is what applying a plan produced.
type outcome struct {
	text string
	// next is what the conversation turns to; nil leaves it as it was, see turnTo.
	next *focus
	// deferred marks that the model was unavailable and nothing was done.
	deferred bool
}

// focus is the goal the conversation is about and what the coach waits for.
type focus struct {
	goalID   string
	awaiting string
	// taskID and offeredAt are the step put to the person, and its time.
	taskID    string
	offeredAt *time.Time
}

func say(text string) *outcome { return &outcome{text: text} }

func sayAbout(goalID, awaiting, text string) *outcome {
	return &outcome{text: text, next: &focus{goalID: goalID, awaiting: awaiting}}
}

// stillAbout keeps the conversation on the plan's goal and on the step that
// was offered for it.
func (p *plan) stillAbout(awaiting, text string) *outcome {
	return &outcome{text: text, next: &focus{
		goalID: p.GoalID, awaiting: awaiting, taskID: p.TaskID, offeredAt: p.At,
	}}
}

// resolve decides which goal and which offer an intent is about, or what has
// to be asked first.
func resolve(r *request, state *models.ConversationState, in *business.Intent) *plan {
	p := &plan{Intent: *in, Until: in.Until, Awaiting: state.Awaiting}
	if p.answersEnding(r, state) {
		return p
	}
	p.pickGoal(r, state)
	if asksToEnd(state.Awaiting) {
		p.Awaiting = ""
	} else if p.GoalID != "" && p.GoalID == state.FocusGoalID {
		p.TaskID, p.At = state.OfferedTaskID, state.OfferedAt
	}
	p.pickTime(r, state)
	return p
}

func (p *plan) pickGoal(r *request, state *models.ConversationState) {
	in := p.Intent
	switch in.Kind {
	case business.IntentAccept, business.IntentReject, business.IntentLogSession, business.IntentBlocked,
		business.IntentPropose, business.IntentEncourage, business.IntentReviewAnswer:
		p.pickActiveGoal(r, state)
		if p.Ask == "" && in.Kind == business.IntentLogSession && in.Minutes == 0 {
			p.Ask, p.Awaiting = askMinutesText, awaitingMinutes
			if !in.Completed {
				p.Awaiting = awaitingMinutesOpen
			}
		}
	case business.IntentPause, business.IntentStatus:
		// Without a goal these are about messages, and about every goal.
		p.GoalID = in.GoalRef
		p.InFocus = p.GoalID == state.FocusGoalID
	case business.IntentResume:
		p.pickPausedGoal(r)
	case business.IntentCompleteGoal, business.IntentAbandonGoal:
		p.pickGoalToEnd(r, state)
	default:
		if r.goal(state.FocusGoalID) != nil {
			p.GoalID = state.FocusGoalID
		}
	}
}

// pickActiveGoal chooses the goal the person named, else the one being talked
// about, else the only one there is, and otherwise asks.
func (p *plan) pickActiveGoal(r *request, state *models.ConversationState) {
	if p.Intent.GoalRef != "" {
		p.GoalID = p.Intent.GoalRef
		return
	}
	if g := r.goal(state.FocusGoalID); g != nil && g.Status == models.GoalStatusActive {
		p.GoalID = g.GetID()
		return
	}
	active := r.goalsWith(models.GoalStatusActive)
	paused := r.goalsWith(models.GoalStatusPaused)
	switch {
	case len(active) == 1:
		p.GoalID = active[0].GetID()
	case len(active) > 1:
		p.Ask, p.Awaiting = whichGoalText(active), awaitingGoal
	case len(paused) > 0:
		p.Ask = allPausedText
	default:
		p.Ask = noGoalText
	}
}

// pickPausedGoal chooses what "resume" is about: the named goal; else only
// messages, when those were silenced; else the paused goal.
func (p *plan) pickPausedGoal(r *request) {
	if p.Intent.GoalRef != "" {
		p.GoalID = p.Intent.GoalRef
		return
	}
	if r.quiet() {
		return
	}
	switch paused := r.goalsWith(models.GoalStatusPaused); len(paused) {
	case 0:
		p.Ask = nothingPausedText
	case 1:
		p.GoalID = paused[0].GetID()
	default:
		p.Ask, p.Awaiting = whichGoalText(paused), awaitingGoal
	}
}

// quiet reports whether the person asked Overdo not to write first.
func (r *request) quiet() bool { return quiet(r.conv, r.now) }

func quiet(conv *models.Conversation, now time.Time) bool {
	return conv.Status == models.ConversationStopped || (conv.PausedUntil != nil && conv.PausedUntil.After(now))
}

func (r *request) goalsWith(status models.GoalStatus) []*models.Goal {
	var out []*models.Goal
	for _, g := range r.goals {
		if g.Status == status {
			out = append(out, g)
		}
	}
	return out
}

// dispatch applies r.plan through the business services, under the turn key in
// ctx, and composes the reply. Running it again for the same turn has no
// further effect.
func (h *inboundHandler) dispatch(ctx context.Context, r *request) (*outcome, error) {
	p := r.plan
	if p.Ask != "" {
		return p.stillAbout(p.Awaiting, p.Ask), nil
	}
	switch p.Intent.Kind {
	case business.IntentCreateGoal:
		return h.createGoal(ctx, r)
	case business.IntentAccept:
		return h.accept(ctx, r)
	case business.IntentReject:
		return h.reject(ctx, r)
	case business.IntentLogSession:
		return h.logSession(ctx, r)
	case business.IntentBlocked:
		return h.blocked(ctx, r)
	case business.IntentPropose:
		return h.propose(ctx, r)
	case business.IntentEncourage:
		return h.encourage(ctx, r)
	case business.IntentReviewAnswer:
		return h.review(ctx, r)
	case business.IntentStatus:
		return h.status(ctx, r)
	case business.IntentPause:
		return h.pause(ctx, r)
	case business.IntentResume:
		return h.resume(ctx, r)
	case business.IntentCompleteGoal, business.IntentAbandonGoal:
		return h.endGoal(ctx, r)
	case business.IntentStop:
		return say(stoppedText), h.Conversations.SetStatus(ctx, r.userID, models.ConversationStopped, nil)
	case business.IntentSetTimezone:
		return h.setTimezone(ctx, r)
	case business.IntentSetPreferences:
		return h.setPreference(ctx, r)
	case business.IntentSetChannel:
		return h.setChannel(ctx, r)
	case business.IntentConnectCalendar:
		return h.connectCalendar(), nil
	case business.IntentDisconnectCalendar:
		return h.disconnectCalendar(ctx, r)
	case business.IntentHelp:
		return say(helpText), nil
	case business.IntentSmalltalk:
		return smalltalk(r), nil
	case models.TurnDeferred:
		return &outcome{text: deferredText, deferred: true}, nil
	case intentOverQuota:
		return say(overQuotaText), nil
	default:
		return say(business.Unclear(p.Intent.Question).Question), nil
	}
}

// coachAway reports whether err only means the coach could not be asked just
// now, so what was done before it still stands.
func coachAway(ctx context.Context, err error) bool {
	return ctx.Err() == nil && (errors.Is(err, business.ErrUnavailable) || errors.Is(err, business.ErrRateLimited))
}

func (h *inboundHandler) createGoal(ctx context.Context, r *request) (*outcome, error) {
	in := r.plan.Intent
	goal, err := h.Goals.CreateGoal(ctx, r.userID, in.Title, in.Description)
	if errors.Is(err, business.ErrTitleTaken) {
		for _, g := range r.goals {
			if g.Title != in.Title {
				continue
			}
			if g.Status == models.GoalStatusPaused {
				return say(pausedGoalText(g.Title)), nil
			}
			return sayAbout(g.GetID(), "", goalExistsText(g.Title)), nil
		}
	}
	if err != nil {
		return nil, err
	}

	proposal, err := h.Coach.ProposeNextAction(ctx, r.userID, goal.GetID(), r.text)
	switch {
	case err == nil:
		return h.offer(
			ctx,
			r,
			goal.GetID(),
			proposal.TaskEventID,
			"Let's start small: ",
			proposal.NextAction,
			proposal.EstimatedMinutes,
		), nil
	case coachAway(ctx, err):
		return sayAbout(goal.GetID(), "", goalSavedText(goal.Title)), nil
	default:
		return nil, err
	}
}

func (h *inboundHandler) encourage(ctx context.Context, r *request) (*outcome, error) {
	text, err := h.Coach.GetEncouragement(ctx, r.userID, r.plan.GoalID)
	return say(text), err
}

func (h *inboundHandler) propose(ctx context.Context, r *request) (*outcome, error) {
	proposal, err := h.Coach.ProposeNextAction(ctx, r.userID, r.plan.GoalID, r.text)
	if err != nil {
		return nil, err
	}
	out := h.offer(
		ctx,
		r,
		r.plan.GoalID,
		proposal.TaskEventID,
		"Next: ",
		proposal.NextAction,
		proposal.EstimatedMinutes,
	)
	if why := sentence(proposal.Rationale); why != "" {
		out.text = why + "\n" + out.text
	}
	return out, nil
}

// accept agrees to the step that was offered, at the time that was offered or that the
// person named instead.
func (h *inboundHandler) accept(ctx context.Context, r *request) (*outcome, error) {
	p := r.plan
	if p.TaskID == "" {
		return h.offerCurrent(ctx, r, sameStepLead)
	}
	result, err := h.Coach.AcceptProposal(ctx, r.userID, p.GoalID, p.TaskID, 0, p.At)
	switch {
	case errors.Is(err, business.ErrProposalChanged):
		return h.offerCurrent(ctx, r, sameStepLead)
	case errors.Is(err, business.ErrTimePassed):
		p.OwnTime = false
		return h.offerCurrent(ctx, r, "That time has gone by. Still up for this? ")
	case errors.Is(err, business.ErrTooFarAhead):
		p.OwnTime = false
		lead := fmt.Sprintf("I can plan up to %d days ahead. Until then: ", business.MaxDaysAhead)
		return h.offerCurrent(ctx, r, lead)
	case err != nil:
		return nil, err
	}
	dashboard, err := h.Coach.GetGoalDashboard(ctx, r.userID, p.GoalID)
	if err != nil {
		return nil, err
	}
	task := dashboard.CurrentTask
	if task == nil || task.TaskEventID != result.TaskEventID {
		// Finished or replaced elsewhere since.
		return p.stillAbout(awaitingMinutes, "Great, it's a plan.\n"+tellMeText), nil
	}
	reminder := result.ScheduledAt != nil && !r.quiet() &&
		h.Planner.reminds(ctx, r.userID, p.GoalID, result.TaskEventID)
	return p.stillAbout(awaitingMinutes, r.acceptedText(task, result, reminder)), nil
}

// reject sets aside the step that was offered.
func (h *inboundHandler) reject(ctx context.Context, r *request) (*outcome, error) {
	p := r.plan
	if p.TaskID == "" {
		return h.offerCurrent(ctx, r, sameStepLead)
	}
	if p.Awaiting == awaitingTime {
		return p.stillAbout("", leftAsItWasText), nil
	}
	if p.Awaiting == awaitingSlot {
		// That was about the time, not about the step.
		out := p.stillAbout(awaitingMinutes, keepTimeText)
		out.next.offeredAt = nil
		return out, nil
	}
	err := h.Coach.RejectProposal(ctx, r.userID, p.GoalID, p.TaskID, p.Intent.Reason)
	if errors.Is(err, business.ErrProposalChanged) {
		return h.offerCurrent(ctx, r, sameStepLead)
	}
	if err != nil {
		return nil, err
	}
	return sayAbout(p.GoalID, "", rejectedText), nil
}

// offerCurrent changes nothing: it puts the goal's open step to the person, as
// their answer was not about that one or came too late.
func (h *inboundHandler) offerCurrent(ctx context.Context, r *request, lead string) (*outcome, error) {
	dashboard, err := h.Coach.GetGoalDashboard(ctx, r.userID, r.plan.GoalID)
	if err != nil {
		return nil, err
	}
	task := dashboard.CurrentTask
	switch {
	case dashboard.Goal.Status != models.GoalStatusActive:
		return nil, business.ErrGoalNotActive
	case task == nil:
		return nil, business.ErrNoOpenProposal
	}
	return h.offer(ctx, r, r.plan.GoalID, task.TaskEventID, lead, task.Description, task.EstimatedMinutes), nil
}

func (h *inboundHandler) logSession(ctx context.Context, r *request) (*outcome, error) {
	goalID, in := r.plan.GoalID, r.plan.Intent
	notes := in.Text
	if notes == "" {
		notes = r.text
	}
	worked := ""
	if r.plan.Awaiting == awaitingMinutes {
		worked = r.plan.TaskID // what the question was about; another step may be open by now
	}
	err := h.Coach.CompleteSession(ctx, r.userID, goalID, worked, in.Minutes, notes, in.Completed)
	if err != nil {
		return nil, err
	}
	dashboard, err := h.Coach.GetGoalDashboard(ctx, r.userID, goalID)
	if err != nil {
		return nil, err
	}
	logged := loggedText(in.Minutes, dashboard)

	if !in.Completed {
		if task := dashboard.CurrentTask; task != nil {
			out := sayAbout(goalID, awaitingMinutes, logged+"\n"+stillOpenText(task))
			out.next.taskID = task.TaskEventID
			return out, nil
		}
		return sayAbout(goalID, "", logged+"\n"+askNextText), nil
	}
	proposal, err := h.Coach.ProposeNextAction(ctx, r.userID, goalID, "")
	switch {
	case err == nil:
		return h.offer(
			ctx,
			r,
			goalID,
			proposal.TaskEventID,
			logged+"\nNext: ",
			proposal.NextAction,
			proposal.EstimatedMinutes,
		), nil
	case coachAway(ctx, err):
		return sayAbout(goalID, "", logged+"\n"+askNextText), nil
	default:
		return nil, err
	}
}

func (h *inboundHandler) blocked(ctx context.Context, r *request) (*outcome, error) {
	reason := r.plan.Intent.Reason
	if reason == "" {
		reason = r.text
	}
	if err := h.Coach.ReportBlocked(ctx, r.userID, r.plan.GoalID, reason, r.plan.Intent.Category); err != nil {
		return nil, err
	}
	return sayAbout(r.plan.GoalID, "", blockedText(r.title(r.plan.GoalID))), nil
}

func (h *inboundHandler) review(ctx context.Context, r *request) (*outcome, error) {
	answer := r.plan.Intent.Text
	if answer == "" {
		answer = r.text
	}
	improvement, err := h.Reviews.SubmitReview(ctx, r.userID, r.plan.GoalID, &business.ReviewAnswers{
		WhatToChange: truncate(answer, business.MaxMessageChars), Confidence: neutralConfidence,
	})
	if errors.Is(err, business.ErrReviewSaved) && ctx.Err() == nil {
		return sayAbout(r.plan.GoalID, "", reviewSavedText), nil
	}
	if err != nil {
		return nil, err
	}
	lead := "Thanks for looking back. One thing to try: " + sentence(improvement.ProcessChange) + "\nNext: "
	return h.offer(
		ctx,
		r,
		r.plan.GoalID,
		improvement.TaskEventID,
		lead,
		improvement.NextAction,
		improvement.EstimatedMinutes,
	), nil
}

func (h *inboundHandler) status(ctx context.Context, r *request) (*outcome, error) {
	goals := r.goals
	if r.plan.GoalID != "" {
		goals = nil
		if g := r.goal(r.plan.GoalID); g != nil {
			goals = []*models.Goal{g}
		}
	}
	if len(goals) == 0 {
		return say(noGoalText), nil
	}
	var dashboards []*business.GoalDashboard
	for _, g := range goals[:min(len(goals), maxListedGoals)] {
		d, err := h.Coach.GetGoalDashboard(ctx, r.userID, g.GetID())
		if err != nil {
			return nil, err
		}
		dashboards = append(dashboards, d)
	}
	return say(statusText(dashboards, len(goals))), nil
}

// pause pauses one goal, or Overdo's own messages when no goal was named.
func (h *inboundHandler) pause(ctx context.Context, r *request) (*outcome, error) {
	p := r.plan
	if p.GoalID == "" {
		if p.Until == nil {
			return say(r.quietText(nil)),
				h.Conversations.SetStatus(ctx, r.userID, models.ConversationStopped, nil)
		}
		return say(r.quietText(p.Until)), h.activate(ctx, r.userID, p.Until)
	}
	goal, err := h.Goals.TransitionGoal(ctx, r.userID, p.GoalID, models.GoalStatusPaused, p.Intent.Reason)
	if err != nil {
		return nil, err
	}
	var until time.Time
	if p.Until != nil {
		until = *p.Until
	}
	if err = h.Planner.PlanResume(ctx, r.userID, p.GoalID, until); err != nil {
		return nil, err
	}
	text := r.goalPausedText(goal.Title, p.Until)
	if !p.InFocus {
		return say(text), nil
	}
	return sayAbout("", "", text), nil
}

// activate lets Overdo write first again, from until on when there is one. The
// timers of someone who had stopped have ended, so it plans new ones. It does so
// whatever the status was: an earlier try may have changed that and no more.
func (h *inboundHandler) activate(ctx context.Context, userID string, until *time.Time) error {
	if err := h.Conversations.SetStatus(ctx, userID, models.ConversationActive, until); err != nil {
		return err
	}
	return h.Planner.PlanPerson(ctx, userID)
}

// resume makes the plan's goal active or, without one, lets Overdo write first
// again. Picking up a goal does not end a silence the person asked for.
func (h *inboundHandler) resume(ctx context.Context, r *request) (*outcome, error) {
	if r.plan.GoalID == "" {
		return say(resumedText), h.activate(ctx, r.userID, nil)
	}
	goal, err := h.Goals.TransitionGoal(ctx, r.userID, r.plan.GoalID, models.GoalStatusActive, "")
	if err != nil {
		return nil, err
	}
	lead := "“" + goal.Title + "” is active again."
	if r.quiet() {
		lead += stillQuietText
	}
	out, err := h.offerOpenTask(ctx, r, goal.GetID(), lead)
	if err != nil || out != nil {
		return out, err
	}
	return sayAbout(goal.GetID(), "", lead+" "+askNextText), nil
}

func (h *inboundHandler) setTimezone(ctx context.Context, r *request) (*outcome, error) {
	prefs, err := h.Preferences.Update(ctx, r.userID,
		&business.PreferencesUpdate{Timezone: r.plan.Intent.Timezone})
	if err != nil {
		return nil, err
	}
	if err = h.Conversations.MarkTimezoneSet(ctx, r.userID); err != nil {
		return nil, err
	}
	r.prefs, r.conv.TimezoneSet = prefs, true

	lead := timezoneSetText(prefs.Timezone)
	if len(r.goals) == 0 {
		return sayAbout("", "", lead+" "+askGoalText), nil
	}
	if r.plan.GoalID != "" {
		// A step offered without a time can now be given one.
		out, offerErr := h.offerOpenTask(ctx, r, r.plan.GoalID, lead)
		if offerErr != nil || out != nil {
			return out, offerErr
		}
	}
	awaiting := r.plan.Awaiting
	if awaiting == awaitingTimezone {
		awaiting = ""
	}
	return r.plan.stillAbout(awaiting, lead+" I'll suggest times that fit your day."), nil
}

// offerOpenTask offers the goal's proposed but not yet accepted step again,
// with a fresh time. It returns nil when there is no such step.
func (h *inboundHandler) offerOpenTask(
	ctx context.Context,
	r *request,
	goalID, lead string,
) (*outcome, error) {
	dashboard, err := h.Coach.GetGoalDashboard(ctx, r.userID, goalID)
	if err != nil {
		return nil, err
	}
	task := dashboard.CurrentTask
	if task == nil || task.Accepted || dashboard.Goal.Status != models.GoalStatusActive {
		return nil, nil //nolint:nilnil // nil means "nothing to offer"
	}
	return h.offer(ctx, r, goalID, task.TaskEventID, lead+"\nNext: ", task.Description, task.EstimatedMinutes), nil
}

func (h *inboundHandler) setPreference(ctx context.Context, r *request) (*outcome, error) {
	in := r.plan.Intent
	update, ok := parsePreference(in.Field, in.Text)
	if !ok {
		return say(preferenceHint(in.Field)), nil
	}
	prefs, err := h.Preferences.Update(ctx, r.userID, update)
	if errors.Is(err, business.ErrInvalidArgument) {
		return say(preferenceHint(in.Field)), nil
	}
	if err != nil {
		return nil, err
	}
	return say(preferenceSetText(in.Field, prefs)), nil
}

func (h *inboundHandler) setChannel(ctx context.Context, r *request) (*outcome, error) {
	channel := r.plan.Intent.Channel
	if knownChannel(h.Routes, channel) == "" {
		return say(unknownChannelText(channel, h.Routes)), nil
	}
	return say(channelSetText(channel)), h.Conversations.SetChannel(ctx, r.userID, channel)
}

func smalltalk(r *request) *outcome {
	if len(r.goals) == 0 {
		if timezoneKnown(r.conv, r.prefs) {
			return sayAbout("", "", welcomeText)
		}
		return sayAbout("", awaitingTimezone, welcomeText+askTimezoneText)
	}
	return say(smalltalkText(r.title(r.plan.GoalID)))
}

// suggestTime is the time offered with a proposal of that many minutes, and
// anything there is to say about the calendar. The time is the next that is free,
// as far as the calendar can tell soon enough; without one, the next at which the
// step fits the person's working hours. It is nil when their timezone is unknown,
// since any time would then be a guess.
func (h *inboundHandler) suggestTime(
	ctx context.Context,
	r *request,
	goalID string,
	minutes int,
) (*time.Time, string) {
	if !timezoneKnown(r.conv, r.prefs) {
		return nil, ""
	}
	note := ""
	if h.Calendar != nil {
		at, err := h.Calendar.SuggestSlot(ctx, r.userID, minutes)
		switch {
		case errors.Is(err, business.ErrNoFreeSlot):
			return nil, ""
		case errors.Is(err, calendar.ErrRevoked):
			note = calendarLostText + "\n"
		case err != nil:
			util.Log(ctx).WithError(err).Warn("suggesting a time without the calendar")
		case at != nil:
			return at, ""
		}
	}
	blocks, err := h.Planner.agreedBlocks(ctx, r.userID)
	if err != nil {
		util.Log(ctx).WithError(err).Warn("suggesting a time without looking at other goals")
	}
	delete(blocks, goalID)
	others := slices.Collect(maps.Values(blocks))
	at, ok := business.NextWindowStart(r.prefs, r.now, time.Duration(minutes)*time.Minute, others)
	if !ok {
		return nil, note
	}
	return &at, note
}

// offer proposes a step with a time and waits for a yes to exactly that.
func (h *inboundHandler) offer(
	ctx context.Context,
	r *request,
	goalID, taskID, lead, action string,
	minutes int,
) *outcome {
	var at *time.Time
	var note, ask string
	if r.plan.OwnTime {
		at = r.plan.At
		ask = capitalize(r.when(*at)) + " — shall I hold it?"
	} else {
		at, note = h.suggestTime(ctx, r, goalID, minutes)
		ask = r.askText(at)
	}
	return &outcome{
		text: note + lead + stepText(action, minutes) + ".\n" + ask,
		next: &focus{goalID: goalID, awaiting: awaitingAccept, taskID: taskID, offeredAt: at},
	}
}

// explain turns an error the person can do something about into a reply. It
// returns nil for any other, which has the message redelivered.
func explain(ctx context.Context, err error, goalTitle string) *outcome {
	switch {
	case ctx.Err() != nil:
		return nil
	case errors.Is(err, business.ErrUnavailable):
		return &outcome{text: deferredText, deferred: true}
	case errors.Is(err, business.ErrRateLimited):
		return say(overQuotaText)
	case errors.Is(err, business.ErrGoalNotActive):
		return say(pausedGoalText(goalTitle))
	case errors.Is(err, business.ErrNoOpenProposal):
		return say(noProposalText)
	case errors.Is(err, business.ErrTitleTaken):
		return say(titleTakenText)
	case errors.Is(err, business.ErrTooManyGoals):
		return say(tooManyGoalsText)
	case errors.Is(err, business.ErrNotFound), errors.Is(err, business.ErrTransition):
		return say(goalGoneText)
	case errors.Is(err, business.ErrInvalidArgument):
		return say(business.UnclearQuestion)
	default:
		return nil
	}
}
