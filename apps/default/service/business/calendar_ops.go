package business

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

// CalendarQueue is the reference of the queue of work on people's calendars.
const CalendarQueue = "overdo.calendar.ops"

// QueuePublisher puts a message on one of Overdo's queues.
type QueuePublisher interface {
	Publish(ctx context.Context, reference string, payload any, headers ...map[string]string) error
}

// CalendarOp is the message on CalendarQueue: the calendar has to follow what
// happened to a goal. The rest is what was agreed when it was sent, if anything.
// What is done goes by what is agreed when it arrives.
type CalendarOp struct {
	UserID      string     `json:"user_id"`
	GoalID      string     `json:"goal_id,omitempty"`
	TaskEventID string     `json:"task_event_id,omitempty"`
	Start       *time.Time `json:"start,omitempty"`
	Minutes     int        `json:"minutes,omitempty"`

	// LinkID is set instead of a goal when a calendar is being connected with that
	// link: the person has to be told once it is.
	LinkID string `json:"link_id,omitempty"`
}

const (
	// maxDailyEvents is how many events Overdo puts in a person's calendar a day.
	maxDailyEvents = 4
	// bookingLease is how long an entry that is being booked is left alone after it
	// changed. The calls between two changes take less.
	bookingLease = 2 * time.Minute

	syncTries = 5
)

// ErrBookingBusy means that the event which has to go is just being created.
var ErrBookingBusy = errors.New("the calendar event is still being created")

// ErrNoFreeSlot means the calendar has no room in the days that were looked at.
var ErrNoFreeSlot = errors.New("no free time in the coming days")

// Enqueue has the calendar follow op. It reports false, and does nothing, when the
// person has no calendar connected.
func (s *CalendarService) Enqueue(ctx context.Context, op CalendarOp) (bool, error) {
	if _, err := s.connection(ctx, op.UserID); err != nil {
		if errors.Is(err, ErrCalendarNotConnected) {
			return false, nil
		}
		return false, err
	}
	return true, s.Requeue(ctx, op)
}

// NotBooked implements WorkScheduler.
func (s *CalendarService) NotBooked(ctx context.Context, goalID, acceptedID string) (bool, error) {
	entries, err := s.Entries.ListByGoal(ctx, goalID)
	return slices.ContainsFunc(entries, func(e *models.CalendarEntry) bool {
		return e.Status == models.CalendarStatusFailed && e.AcceptedEventID == acceptedID
	}), err
}

// Requeue is Enqueue without looking for a connection. While a message for the same
// goal or link is waiting, there is no need for another.
func (s *CalendarService) Requeue(ctx context.Context, op CalendarOp) error {
	return s.queue(ctx, op, op.Work())
}

func (s *CalendarService) queue(ctx context.Context, op CalendarOp, work *models.Checkin) error {
	queued, err := s.Work.Queue(ctx, work, s.Now(), s.NoTimers)
	if err != nil || queued == nil {
		return err
	}
	if err = s.Queue.Publish(ctx, CalendarQueue, op); err != nil {
		return fmt.Errorf("queue calendar work: %w", err)
	}
	if err = s.Work.Queued(ctx, queued); err != nil {
		// It was sent. The next request sends another, which does no harm.
		util.Log(ctx).WithError(err).Warn("could not note that calendar work is queued", "id", queued.GoalID)
	}
	return nil
}

// wake has what waits for the person's calendar looked at now. What cannot be queued
// still has its timer.
func (s *CalendarService) wake(ctx context.Context, userID string) {
	waiting, err := s.Work.Wake(ctx, userID, s.Now())
	for _, work := range waiting {
		err = errors.Join(err, s.Resume(ctx, work))
	}
	if err != nil {
		util.Log(ctx).WithError(err).Warn("calendar work waits on, though a calendar was connected")
	}
}

// Finish notes that begun work is done. If there is more for it by now, that is
// queued.
func (s *CalendarService) Finish(ctx context.Context, begun *models.Checkin) error {
	more, err := s.Work.End(ctx, begun, s.Now())
	if err != nil || !more {
		return err
	}
	return s.Resume(ctx, begun)
}

