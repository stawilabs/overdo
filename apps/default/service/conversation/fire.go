package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	// FireQueued means that it is work on a calendar, which is on its queue now.
	FireQueued = "queued"
	// FireMissed means a block began too long ago to say so now.
	FireMissed = "missed"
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
	// startStillNews is how long after its start a block is still announced.
	startStillNews = 15 * time.Minute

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
	// Calendar is nil when no calendar can be connected.
	Calendar *business.CalendarService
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
	// late means it is a block start that should not be said any more.
	late bool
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
		countCheckin(ctx, kindUnknown, FireStale)
		return FireStale, nil
	}
	if err != nil {
		countCheckin(ctx, kindUnknown, resultFailed)
		return "", err
	}
	ctx = actAs(ctx, c.UserID, c.TenantID, c.PartitionID)
	if c.Version == version { // what it came to was counted when it did
		switch c.Status {
		case models.CheckinSent:
			return FireSent, f.afterStart(ctx, c)
		case models.CheckinMissed:
			return FireMissed, f.afterStart(ctx, c)
		}
	}
	result, err := f.fireVersion(ctx, c, version)
	switch {
	case err == nil || result == FireSent || result == FireMissed: // these stand, whatever came after
		countCheckin(ctx, c.Kind, result)
	case ctx.Err() == nil:
		countCheckin(ctx, c.Kind, resultFailed)
	}
	return result, err
}

func (f *Firer) fireVersion(ctx context.Context, c *models.Checkin, version uint) (string, error) {
	switch {
	case c.Version != version:
		return FireStale, nil
	case c.Status != models.CheckinScheduled:
		return FireStale, nil // calendar work that was begun without its timer
	case c.Kind == models.CheckinCalendar && f.Calendar == nil:
		return f.cancel(ctx, c)
	case c.Kind == models.CheckinCalendar:
		return FireQueued, f.Calendar.Resume(ctx, c)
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
		if err = f.endPause(ctx, r); err != nil {
			return "", err
		}
	}

	v, err := f.assess(ctx, r)
	if err != nil {
		return "", err
	}
	if v.drop || conv == nil || (c.Kind == models.CheckinBlockStart && quiet(conv, now)) {
		return f.cancel(ctx, c)
	}
	if v.due.After(now) {
		return FireRescheduled, f.Planner.place(ctx, c, v.due, v.due)
	}
	if v.late {
		if err = f.Planner.Checkins.MarkMissed(ctx, c.GetID(), c.Version); err != nil {
			return "", err
		}
		return FireMissed, f.afterStart(ctx, c)
	}
	allowed, known, err := f.allowedAt(ctx, r)
	if err != nil {
		return "", err
	}
	if !known {
		return f.cancel(ctx, c)
	}
	if allowed.After(now) {
		return FireRescheduled, f.Planner.place(ctx, c, c.AgreedAt, allowed)
	}

	err = f.send(ctx, r, v)
	if errors.Is(err, ErrRefused) {
		util.Log(ctx).WithError(err).Error("a check-in was refused", "checkin_id", c.GetID(), "kind", c.Kind)
		if err = f.forget(ctx, c); err != nil {
			return "", err
		}
		return f.cancel(ctx, c)
	}
	if err != nil {
		return "", err
	}
	return FireSent, f.afterStart(ctx, c)
}

// afterStart plans what follows once the start of a block was announced, or
// missed: the question how it went.
func (f *Firer) afterStart(ctx context.Context, c *models.Checkin) error {
	if c.Kind != models.CheckinBlockStart {
		return nil
	}
	return f.Planner.PlanGoal(ctx, c.GoalID)
}

func (f *Firer) cancel(ctx context.Context, c *models.Checkin) (string, error) {
	return FireCancelled, f.Planner.Checkins.CancelVersion(ctx, c.GetID(), c.Version)
}

