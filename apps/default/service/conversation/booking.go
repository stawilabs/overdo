package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

const (
	// bookingRetryFor outlasts a minute that a provider or another call for the same
	// person asks to wait. Anything longer is left to the queue.
	bookingRetryFor = 70 * time.Second
	// answersWithin is how long after a yes its outcome still counts as an answer, for
	// someone who does not want to be written to first.
	answersWithin = 15 * time.Minute
)

// BookingDeps is what the worker on people's calendars works with.
type BookingDeps struct {
	Calendar *business.CalendarService
	Goals    repository.GoalRepository

	// The rest is for telling people, and is left out without conversations.
	Conversations repository.ConversationRepository
	States        repository.StateRepository
	Preferences   *business.PreferencesService
	Messenger     Messenger

	// RetryFor is how long one delivery keeps trying; 0 means 70 seconds.
	RetryFor time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

type bookingWorker struct{ BookingDeps }

// NewBookingWorker returns the worker that has calendars follow what happens to
// goals, and tells people how a booking went.
func NewBookingWorker(deps BookingDeps) queue.SubscribeWorker {
	if deps.RetryFor == 0 {
		deps.RetryFor = bookingRetryFor
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &bookingWorker{deps}
}

// CalendarQueueOptions register the queue of calendar work at uri, which the
// calendar service publishes to, and worker on it.
func CalendarQueueOptions(uri string, worker queue.SubscribeWorker) []frame.Option {
	return ownQueueOptions(business.CalendarQueue, uri, worker)
}

// Handle implements queue.SubscribeWorker.
func (w *bookingWorker) Handle(ctx context.Context, _ map[string]string, body []byte) error {
	var op business.CalendarOp
	if err := json.Unmarshal(body, &op); err != nil || op.GoalID+op.LinkID == "" {
		return fmt.Errorf("calendar work: %w", queue.ErrDecode)
	}
	if op.LinkID != "" {
		return retry(ctx, w.RetryFor, op.LinkID, func() error { return w.tellConnected(ctx, op.LinkID) })
	}
	return retry(ctx, w.RetryFor, op.GoalID, func() error { return w.sync(ctx, op.GoalID) })
}

func (w *bookingWorker) sync(ctx context.Context, goalID string) error {
	goal, err := w.Goals.GetByID(ctx, goalID)
	if repository.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx = actAs(ctx, goal.UserID, goal.TenantID, goal.PartitionID)
	for {
		booking, syncErr := w.Calendar.Sync(ctx, goalID)
		if syncErr != nil || booking == nil {
			return syncErr
		}
		if err = w.tell(ctx, goal.UserID, booking); err != nil {
			return err
		}
		util.Log(ctx).Info("calendar followed a goal", "goal_id", goalID, "reason", booking.Reason)
		if err = w.Calendar.Settle(ctx, booking); err != nil {
			return err
		}
	}
}

// tell writes the outcome of b to the person, if there is anything to say and they
// have a conversation. It may run again: the message id stays the same.
func (w *bookingWorker) tell(ctx context.Context, userID string, b *business.Booking) error {
	if w.Conversations == nil {
		return nil
	}
	conv, err := w.Conversations.Get(ctx, userID)
	if repository.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	now := w.Now()
	if quiet(conv, now) && now.Sub(b.AcceptedAt) > answersWithin {
		return nil
	}
	prefs, err := w.Preferences.GetOrCreate(ctx, userID)
	if err != nil {
		return err
	}
	text, next := (&request{userID: userID, now: now, conv: conv, prefs: prefs}).bookingText(b)
	if text == "" {
		return nil
	}
	// First, so that an answer that comes at once is understood.
	if err = remember(ctx, w.States, userID, exchange{MessageID: b.MessageID, Overdo: text}, next); err != nil {
		return err
	}
	err = w.Messenger.Send(ctx, userID, conv.Channel, b.MessageID, "", text)
	if errors.Is(err, ErrRefused) {
		util.Log(ctx).WithError(err).Error("the outcome of a booking was refused", "goal_id", b.GoalID)
		return nil
	}
	return err
}

// bookingText says how a booking went, and what the conversation turns to with
// that, or nil when it stays where it is.
func (r *request) bookingText(b *business.Booking) (string, *focus) {
	var problem string
	switch b.Reason {
	case "":
		return fmt.Sprintf("It's in your calendar for %s: %s.", r.when(b.Start), stepText(b.Step, b.Minutes)), nil
	case models.ReasonDisconnected:
		return calendarLostText, nil
	case models.ReasonUnusable:
		return calendarRefusedText, nil
	case models.ReasonNotRemoved:
		return "I couldn't take the block for " + r.when(b.Start) + " out of your calendar. " +
			"Please delete it there yourself.", nil
	case models.ReasonTooLate:
		return "I couldn't get the block for " + r.when(b.Start) + " into your calendar in time. Our plan stands.", nil
	case models.ReasonSlotTaken:
		problem = "That time just filled up"
	case models.ReasonDayFull:
		problem = "That day already has as many Overdo blocks in your calendar as I add"
	case models.ReasonOutsideHours:
		problem = "That's outside your working hours, so I left it out of your calendar"
	default: // they know
		return "", nil
	}
	if b.NextSlot == nil {
		return problem + ", and I see no free time in the coming days. Our plan stands, just not in your calendar.", nil
	}
	return problem + " — how about " + r.when(*b.NextSlot) + "?", &focus{
		goalID: b.GoalID, awaiting: awaitingSlot, taskID: b.TaskEventID, offeredAt: b.NextSlot,
	}
}
