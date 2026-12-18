package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// What became of a check-in whose timer fired.
const (
	// FireStale means the timer is not that of the check-in's current version.
	FireStale = "stale"
	// FireCancelled means there was nothing to say any more.
	FireCancelled = "cancelled"
	// FireRescheduled means it is not time yet; another timer was set.
	FireRescheduled = "rescheduled"
	// FireSent means the person has the message.
	FireSent = "sent"
)

const (
	// Overdo writes first between these hours where the person is.
	windowOpens, windowCloses = 8, 20
	// morningSpreadSeconds is how long after the window opens the last person hears.
	morningSpreadSeconds = 3600
	// maxDailyCheckins is how many messages a person gets a day, not counting
	// those at a time they agreed to.
	maxDailyCheckins = 3
	// followUpAfter is how long after a block its follow-up is due.
	followUpAfter = 30 * time.Minute
	// timezoneWait is when to look again whether the person's timezone is known.
	timezoneWait = 24 * time.Hour

	awaitingReview = "review"
)

// FirerDeps is what firing check-ins works with, beside the planner's own.
type FirerDeps struct {
	Planner       *Planner
	Goals         *business.GoalService
	Conversations repository.ConversationRepository
	States        repository.StateRepository
	Usage         repository.LLMUsageRepository
	Messenger     Messenger
}

// Firer says what a check-in is about when its time has come.
type Firer struct{ FirerDeps }

// NewFirer creates a firer.
func NewFirer(deps FirerDeps) *Firer { return &Firer{deps} }

// firing is one check-in being fired.
type firing struct {
	c    *models.Checkin
	goal *models.Goal
	// conv is nil for someone who never opened a conversation.
	conv *models.Conversation
	now  time.Time
}

// verdict is what the state of a goal makes of a check-in.
type verdict struct {
	// drop means it has no point any more.
	drop bool
	// due is when it has one; a time to come means waiting again.
	due time.Time
	// step is the open step, for the message to name.
	step string
	// next is what the conversation turns to with the message.
	next focus
}

// Fire handles the timer of one version of a check-in and returns one of the
// Fire results. It may be called again, or several times at once: the message id
// is stored before the first send and the notification service shows one message
// per id. An error means that firing again may help.
func (f *Firer) Fire(ctx context.Context, checkinID string, version uint) (string, error) {
	c, err := f.Planner.Checkins.Get(ctx, checkinID)
	if repository.IsNotFound(err) {
		return FireStale, nil
	}
	if err != nil {
		return "", err
	}
	ctx = actAs(ctx, c.UserID, c.TenantID, c.PartitionID)
	switch {
	case c.Version != version || c.Status == models.CheckinCancelled:
		return FireStale, nil
	case c.Status == models.CheckinSent:
		return FireSent, f.afterSend(ctx, c)
	}
	result, err := f.fire(ctx, c)
	if errors.Is(err, repository.ErrConflict) {
		return f.lost(ctx, c)
	}
	return result, err
}

// lost settles a fire that found c changed under it. When c moved on, the timer
// is stale; otherwise something else changed, and firing again will do.
func (f *Firer) lost(ctx context.Context, c *models.Checkin) (string, error) {
	stored, err := f.Planner.Checkins.Get(ctx, c.GetID())
	if err != nil {
		return "", err
	}
	if live(stored) && stored.Version == c.Version {
		return "", fmt.Errorf("fire check-in: %w", repository.ErrConflict)
	}
	return FireStale, nil
}

func (f *Firer) fire(ctx context.Context, c *models.Checkin) (string, error) {
	goal, err := f.Planner.Goals.GetByID(ctx, c.GoalID)
	if repository.IsNotFound(err) {
		return f.cancel(ctx, c)
	}
	if err != nil {
		return "", err
	}
	conv, err := f.Conversations.Get(ctx, c.UserID)
	if err != nil && !repository.IsNotFound(err) {
		return "", err
	}
	if err != nil {
		conv = nil
	}
	// The timer is the clock: ours may be a little behind it.
	now := later(f.Planner.Now(), c.DueAt)
	r := &firing{c: c, goal: goal, conv: conv, now: now}
	if c.Kind == models.CheckinResumeGoal {
		return f.resume(ctx, r)
	}

	v, err := f.assess(ctx, r)
	if err != nil {
		return "", err
	}
	if v.drop || conv == nil || (c.Kind == models.CheckinBlockStart && quiet(conv, now)) {
		return f.cancel(ctx, c)
	}
	if v.due.After(now) {
		return f.reschedule(ctx, c, v.due)
	}
	allowed, err := f.allowedAt(ctx, r)
	if err != nil {
		return "", err
	}
	if allowed.After(now) {
		return f.reschedule(ctx, c, allowed)
	}

	err = f.send(ctx, r, v)
	if errors.Is(err, ErrRefused) {
		util.Log(ctx).WithError(err).Error("a check-in was refused", "checkin_id", c.GetID(), "kind", c.Kind)
		return f.cancel(ctx, c)
	}
	if err != nil {
		return "", err
	}
	return FireSent, f.afterSend(ctx, c)
}

