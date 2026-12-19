package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/data"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

const (
	// bookingRetryFor rides out another call for the same person, or a short hiccup.
	// Work that takes longer leaves the queue and comes back with a timer.
	bookingRetryFor = 20 * time.Second
	// maxOtherWork is how much other calendar work of a person may be going on.
	maxOtherWork = 2
	// Work that has to wait does so for as long as it has been waiting, within these.
	minWorkWait, maxWorkWait = time.Minute, 15 * time.Minute
	// waitSpread is the share of a wait by which people's work is spread, up to
	// maxWaitSpread.
	waitSpread    = 4
	maxWaitSpread = 3 * time.Minute
	// answersWithin is how long after a yes its outcome still counts as an answer, for
	// someone who does not want to be written to first.
	answersWithin = 15 * time.Minute
)

// BookingDeps is what the worker on people's calendars works with.
type BookingDeps struct {
	Calendar *business.CalendarService
	Goals    repository.GoalRepository

	// The rest is left out without conversations. Planner keeps the time of work that
	// has to wait, which otherwise stays on the queue, and the others tell people.
	Planner       *Planner
	Conversations repository.ConversationRepository
	States        repository.StateRepository
	Preferences   *business.PreferencesService
	Messenger     Messenger

	// RetryFor is how long one delivery keeps trying; 0 means 20 seconds.
	RetryFor time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

var errTooMuchWork = errors.New("enough calendar work of this person is going on already")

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
	id, what := op.GoalID, w.sync
	if op.LinkID != "" {
		id, what = op.LinkID, w.tellConnected
	}
	var work *models.Checkin
	var failed error
	err := retry(ctx, w.RetryFor, id, func() error {
		var err error
		if work, err = w.begin(ctx, op); err != nil {
			failed = err
		}
		return err
	})
	if err != nil {
		return err
	}
	if work == nil {
		// A try that failed may have been stored all the same. Then the worker who has it
		// is this one, so the message has to come again, once the work is free.
		return failed
	}
	ctx = actAs(ctx, work.UserID, work.TenantID, work.PartitionID)
	if err = w.room(ctx, work); err == nil {
		err = retry(ctx, w.RetryFor, id, func() error { return what(ctx, id) })
	}
	switch {
	case err == nil:
		// If this fails, the message comes again, as there may be more to do.
		return w.Calendar.Finish(ctx, work)
	case ctx.Err() != nil:
		return err
	case w.Planner == nil:
		return errors.Join(err, w.Calendar.Work.Return(ctx, work, w.Now()))
	}
	return w.wait(ctx, work, err)
}

// begin takes up the work of op. It returns nil when its goal or link is gone, or
// another worker is at it, who does it once more then.
func (w *bookingWorker) begin(ctx context.Context, op business.CalendarOp) (*models.Checkin, error) {
	var of data.BaseModel
	if op.LinkID != "" {
		link, err := w.Calendar.Link(ctx, op.LinkID)
		if err != nil {
			return nil, w.unlessGone(ctx, op, err)
		}
		op.UserID, of = link.UserID, link.BaseModel
	} else {
		goal, err := w.Goals.GetByID(ctx, op.GoalID)
		if err != nil {
			return nil, w.unlessGone(ctx, op, err)
		}
		op.UserID, of = goal.UserID, goal.BaseModel
	}
	work := op.Work()
	work.CopyPartitionInfo(&of)
	return w.Calendar.Work.Begin(ctx, work, w.Now())
}

// unlessGone returns err, unless it says that what op is about is gone: then the work
// is over, so that nothing queues it again.
func (w *bookingWorker) unlessGone(ctx context.Context, op business.CalendarOp, err error) error {
	if repository.IsNotFound(err) {
		return w.Calendar.Work.Drop(ctx, op.Work(), w.Now())
	}
	return err
}

// room fails when the person has enough going on already: each piece keeps a worker
// busy, and their calls wait for each other.
func (w *bookingWorker) room(ctx context.Context, work *models.Checkin) error {
	others, err := w.Calendar.Work.CountOthers(ctx, work, w.Now())
	if err == nil && others > maxOtherWork {
		err = errTooMuchWork
	}
	return err
}

// wait takes work off the queue until it is worth another try, so that what one
// person or one provider holds up does not hold up anyone else.
func (w *bookingWorker) wait(ctx context.Context, work *models.Checkin, why error) error {
	now := w.Now()
	wait := min(max(now.Sub(work.AgreedAt), minWorkWait), maxWorkWait)
	var throttled *calendar.ThrottledError
	if errors.As(why, &throttled) {
		wait = max(wait, throttled.RetryAfter)
	}
	wait += rand.N(min(wait/waitSpread, maxWaitSpread)) //nolint:gosec // spreads people, not security
	stored, err := w.Planner.store(ctx, work, work.AgreedAt, now.Add(wait))
	if errors.Is(err, repository.ErrConflict) {
		return nil // another worker took over
	}
	if err != nil {
		return err
	}
	metrics().calendarWaitingSeconds.Record(ctx, max(0, now.Sub(work.AgreedAt).Seconds()))
	// Without its timer the message has to come again.
	if err = w.Planner.handOn(ctx, stored); err != nil {
		return err
	}
	util.Log(ctx).WithError(why).Info("calendar work waits", "id", work.GoalID, "wait", wait.String())
	return nil
}

func (w *bookingWorker) sync(ctx context.Context, goalID string) error {
	for {
		booking, syncErr := w.Calendar.Sync(ctx, goalID)
		if syncErr != nil || booking == nil {
			return syncErr
		}
		if err := w.tell(ctx, booking); err != nil {
			return err
		}
		util.Log(ctx).Info("calendar followed a goal", "goal_id", goalID, "reason", booking.Reason)
		if err := w.Calendar.Settle(ctx, booking); err != nil {
			return err
		}
	}
}

// tell writes the outcome of b to the person, if there is anything to say and they
// have a conversation. It may run again: the message id stays the same.
func (w *bookingWorker) tell(ctx context.Context, b *business.Booking) error {
	userID := b.UserID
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
		problem = "That time is already taken in your calendar"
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
