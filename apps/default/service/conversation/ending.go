package conversation

import (
	"context"
	"strings"
	"time"

	"github.com/rs/xid"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
)

// asksToEnd reports whether awaiting waits for a yes to ending a goal. The state's
// OfferedTaskID is then the last event of that goal, and OfferedAt when it was asked.
func asksToEnd(awaiting string) bool {
	awaiting = strings.TrimSuffix(awaiting, askedAgain)
	return awaiting == awaitingComplete || awaiting == awaitingAbandon
}

// turnTo records what the conversation is about after something was said. Without next
// that stays, but a question whether to end a goal is over: a later "ok" may answer
// what was said since.
func turnTo(state *models.ConversationState, next *focus) {
	if next != nil {
		state.FocusGoalID, state.Awaiting = next.goalID, next.awaiting
		state.OfferedTaskID, state.OfferedAt = next.taskID, next.offeredAt
	} else if asksToEnd(state.Awaiting) {
		state.Awaiting, state.OfferedTaskID, state.OfferedAt = "", "", nil
	}
}

// seenAt is when Overdo first saw hd's own message.
func seenAt(hd *hold) time.Time {
	if hd.fresh {
		return hd.arrived
	}
	return hd.turn.CreatedAt // in whole seconds, rounded down
}

// idBefore reports whether the time in a message's id, which the person's app chose,
// is before t.
func idBefore(messageID string, t time.Time) bool {
	id, err := xid.FromString(messageID)
	return err == nil && id.Time().Before(t)
}

// answersEnding reads the answer to the question whether to end a goal, which is
// about that goal only. It reports false when the message is about something else. A
// yes from before the question was meant for something else too, so it is asked again.
func (p *plan) answersEnding(r *request, state *models.ConversationState) bool {
	var kind string
	awaiting, again := strings.CutSuffix(state.Awaiting, askedAgain)
	switch awaiting {
	case awaitingComplete:
		kind = business.IntentCompleteGoal
	case awaitingAbandon:
		kind = business.IntentAbandonGoal
	default:
		return false
	}
	in := p.Intent
	if state.FocusGoalID == "" || in.At != "" || (in.GoalRef != "" && in.GoalRef != state.FocusGoalID) {
		return false
	}
	switch in.Kind {
	case business.IntentAccept, kind:
		p.Intent.Kind, p.Seen = kind, state.OfferedTaskID
		seen := state.OfferedAt != nil && !r.seen.Before(*state.OfferedAt)
		p.Again = again || (seen && idBefore(r.messageID, *state.OfferedAt))
		p.Sure = seen && (again || !p.Again)
	case business.IntentReject:
		p.Ask, p.Awaiting = "OK, “"+r.title(state.FocusGoalID)+"” stays open. "+askNextText, ""
	default:
		return false
	}
	p.GoalID, p.InFocus = state.FocusGoalID, true
	return true
}

// pickGoalToEnd chooses the goal the person named, or the only one there is, and
// otherwise asks. The one being talked about need not be the one they mean.
func (p *plan) pickGoalToEnd(r *request, state *models.ConversationState) {
	switch {
	case p.Intent.GoalRef != "":
		p.GoalID, p.Sure = p.Intent.GoalRef, p.Intent.Kind == business.IntentCompleteGoal
	case len(r.goals) == 0:
		p.Ask = noGoalText
	case len(r.goals) == 1:
		p.GoalID = r.goals[0].GetID()
	default:
		p.Ask, p.Awaiting = whichGoalText(r.goals), awaitingGoal
	}
	p.InFocus = p.GoalID == state.FocusGoalID
}

// endGoal completes or gives up the plan's goal, which cannot be taken back. Unless
// the plan is sure, and the goal is as it was when the person said yes, it asks first.
func (h *inboundHandler) endGoal(ctx context.Context, r *request) (*outcome, error) {
	p, kind := r.plan, r.plan.Intent.Kind
	status, awaiting := models.GoalStatusCompleted, awaitingComplete
	if kind == business.IntentAbandonGoal {
		status, awaiting = models.GoalStatusAbandoned, awaitingAbandon
	}
	d, err := h.Coach.GetGoalDashboard(ctx, r.userID, p.GoalID)
	if err != nil {
		return nil, err
	}
	open := d.Goal.Status == models.GoalStatusActive || d.Goal.Status == models.GoalStatusPaused
	switch {
	case open:
		last := ""
		if n := len(d.RecentEvents); n > 0 {
			last = d.RecentEvents[n-1].GetID()
		}
		if p.Again {
			awaiting += askedAgain
		}
		if !p.Sure || (p.Seen != "" && p.Seen != last) {
			now := time.Now() // the clock of writtenAt
			return &outcome{
				text: endGoalText(kind, d.Goal.Title),
				next: &focus{goalID: p.GoalID, awaiting: awaiting, taskID: last, offeredAt: &now},
			}, nil
		}
	case d.Goal.Status != status: // otherwise an earlier try got this far
		return say(goalGoneText), nil
	}
	if _, err = h.Goals.TransitionGoal(ctx, r.userID, p.GoalID, status, p.Intent.Reason); err != nil {
		return nil, err
	}
	text := goalEndedText(kind, d)
	if !p.InFocus {
		return say(text), nil
	}
	return sayAbout("", "", text), nil
}