// assess decides whether a check-in of an active goal still has a point, and when.
func (f *Firer) assess(ctx context.Context, r *firing) (*verdict, error) {
	if r.goal.Status != models.GoalStatusActive {
		return &verdict{drop: true}, nil
	}
	var older []string
	if r.c.Kind == models.CheckinBlockFollowup {
		older = []string{r.c.SlotKey}
	}
	events, err := f.Planner.Events.ListFromTasks(ctx, r.goal.GetID(), older...)
	if err != nil {
		return nil, err
	}
	step := openStep(events)
	v := &verdict{next: focus{goalID: r.goal.GetID()}}
	v.step = stepText(shorten(step.Description, maxTemplateStep), step.EstimatedMinutes)
	task, start, end := agreedBlock(events)

	switch r.c.Kind {
	case models.CheckinBlockStart:
		v.drop = task != r.c.SlotKey
		v.late = !r.now.Before(end) || r.now.Sub(start) > startStillNews
		v.due = start
		v.next.awaiting, v.next.taskID = awaitingMinutes, task
	case models.CheckinBlockFollowup:
		// The block took place, whatever step was offered or accepted since. After
		// stalledAfter the goal is stalled, and that is another message.
		_, _, end = latestBlock(events)
		v.drop = !worthAsking(events, r.c.SlotKey) || r.now.Sub(end) > stalledAfter
		v.due = end.Add(followUpAfter)
		v.step = stepText(shorten(stepNamed(events, r.c.SlotKey).Description, maxTemplateStep), 0)
		v.next.awaiting, v.next.taskID = awaitingMinutes, r.c.SlotKey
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
	case models.CheckinResumeGoal:
		v.due = r.c.AgreedAt
	default:
		v.drop = true
	}
	v.due = wholeSecond(v.due)
	return v, nil
}

// allowedAt returns when the person may next be written to, which is r.now when
// they may be now. It reports false when nobody can tell: they asked for silence
// without an end, or their timezone is unknown. Their timers are then planned
// anew once they end the silence or set it. A block starts when the person said
// it does.
func (f *Firer) allowedAt(ctx context.Context, r *firing) (time.Time, bool, error) {
	if r.c.Kind == models.CheckinBlockStart {
		return r.now, true, nil
	}
	prefs, err := f.Planner.Preferences.GetByUserID(ctx, r.c.UserID)
	if repository.IsNotFound(err) {
		prefs, err = &models.UserPreferences{}, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	if r.conv.Status == models.ConversationStopped || !timezoneKnown(r.conv, prefs) {
		return time.Time{}, false, nil
	}
	loc, err := time.LoadLocation(prefs.Timezone)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("timezone of a person: %w", err)
	}

	from := r.now
	if quiet(r.conv, r.now) {
		from = wholeSecond(r.conv.PausedUntil.Add(time.Second - 1)) // not before it ends
	}
	at := from.In(loc)
	if at.Hour() < windowOpens || at.Hour() >= windowCloses {
		at = nextMorning(at, r.c.UserID)
	}
	if at.After(r.now) || r.c.MessageID != "" { // counted when the id was stored
		return at, true, nil
	}
	ok, err := f.Usage.ClaimCheckin(ctx, r.c, at, maxDailyCheckins)
	if err != nil {
		return time.Time{}, false, err
	}
	if !ok {
		return nextMorning(at, r.c.UserID), true, nil
	}
	return at, true, nil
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
	marked, err := f.Planner.Checkins.MarkSent(ctx, r.c.GetID(), r.c.Version, messageID)
	if err == nil && !marked {
		// Another call was faster, or the goal moved on meanwhile.
		util.Log(ctx).Warn("a check-in was sent that is no longer scheduled at this version",
			"checkin_id", r.c.GetID(), "version", r.c.Version, "message_id", messageID)
	}
	return err
}