// QueueAgain queues work that was left behind.
func (s *CalendarService) QueueAgain(ctx context.Context, work *models.Checkin) error {
	return s.queue(ctx, opOf(work), work)
}

// Resume queues the work that waited for its time.
func (s *CalendarService) Resume(ctx context.Context, work *models.Checkin) error {
	// It stays scheduled until it is begun, so that maintenance sees it if this is lost.
	if err := s.Queue.Publish(ctx, CalendarQueue, opOf(work)); err != nil {
		return fmt.Errorf("queue calendar work again: %w", err)
	}
	return nil
}

// opOf is the message for work.
func opOf(work *models.Checkin) CalendarOp {
	if work.SlotKey == models.CalendarSlotLink {
		return CalendarOp{UserID: work.UserID, LinkID: work.GoalID}
	}
	return CalendarOp{UserID: work.UserID, GoalID: work.GoalID}
}

// Work is the row that says where the work of op is.
func (op CalendarOp) Work() *models.Checkin {
	work := &models.Checkin{
		UserID: op.UserID, GoalID: op.GoalID, Kind: models.CheckinCalendar, SlotKey: models.CalendarSlotGoal,
	}
	if op.LinkID != "" {
		work.GoalID, work.SlotKey = op.LinkID, models.CalendarSlotLink
	}
	return work
}

// Follow returns events with the calendar following them: when a step or a goal
// ends, the event that is to come for it is removed. What cannot be queued is left
// to maintenance. With NoTimers there is none: then nothing is stored, and the error
// is ErrTryAgain.
func (s *CalendarService) Follow(events repository.EventRepository) repository.EventRepository {
	return &followedEvents{EventRepository: events, calendar: s}
}

type followedEvents struct {
	repository.EventRepository
	calendar *CalendarService
}

// Append implements repository.EventRepository.
func (r *followedEvents) Append(ctx context.Context, event *models.Event) error {
	ends := slices.Contains(repository.BlockEndingEvents, event.Type)
	// A session comes before the event that its step is done, and must not be stored
	// twice.
	if r.calendar.NoTimers && (ends || event.Type == models.EventSessionCompleted) {
		if err := r.calendar.queueRemoval(ctx, event.UserID, event.GoalID); err != nil {
			return fmt.Errorf("%w: %w", ErrTryAgain, err)
		}
	}
	if err := r.EventRepository.Append(ctx, event); err != nil || !ends {
		return err
	}
	// Once more, as a worker that was quick has not seen the event.
	if err := r.calendar.queueRemoval(ctx, event.UserID, event.GoalID); err != nil {
		util.Log(ctx).WithError(err).Error("could not queue calendar work; maintenance will", "goal_id", event.GoalID)
	}
	return nil
}

func (s *CalendarService) queueRemoval(ctx context.Context, userID, goalID string) error {
	entries, err := s.Entries.ListByGoal(ctx, goalID)
	if err != nil {
		return err
	}
	now := s.Now()
	if !slices.ContainsFunc(entries, func(e *models.CalendarEntry) bool { return e.Live() && e.StartsAt.After(now) }) {
		return nil
	}
	return s.Requeue(ctx, CalendarOp{UserID: userID, GoalID: goalID})
}

// agreedStep is the step a goal is at, when a time was agreed for it.
type agreedStep struct {
	acceptedID  string
	acceptedAt  time.Time
	taskID      string
	description string
	start       time.Time
	minutes     int
}

func (a *agreedStep) end() time.Time { return a.start.Add(time.Duration(a.minutes) * time.Minute) }

// agreedIn returns the step that events, from its proposal on, agree on a time
// for, or nil.
func agreedIn(events []*models.Event) *agreedStep {
	task := CurrentTask(events)
	if !task.Accepted {
		return nil
	}
	event, accepted := lastAccepted(events, task.Proposal)
	if event == nil || accepted.ScheduledAt == nil {
		return nil
	}
	return &agreedStep{
		acceptedID: event.GetID(), acceptedAt: event.CreatedAt,
		taskID: task.Proposal.GetID(), description: decodeProposal(task.Proposal).Description,
		start: *accepted.ScheduledAt, minutes: accepted.DurationMinutes,
	}
}