// afterSend plans what follows from a check-in that was sent: how a block went
// is asked once its start was announced.
func (f *Firer) afterSend(ctx context.Context, c *models.Checkin) error {
	if c.Kind != models.CheckinBlockStart {
		return nil
	}
	return f.Planner.PlanGoal(ctx, c.GoalID)
}

func (f *Firer) cancel(ctx context.Context, c *models.Checkin) (string, error) {
	return FireCancelled, f.Planner.Checkins.CancelVersion(ctx, c.GetID(), c.Version)
}

// reschedule sets another timer. The message id stays: a message that was sent
// without our knowing must not be followed by a second one.
func (f *Firer) reschedule(ctx context.Context, c *models.Checkin, due time.Time) (string, error) {
	return FireRescheduled, f.Planner.place(ctx, c, due)
}

// assess decides whether a check-in of an active goal still has a point, and when.
func (f *Firer) assess(ctx context.Context, r *firing) (*verdict, error) {
	if r.goal.Status != models.GoalStatusActive {
		return &verdict{drop: true}, nil
	}
	events, err := f.Planner.Events.ListFromTasks(ctx, r.goal.GetID())
	if err != nil {
		return nil, err
	}
	step := openStep(events)
	v := &verdict{step: stepText(step.Description, step.EstimatedMinutes), next: focus{goalID: r.goal.GetID()}}
	task, start, end := agreedBlock(events)

	switch r.c.Kind {
	case models.CheckinBlockStart:
		v.drop = task != r.c.SlotKey || !r.now.Before(end)
		v.due = start
		v.next.awaiting, v.next.taskID = awaitingMinutes, task
	case models.CheckinBlockFollowup:
		// After stalledAfter the goal is stalled, and that is another message.
		v.drop = task != r.c.SlotKey || !worthAsking(events, task) || r.now.Sub(end) > stalledAfter
		v.due = end.Add(followUpAfter)
		v.step = stepText(step.Description, 0)
		v.next.awaiting, v.next.taskID = awaitingMinutes, task
	case models.CheckinReviewDue:
		due, ok, dueErr := f.Planner.reviewDue(ctx, r.goal, r.c)
		if dueErr != nil {
			return nil, dueErr
		}
		v.drop = !ok
		v.due = due.Add(jitter(r.c.UserID))
		v.next.awaiting = awaitingReview
	case models.CheckinStalled:
		recent, recentErr := f.Planner.Events.ListRecentByGoal(ctx, r.goal.GetID(), 1)
		if recentErr != nil {
			return nil, recentErr
		}
		last := later(r.goal.CreatedAt, end) // an agreed block to come is no standstill
		for _, e := range recent {
			last = later(last, e.CreatedAt)
		}
		v.due = last.Add(stalledAfter + jitter(r.c.UserID))
	default:
		v.drop = true
	}
	v.due = wholeSecond(v.due)
	return v, nil
}