func (f *Firer) deliver(ctx context.Context, r *firing, v *verdict) (string, error) {
	messageID, err := f.Planner.Checkins.ClaimMessageID(ctx, r.c.GetID(), r.c.Version, util.IDString())
	if err != nil {
		return "", err
	}
	name := templateOf(r.c.Kind)
	vars := map[string]string{varGoal: shorten(r.goal.Title, maxTemplateGoal), varStep: v.step}
	text, err := renderTemplate(name, vars)
	if err != nil {
		return "", err
	}
	// First, so that an answer that comes at once is understood.
	said := exchange{MessageID: messageID, Overdo: text}
	if err = remember(ctx, f.States, r.c.UserID, said, &v.next); err != nil {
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

// remember turns the conversation to what was said, once for each message. Without
// next it stays with what it was about.
func remember(
	ctx context.Context,
	states repository.StateRepository,
	userID string,
	said exchange,
	next *focus,
) error {
	said.Overdo = truncate(said.Overdo, maxRecentChars)
	return changeState(ctx, states, userID, func(state *models.ConversationState) (bool, error) {
		known, err := hasExchange(state.Turns, said.MessageID)
		if err != nil || known {
			return false, err
		}
		if state.Turns, err = addExchange(state.Turns, said); err != nil {
			return false, err
		}
		if next != nil {
			state.FocusGoalID, state.Awaiting = next.goalID, next.awaiting
			state.OfferedTaskID, state.OfferedAt = next.taskID, next.offeredAt
		}
		return true, nil
	})
}

// forget takes back what remember noted of a check-in that the person never got.
// If nothing was said after it, nothing waits for an answer to it either.
func (f *Firer) forget(ctx context.Context, c *models.Checkin) error {
	stored, err := f.Planner.Checkins.Get(ctx, c.GetID())
	if err != nil {
		return err
	}
	return changeState(ctx, f.States, c.UserID, func(state *models.ConversationState) (bool, error) {
		all, decodeErr := decodeExchanges(state.Turns)
		at := slices.IndexFunc(all, func(e exchange) bool { return e.MessageID == stored.MessageID })
		if decodeErr != nil || at < 0 {
			return false, decodeErr
		}
		if at == len(all)-1 {
			state.Awaiting, state.OfferedTaskID, state.OfferedAt = "", "", nil
		}
		raw, encodeErr := json.Marshal(slices.Delete(all, at, at+1))
		if encodeErr != nil {
			return false, fmt.Errorf("encode recent turns: %w", encodeErr)
		}
		state.Turns = raw
		return true, nil
	})
}

// changeState saves the person's conversation state if change reports that it
// changed it, again when someone else was faster.
func changeState(
	ctx context.Context,
	states repository.StateRepository,
	userID string,
	change func(state *models.ConversationState) (bool, error),
) error {
	var err error
	for range stateSaveTries {
		var state *models.ConversationState
		state, err = states.Get(ctx, userID)
		if repository.IsNotFound(err) {
			state, err = &models.ConversationState{UserID: userID}, nil
		}
		if err != nil {
			return err
		}
		changed, changeErr := change(state)
		if changeErr != nil || !changed {
			return changeErr
		}
		if err = states.Save(ctx, state); !errors.Is(err, repository.ErrConflict) {
			return err
		}
	}
	return err
}

// endPause makes the goal active at the time the person gave, whether or not
// they can be told by then. What it does is done once for that time: a pause the
// person asked for since is left alone.
func (f *Firer) endPause(ctx context.Context, r *firing) error {
	if r.goal.Status != models.GoalStatusPaused && r.goal.Status != models.GoalStatusActive {
		return nil
	}
	// For an active goal this records the event that an earlier try did not.
	key := fmt.Sprintf("checkin:%s:%d", r.c.GetID(), r.c.AgreedAt.Unix())
	goal, err := f.Goals.TransitionGoal(business.WithTurnKey(ctx, key, r.c.AgreedAt),
		r.c.UserID, r.goal.GetID(), models.GoalStatusActive, "")
	if errors.Is(err, business.ErrTransition) {
		return nil // it was completed or given up meanwhile
	}
	if err != nil {
		return err
	}
	r.goal = goal
	return nil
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

// stepNamed returns the step that was proposed as task, or an empty one.
func stepNamed(events []*models.Event, task string) models.TaskProposedPayload {
	var step models.TaskProposedPayload
	for _, e := range events {
		if e.GetID() == task {
			_ = json.Unmarshal(e.Payload, &step)
		}
	}
	return step
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