// lastAccepted returns the latest acceptance of proposal, or nil.
func lastAccepted(events []*models.Event, proposal *models.Event) (*models.Event, models.TaskAcceptedPayload) {
	for _, e := range slices.Backward(events) {
		var accepted models.TaskAcceptedPayload
		if e.Type == models.EventTaskAccepted && answers(e, proposal) && json.Unmarshal(e.Payload, &accepted) == nil {
			return e, accepted
		}
	}
	return nil, models.TaskAcceptedPayload{}
}

// Booking is what became of an agreed time, for the person to be told.
type Booking struct {
	UserID, GoalID, TaskEventID, Step string
	Minutes                           int
	Start                             time.Time
	// Reason is empty when the event is in the calendar, else one of the Reason
	// values.
	Reason string
	// NextSlot is a time that is free instead, if there is one.
	NextSlot *time.Time
	// AcceptedAt is when the person agreed to the time.
	AcceptedAt time.Time
	// MessageID is the id of the message that tells them.
	MessageID string

	entry *models.CalendarEntry
}

// Sync brings the calendar in line with the goal: it removes the events to come of
// steps that are not agreed any more, and books the agreed time of the current one,
// at exactly that time or not at all. It can be called again at any point, and by
// several at once, to the same effect. A Booking is returned until it is settled;
// after that there may be another.
func (s *CalendarService) Sync(ctx context.Context, goalID string) (*Booking, error) {
	for range syncTries {
		booking, again, err := s.sync(ctx, goalID)
		if err != nil && !errors.Is(err, repository.ErrConflict) {
			return nil, err
		}
		if err == nil && !again {
			return booking, nil
		}
	}
	return nil, fmt.Errorf("calendar of a goal: %w", repository.ErrConflict)
}

// Settle notes that the person was told of the booking.
func (s *CalendarService) Settle(ctx context.Context, b *Booking) error {
	b.entry.SettledAt = timePtr(s.Now())
	err := s.Entries.Save(ctx, b.entry)
	if errors.Is(err, repository.ErrConflict) {
		return nil // settled by someone else, or about another time by now
	}
	return err
}

// sync makes one pass, and reports whether another has to follow. It reads the
// entries before the goal and its events: whoever ends a step stores that first and
// then looks for an entry, so one of the two sees the other.
func (s *CalendarService) sync(ctx context.Context, goalID string) (*Booking, bool, error) {
	entries, err := s.Entries.ListByGoal(ctx, goalID)
	if err != nil {
		return nil, false, err
	}
	goal, err := s.Goals.GetByID(ctx, goalID)
	if repository.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get goal: %w", err)
	}
	events, err := s.Events.ListFromTasks(ctx, goalID)
	if err != nil {
		return nil, false, err
	}
	agreed := agreedIn(events)
	if goal.Status == models.GoalStatusCompleted || goal.Status == models.GoalStatusAbandoned {
		agreed = nil
	}

	now := s.Now()
	var entry *models.CalendarEntry
	for _, e := range entries {
		if agreed != nil && e.TaskEventID == agreed.taskID {
			entry = e
			if e.AcceptedEventID == agreed.acceptedID {
				continue
			}
		}
		if e.Live() && e.StartsAt.After(now) {
			if err = s.remove(ctx, e); err != nil {
				return nil, false, err
			}
		}
		if untold(e) { // comes first, as a new booking may take over the entry
			return newNotice(ctx, e), false, nil
		}
	}
	if agreed == nil {
		return nil, false, nil
	}
	if entry == nil || entry.AcceptedEventID != agreed.acceptedID {
		// A time that has passed goes on too, as they were told that it would be booked.
		if goal.Status != models.GoalStatusActive {
			return nil, false, nil
		}
		reserved, reserveErr := s.reserve(ctx, goal, agreed, entry)
		return nil, reserved, reserveErr
	}
	if entry.SettledAt != nil {
		return nil, false, nil
	}
	if entry.Status == models.CalendarStatusBooking {
		if err = s.book(ctx, goal, agreed, entry); err != nil {
			return nil, false, err
		}
	}
	return newBooking(ctx, agreed, entry), false, s.record(ctx, agreed, entry)
}