// allowedAt returns when the person may next be written to, which is now or
// earlier when they may be. A block starts when the person said it does.
func (f *Firer) allowedAt(ctx context.Context, r *firing) (time.Time, error) {
	if r.c.Kind == models.CheckinBlockStart {
		return r.now, nil
	}
	prefs, err := f.Planner.Preferences.GetByUserID(ctx, r.c.UserID)
	if repository.IsNotFound(err) {
		prefs, err = &models.UserPreferences{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if !timezoneKnown(r.conv, prefs) {
		return r.now.Add(timezoneWait), nil
	}
	loc, err := time.LoadLocation(prefs.Timezone)
	if err != nil {
		return time.Time{}, fmt.Errorf("timezone of a person: %w", err)
	}

	local := r.now.In(loc)
	if quiet(r.conv, r.now) {
		from := r.now
		if r.conv.Status != models.ConversationStopped {
			from = *r.conv.PausedUntil
		}
		return nextMorning(from.In(loc), r.c.UserID), nil
	}
	if local.Hour() < windowOpens || local.Hour() >= windowCloses {
		return nextMorning(local, r.c.UserID), nil
	}
	if r.c.MessageID != "" {
		return r.now, nil // counted when the id was stored
	}
	ok, err := f.Usage.ClaimCheckin(ctx, r.c, local, maxDailyCheckins)
	if err != nil {
		return time.Time{}, err
	}
	if !ok {
		return nextMorning(local, r.c.UserID), nil
	}
	return r.now, nil
}

// nextMorning is when the person is next written to after local, which is in
// their timezone: the window opens, plus their share of the spread.
func nextMorning(local time.Time, userID string) time.Time {
	day := local.Day()
	if local.Hour() >= windowOpens {
		day++
	}
	opens := time.Date(local.Year(), local.Month(), day, windowOpens, 0, 0, 0, local.Location())
	return opens.Add(share(userID, morningSpreadSeconds))
}

// send says it, under one message id however often it runs for a version.
func (f *Firer) send(ctx context.Context, r *firing, v *verdict) error {
	messageID, err := f.deliver(ctx, r, v)
	if err != nil {
		return err
	}
	// False means that the goal moved on meanwhile or another call was faster.
	_, err = f.Planner.Checkins.MarkSent(ctx, r.c.GetID(), r.c.Version, messageID)
	return err
}

func (f *Firer) deliver(ctx context.Context, r *firing, v *verdict) (string, error) {
	messageID, err := f.Planner.Checkins.ClaimMessageID(ctx, r.c.GetID(), r.c.Version, util.IDString())
	if err != nil {
		return "", err
	}
	name := templateOf(r.c.Kind)
	vars := map[string]string{varGoal: r.goal.Title, varStep: v.step}
	text, err := renderTemplate(name, vars)
	if err != nil {
		return "", err
	}
	// First, so that an answer that comes at once is understood.
	if err = f.remember(ctx, r.c.UserID, exchange{MessageID: messageID, Overdo: text}, v.next); err != nil {
		return "", err
	}
	return messageID, f.Messenger.SendTemplate(ctx, r.c.UserID, r.conv.Channel, messageID, name, vars)
}

// templateOf returns the name of the template for a kind of check-in.
func templateOf(kind string) string {
	switch kind {
	case models.CheckinStalled:
		return "overdo_stalled"
	case models.CheckinResumeGoal:
		return "overdo_resumed"
	default:
		return "overdo_" + kind
	}
}

// remember turns the conversation to what was said, once for each message.
func (f *Firer) remember(ctx context.Context, userID string, said exchange, next focus) error {
	var err error
	for range stateSaveTries {
		var state *models.ConversationState
		state, err = f.States.Get(ctx, userID)
		if repository.IsNotFound(err) {
			state, err = &models.ConversationState{UserID: userID}, nil
		}
		if err != nil {
			return err
		}
		known, knownErr := hasExchange(state.Turns, said.MessageID)
		if knownErr != nil || known {
			return knownErr
		}
		said.Overdo = truncate(said.Overdo, maxRecentChars)
		if state.Turns, err = addExchange(state.Turns, said); err != nil {
			return err
		}
		state.FocusGoalID, state.Awaiting = next.goalID, next.awaiting
		state.OfferedTaskID, state.OfferedAt = next.taskID, next.offeredAt
		if err = f.States.Save(ctx, state); !errors.Is(err, repository.ErrConflict) {
			return err
		}
	}
	return err
}

// resume ends a pause at the time the person gave. The goal is active again
// whether or not they can be told, and a crash on the way is made up for.
func (f *Firer) resume(ctx context.Context, r *firing) (string, error) {
	messageID := "" // of what they were told
	if r.goal.Status == models.GoalStatusPaused && r.conv != nil && !quiet(r.conv, r.now) {
		events, err := f.Planner.Events.ListFromTasks(ctx, r.goal.GetID())
		if err != nil {
			return "", err
		}
		step := openStep(events)
		messageID, err = f.deliver(ctx, r, &verdict{
			step: stepText(step.Description, step.EstimatedMinutes), next: focus{goalID: r.goal.GetID()},
		})
		if errors.Is(err, ErrRefused) {
			messageID = ""
		} else if err != nil {
			return "", err
		}
	}

	if r.goal.Status == models.GoalStatusPaused || r.goal.Status == models.GoalStatusActive {
		// For an active goal this records the event that an earlier try did not.
		key := fmt.Sprintf("checkin:%s:%d", r.c.GetID(), r.c.Version)
		_, err := f.Goals.TransitionGoal(business.WithTurnKey(ctx, key, r.c.DueAt),
			r.c.UserID, r.goal.GetID(), models.GoalStatusActive, "")
		if err != nil && !errors.Is(err, business.ErrTransition) {
			return "", err
		}
	}
	if messageID == "" {
		return f.cancel(ctx, r.c)
	}
	// False when the resumed goal has cancelled the check-in, which ends it too.
	_, err := f.Planner.Checkins.MarkSent(ctx, r.c.GetID(), r.c.Version, messageID)
	return FireSent, err
}

// openStep returns the step the goal is at, or an empty one.
func openStep(events []*models.Event) models.TaskProposedPayload {
	var step models.TaskProposedPayload
	if task := business.CurrentTask(events); task.Proposal != nil {
		// One that cannot be read is left out of the message.
		_ = json.Unmarshal(task.Proposal.Payload, &step)
	}
	return step
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