// reserve stores that agreed is being booked, over what entry says of an earlier
// acceptance. It reports false when no calendar is connected.
func (s *CalendarService) reserve(
	ctx context.Context,
	goal *models.Goal,
	agreed *agreedStep,
	entry *models.CalendarEntry,
) (bool, error) {
	conn, err := s.connection(ctx, goal.UserID)
	if errors.Is(err, ErrCalendarNotConnected) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !agreed.start.After(s.Now()) && conn.since.After(agreed.start) {
		return false, nil // there was no calendar to put it in
	}
	if entry == nil {
		entry = &models.CalendarEntry{UserID: goal.UserID, GoalID: goal.GetID(), TaskEventID: agreed.taskID}
		entry.CopyPartitionInfo(&goal.BaseModel)
	}
	entry.Status, entry.AcceptedEventID = models.CalendarStatusBooking, agreed.acceptedID
	entry.Provider, entry.CalendarID, entry.ExternalEventID = conn.name, conn.calendarID, ""
	entry.StartsAt, entry.EndsAt = agreed.start, agreed.end()
	entry.Reason, entry.NextSlot, entry.SettledAt = "", nil, nil
	return true, s.Entries.Save(ctx, entry)
}

// book creates the event of entry, or finds the one an earlier try created, and
// stores how that went.
func (s *CalendarService) book(
	ctx context.Context,
	goal *models.Goal,
	agreed *agreedStep,
	entry *models.CalendarEntry,
) error {
	externalID, reason, next, err := s.place(ctx, goal, agreed, entry)
	switch {
	case errors.Is(err, calendar.ErrRevoked):
		reason = models.ReasonDisconnected
	case errors.Is(err, ErrCalendarNotConnected):
		reason = models.ReasonNotConnected
	case errors.Is(err, calendar.ErrEventRemoved):
		reason = models.ReasonRemoved
	case errors.Is(err, calendar.ErrUnusable):
		util.Log(ctx).WithError(err).Warn("a calendar refused a booking for good", "goal_id", entry.GoalID)
		reason = models.ReasonUnusable
	case err != nil:
		countFailedOp(ctx, entry.Provider, err)
		return err
	}
	entry.Status, entry.ExternalEventID = models.CalendarStatusScheduled, externalID
	if reason != "" {
		entry.Status, entry.Reason, entry.NextSlot = models.CalendarStatusFailed, reason, next
	}
	err = s.Entries.Save(ctx, entry)
	if errors.Is(err, repository.ErrConflict) && externalID != "" {
		if discardErr := s.discard(ctx, entry); discardErr != nil {
			util.Log(ctx).WithError(discardErr).Error("an event that nobody wants stays in a calendar",
				"goal_id", entry.GoalID, "provider", string(entry.Provider), "event_id", externalID)
			return discardErr
		}
	}
	if err == nil {
		countCalendarOp(ctx, entry.Provider, cmp.Or(reason, opBooked))
	}
	return err
}

// discard is leave, again for a while when that fails: nobody else knows the event.
func (s *CalendarService) discard(ctx context.Context, entry *models.CalendarEntry) error {
	for try := 1; ; try++ {
		err := s.leave(ctx, entry)
		if err == nil || try == syncTries || calendar.Pause(ctx, releasePause) != nil {
			return err
		}
	}
}

// leave has the event that was created for entry removed by the next pass, with an
// entry of its own, unless the stored entry has that event or is to find it.
func (s *CalendarService) leave(ctx context.Context, entry *models.CalendarEntry) error {
	entries, err := s.Entries.ListByGoal(ctx, entry.GoalID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(entries, func(e *models.CalendarEntry) bool {
		return e.Live() && e.AcceptedEventID == entry.AcceptedEventID &&
			(e.ExternalEventID == "" || e.ExternalEventID == entry.ExternalEventID)
	}) {
		return nil
	}
	left := &models.CalendarEntry{
		UserID: entry.UserID, GoalID: entry.GoalID,
		// There is one entry for each step, and the step's is taken.
		TaskEventID: entry.AcceptedEventID, AcceptedEventID: entry.AcceptedEventID,
		Provider: entry.Provider, CalendarID: entry.CalendarID, ExternalEventID: entry.ExternalEventID,
		StartsAt: entry.StartsAt, EndsAt: entry.EndsAt, Status: models.CalendarStatusScheduled,
	}
	left.CopyPartitionInfo(&entry.BaseModel)
	return s.Entries.Save(ctx, left)
}

// place puts the event in the calendar if the time is free, within working hours
// and the day has room, and returns its id. Otherwise it returns the reason, and
// the next time that will do.
func (s *CalendarService) place(
	ctx context.Context,
	goal *models.Goal,
	agreed *agreedStep,
	entry *models.CalendarEntry,
) (string, string, *time.Time, error) {
	prefs, err := s.Preferences.GetByUserID(ctx, entry.UserID)
	if err != nil {
		return "", "", nil, fmt.Errorf("get preferences: %w", err)
	}
	conn, ok := s.connectionOf(entry, prefs)
	if !ok {
		return "", "", nil, ErrCalendarNotConnected
	}
	ctx = conn.gated(ctx)
	event := eventOf(goal, agreed, entry)
	if !entry.StartsAt.After(s.Now()) {
		// An earlier try may have created it. If that cannot be seen now, it is too late too.
		if found, findErr := conn.find(ctx, event); findErr == nil && found != "" {
			return found, "", nil, nil
		}
		return "", models.ReasonTooLate, nil, nil
	}
	free, err := conn.freeTime(ctx, entry)
	if err != nil {
		return "", "", nil, err
	}
	block := calendar.TimeSlot{Start: entry.StartsAt, End: entry.EndsAt}
	reason := ""
	switch { // what needs no call comes first
	case !inWorkingHours(prefs, block):
		reason = models.ReasonOutsideHours
	case free.full(block.Start):
		reason = models.ReasonDayFull
	default:
		isFree, atErr := free.at(ctx, block)
		if atErr != nil {
			return "", "", nil, atErr
		}
		if !isFree {
			reason = models.ReasonSlotTaken
		}
	}
	if reason != "" {
		// An earlier try may have created the event and not got to say so.
		found, findErr := conn.find(ctx, event)
		if findErr != nil || found != "" {
			return found, "", nil, findErr
		}
		slot, hasSlot, nextErr := free.next(ctx, block.End.Sub(block.Start))
		if !hasSlot {
			return "", reason, nil, nextErr
		}
		return "", reason, &slot.Start, nil
	}

	// This also makes sure that nobody has taken over the entry.
	if err = s.Entries.Save(ctx, entry); err != nil {
		return "", "", nil, err
	}
	id, err := conn.create(ctx, event)
	return id, "", nil, err
}

// eventOf is the event for entry. Its key makes it the same one however often it is
// created.
func eventOf(goal *models.Goal, agreed *agreedStep, entry *models.CalendarEntry) *calendar.Event {
	event := &calendar.Event{
		IdempotencyKey: eventKey(entry), Start: entry.StartsAt, End: entry.EndsAt,
		Title: truncateRunes(agreed.description, maxEventTitleRunes), Description: "Overdo: " + goal.Title,
	}
	if event.Title == "" {
		event.Title = truncateRunes("Work on "+goal.Title, maxEventTitleRunes)
	}
	return event
}

func eventKey(entry *models.CalendarEntry) string {
	return fmt.Sprintf("%s:%d", entry.AcceptedEventID, entry.StartsAt.Unix())
}

// remove takes the event of entry, and no other, out of the calendar. When the
// connection turns out to be over, or the event has to stay, the entry says so.
func (s *CalendarService) remove(ctx context.Context, entry *models.CalendarEntry) error {
	if entry.Status == models.CalendarStatusBooking && s.Now().Sub(entry.ModifiedAt) < bookingLease {
		return ErrBookingBusy
	}
	outcome := models.ReasonNotConnected
	if conn, ok := s.connectionOf(entry, nil); ok {
		outcome = opCancelled
		err := conn.remove(conn.gated(ctx), entry)
		switch {
		case errors.Is(err, calendar.ErrUnusable), errors.Is(err, errRevokedBefore):
			util.Log(ctx).WithError(err).Warn("a calendar event cannot be removed", "goal_id", entry.GoalID)
			entry.Reason, entry.SettledAt = models.ReasonNotRemoved, nil
			outcome = entry.Reason
		case errors.Is(err, calendar.ErrRevoked):
			entry.Reason, entry.SettledAt = models.ReasonDisconnected, nil
			outcome = entry.Reason
		case errors.Is(err, ErrCalendarNotConnected):
			util.Log(ctx).Info("a calendar event stays, as the calendar is disconnected", "goal_id", entry.GoalID)
			outcome = models.ReasonNotConnected
		case err != nil:
			countFailedOp(ctx, entry.Provider, err)
			return err
		}
	}
	entry.Status = models.CalendarStatusCancelled
	err := s.Entries.Save(ctx, entry)
	if err == nil {
		countCalendarOp(ctx, entry.Provider, outcome)
	}
	return err
}

// untold reports whether the person has yet to learn something from an entry that
// is not the current one.
func untold(e *models.CalendarEntry) bool {
	return !e.Live() && e.SettledAt == nil &&
		(e.Reason == models.ReasonDisconnected || e.Reason == models.ReasonNotRemoved)
}

func newNotice(ctx context.Context, entry *models.CalendarEntry) *Booking {
	return &Booking{
		UserID:     entry.UserID,
		GoalID:     entry.GoalID,
		Reason:     entry.Reason,
		Start:      entry.StartsAt,
		AcceptedAt: entry.ModifiedAt,
		MessageID:  turnEntityID(WithTurnKey(ctx, "calendar-lost:"+eventKey(entry), entry.ModifiedAt), "message"),
		entry:      entry,
	}
}

// record stores the outcome of a booking in the goal's events, once.
func (s *CalendarService) record(ctx context.Context, agreed *agreedStep, entry *models.CalendarEntry) error {
	ctx = WithTurnKey(ctx, "booking:"+agreed.acceptedID, agreed.acceptedAt)
	eventType, payload := models.EventCalendarCreated, any(&models.CalendarCreatedPayload{
		Provider: string(entry.Provider), ExternalID: entry.ExternalEventID, TaskEventID: entry.TaskEventID,
		StartsAt: entry.StartsAt.Format(time.RFC3339), EndsAt: entry.EndsAt.Format(time.RFC3339),
	})
	if entry.Reason != "" {
		eventType, payload = models.EventCalendarSyncFailed, &models.CalendarSyncFailedPayload{
			TaskEventID: entry.TaskEventID, Reason: entry.Reason, NextSlot: entry.NextSlot,
		}
	}
	_, err := appendGoalEvent(ctx, s.Events, entry.UserID, entry.GoalID, eventType, payload)
	return err
}

func newBooking(ctx context.Context, agreed *agreedStep, entry *models.CalendarEntry) *Booking {
	return &Booking{
		UserID: entry.UserID, GoalID: entry.GoalID, TaskEventID: entry.TaskEventID,
		Step: agreed.description, Minutes: agreed.minutes,
		Start: entry.StartsAt, Reason: entry.Reason, NextSlot: entry.NextSlot, AcceptedAt: agreed.acceptedAt,
		MessageID: turnEntityID(WithTurnKey(ctx, "booking:"+agreed.acceptedID, agreed.acceptedAt), "message"),
		entry:     entry,
	}
}

// SyncMissed queues the goals whose calendar may have missed what happened between
// after and before, up to limit, and returns how many there were.
func (s *CalendarService) SyncMissed(ctx context.Context, after, before time.Time, limit int) (int64, error) {
	goals, err := s.Entries.ListUnsynced(ctx, after, before, limit)
	if err != nil {
		return 0, err
	}
	for i, g := range goals {
		op := CalendarOp{UserID: g.UserID, GoalID: g.GoalID}
		work := op.Work()
		work.TenantID, work.PartitionID = g.TenantID, g.PartitionID
		if err = s.queue(ctx, op, work); err != nil {
			return int64(i), err
		}
	}
	return int64(len(goals)), nil
}
