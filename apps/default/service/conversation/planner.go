package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"time"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
	"stawi.org/overdo/pkg/calendar"
)

// CheckinQueue is the reference of the queue that hands check-ins to Trustage.
const CheckinQueue = "overdo.checkins.ingest"

// CheckinTimer is the message on CheckinQueue: one version of a check-in, for
// which Trustage has to keep the time.
type CheckinTimer struct {
	CheckinID string    `json:"checkin_id"`
	Version   uint      `json:"version"`
	DueAt     time.Time `json:"due_at"`
}

// Publisher puts a message on a queue. Frame's queue manager is one.
type Publisher interface {
	Publish(ctx context.Context, reference string, payload any, headers ...map[string]string) error
}

// PlannerDeps is what the planner works with.
type PlannerDeps struct {
	Goals       repository.GoalRepository
	Events      repository.EventRepository
	Preferences repository.UserPreferencesRepository
	Checkins    repository.CheckinRepository
	Pending     repository.PendingPlanRepository
	Queue       Publisher
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

const (
	stalledAfter   = 3 * 24 * time.Hour
	reviewInterval = 7 * 24 * time.Hour
	// overdueReviewWait is how far off a review is that was due already.
	overdueReviewWait = 24 * time.Hour
	// justWorked is how long the session that made a review due counts as new.
	justWorked = time.Hour
	// followUpStillPlanned is how late a forgotten follow-up is still planned.
	followUpStillPlanned = 24 * time.Hour
	// maxJitterSeconds spreads the check-ins that have no agreed time.
	maxJitterSeconds = 240

	// Slots of the kinds a goal has one check-in of.
	slotStalled = "stalled"
	slotReview  = "review"
	slotResume  = "resume"

	planTries = 5
	// planPersonFor is how long planning for all goals of a person may take.
	planPersonFor = 3 * time.Second
	// clockGrace is how far our clock may be behind that of a timer.
	clockGrace = time.Minute
)

var errUnsettled = errors.New("the goal kept changing while its check-ins were planned")

// Planner keeps each goal's check-ins in step with what happens to the goal. It
// works from the stored state rather than from the event that set it off, so it
// can be told of an event late, twice, or not at all and then asked to PlanGoal.
type Planner struct{ PlannerDeps }

var (
	_ repository.ActivityObserver = (*Planner)(nil)
	_ repository.TimezoneObserver = (*Planner)(nil)
)

// NewPlanner creates a planner.
func NewPlanner(deps PlannerDeps) *Planner {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &Planner{deps}
}

// Observes implements repository.ActivityObserver.
func (p *Planner) Observes(eventType string) bool {
	switch eventType {
	case models.EventGoalCreated, models.EventGoalResumed, models.EventGoalCompleted, models.EventGoalAbandoned,
		models.EventTaskProposed, models.EventTaskAccepted, models.EventTaskRejected, models.EventTaskSkipped,
		models.EventTaskCompleted, models.EventSessionCompleted, models.EventReviewCompleted:
		return true
	}
	return false
}

// OnAppended implements repository.ActivityObserver.
func (p *Planner) OnAppended(ctx context.Context, event *models.Event) {
	if err := p.PlanGoal(ctx, event.GoalID); err != nil {
		util.Log(ctx).WithError(err).Error("could not plan check-ins; maintenance will",
			"goal_id", event.GoalID, "event_type", event.Type)
	}
}

// OnTimezone implements repository.TimezoneObserver: timers that ended because
// nobody knew when the person may be written to start again.
func (p *Planner) OnTimezone(ctx context.Context, userID string) error {
	return p.PlanPerson(ctx, userID)
}

// PlanPerson does what PlanGoal does for each active goal of the person, for a
// few seconds at most. Goals it does not get to are left to maintenance; it fails
// when one could not be planned.
func (p *Planner) PlanPerson(ctx context.Context, userID string) error {
	failed, err := p.planPerson(ctx, userID)
	return errors.Join(append(failed, err)...)
}

// planPerson is PlanPerson, but returns apart from its own error what went wrong
// with single goals. Every goal that is not planned is marked for maintenance.
func (p *Planner) planPerson(ctx context.Context, userID string) ([]error, error) {
	goals, err := p.Goals.ListByUser(ctx, userID, string(models.GoalStatusActive))
	if err != nil {
		return nil, err
	}
	bounded, cancel := context.WithTimeout(ctx, planPersonFor)
	defer cancel()
	var failed []error
	var left []*models.Goal
	for _, g := range goals {
		if bounded.Err() == nil {
			if err = p.PlanGoal(bounded, g.GetID()); err == nil {
				continue
			}
		}
		left = append(left, g)
		if bounded.Err() == nil {
			failed = append(failed, err)
		}
	}
	if len(left) == 0 {
		return nil, nil
	}
	util.Log(ctx).Warn("check-ins of some goals were not planned; maintenance will", "goals", len(left))
	return failed, p.Pending.Mark(ctx, left)
}

// PlanGoal brings the goal's check-ins in line with its stored state: it
// cancels the live ones that state has no place for, and schedules those an
// active goal should have and does not. It moves a live one only for an agreed
// time that is earlier. The goal is then no longer marked as pending, unless
// something has happened to it since this call began.
func (p *Planner) PlanGoal(ctx context.Context, goalID string) error {
	pending, err := p.Pending.Latest(ctx, goalID)
	if err != nil {
		return err
	}
	if err = untilSettled(func() (bool, error) { return p.planGoal(ctx, goalID) }); err != nil || pending == "" {
		return err
	}
	return p.Pending.Clear(ctx, goalID, pending)
}

// PlanResume schedules the end of a goal's pause at the time the person gave,
// moving an earlier plan either way. A zero time means the pause has no end. It
// plans nothing for a goal that is not paused any more.
//
// The version changes even when the time does not, so that whoever is about to
// cancel the end of an earlier pause leaves this one alone.
func (p *Planner) PlanResume(ctx context.Context, userID, goalID string, at time.Time) error {
	placed := false
	return untilSettled(func() (bool, error) {
		goal, rows, err := p.load(ctx, goalID)
		if err != nil || goal == nil || goal.UserID != userID {
			return false, err
		}
		planned := find(rows, models.CheckinResumeGoal, slotResume)
		switch {
		case goal.Status != models.GoalStatusPaused:
			return false, p.dropResume(ctx, planned)
		case at.IsZero():
			return false, p.cancel(ctx, planned)
		case placed && live(planned) && planned.AgreedAt.Equal(wholeSecond(at)):
			return false, nil
		}
		err = p.schedule(ctx, goal, planned, models.CheckinResumeGoal, slotResume, at)
		placed = err == nil
		return true, err
	})
}

// untilSettled repeats plan, which reports whether it scheduled anything, until
// there is nothing left to schedule. What was planned from a state that changed
// meanwhile is thereby seen and dropped, as is a conflict with someone else who
// changed the same check-ins.
func untilSettled(plan func() (bool, error)) error {
	var err error
	for range planTries {
		var scheduled bool
		scheduled, err = plan()
		if !errors.Is(err, repository.ErrConflict) && (err != nil || !scheduled) {
			return err
		}
	}
	if err == nil {
		err = errUnsettled
	}
	return err
}

// load returns the goal and its check-ins, or a nil goal when it is gone.
func (p *Planner) load(ctx context.Context, goalID string) (*models.Goal, []*models.Checkin, error) {
	goal, err := p.Goals.GetByID(ctx, goalID)
	if repository.IsNotFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	rows, err := p.Checkins.ListByGoal(ctx, goal.UserID, goalID)
	// Work on the calendar goes on whatever becomes of the goal.
	return goal, slices.DeleteFunc(rows, func(c *models.Checkin) bool { return c.Kind == models.CheckinCalendar }), err
}

// planGoal makes one pass and reports whether it scheduled anything. It reads
// the check-ins before the events, so a step that has one is a step it knows.
func (p *Planner) planGoal(ctx context.Context, goalID string) (bool, error) {
	goal, rows, err := p.load(ctx, goalID)
	if err != nil || goal == nil {
		return false, err
	}
	if goal.Status == models.GoalStatusCompleted || goal.Status == models.GoalStatusAbandoned {
		return false, p.cancel(ctx, rows...)
	}

	var followUps []string
	for _, c := range rows {
		if live(c) && c.Kind == models.CheckinBlockFollowup {
			followUps = append(followUps, c.SlotKey)
		}
	}
	events, err := p.Events.ListFromTasks(ctx, goalID, followUps...)
	if err != nil {
		return false, err
	}
	errs := []error{p.cancel(ctx, obsolete(rows, events)...)}
	if goal.Status != models.GoalStatusActive {
		return false, errors.Join(errs...)
	}
	errs = append(errs, p.dropResume(ctx, find(rows, models.CheckinResumeGoal, slotResume)))

	now, scheduled := p.Now(), false
	plan := func(c *models.Checkin, kind, slot string, due time.Time) {
		scheduled = true
		errs = append(errs, p.schedule(ctx, goal, c, kind, slot, due))
	}
	if stalled := find(rows, models.CheckinStalled, slotStalled); !live(stalled) {
		plan(stalled, models.CheckinStalled, slotStalled, now.Add(stalledAfter+jitter(goal.UserID)))
	}
	if review := find(rows, models.CheckinReviewDue, slotReview); !live(review) {
		due, ok, dueErr := p.nextReview(ctx, goal, review, now)
		errs = append(errs, dueErr)
		if ok {
			plan(review, models.CheckinReviewDue, slotReview, due.Add(jitter(goal.UserID)))
		}
	}
	if c, kind, task, due := nextOfBlock(rows, events, now); kind != "" {
		plan(c, kind, task, due)
	}
	return scheduled, errors.Join(errs...)
}

// reminds reports whether the person will be told when the block of task starts.
func (p *Planner) reminds(ctx context.Context, userID, goalID, task string) bool {
	rows, err := p.Checkins.ListByGoal(ctx, userID, goalID)
	if err != nil {
		util.Log(ctx).WithError(err).Warn("could not see whether a reminder is planned", "goal_id", goalID)
	}
	return live(find(rows, models.CheckinBlockStart, task))
}

// nextOfBlock returns what the agreed block still needs planned: its start until
// it ends, and once that was announced or missed the question how it went. A
// block that ended before its start could be planned was missed too. An empty
// kind means nothing.
func nextOfBlock(rows []*models.Checkin, events []*models.Event, now time.Time) (
	*models.Checkin, string, string, time.Time,
) {
	task, start, end := agreedBlock(events)
	block := find(rows, models.CheckinBlockStart, task)
	followUp := find(rows, models.CheckinBlockFollowup, task)
	asking := end.Add(followUpAfter)
	// What was said of an earlier time does not count for a later one.
	moved := func(c *models.Checkin) bool { return !live(c) && c.AgreedAt.Before(wholeSecond(start)) }
	switch {
	case task == "":
	case now.Before(end) && (block == nil || moved(block) ||
		(live(block) && wholeSecond(start).Before(block.AgreedAt))):
		return block, models.CheckinBlockStart, task, start
	case (began(block) || (block == nil && !now.Before(end))) && now.Before(asking.Add(followUpStillPlanned)) &&
		(followUp == nil || moved(followUp)) && worthAsking(events, task):
		return followUp, models.CheckinBlockFollowup, task, asking
	}
	return nil, "", "", time.Time{}
}

// began reports whether c is the start of a block that has passed.
func began(c *models.Checkin) bool {
	return c != nil && (c.Status == models.CheckinSent || c.Status == models.CheckinMissed)
}

// obsolete returns the check-ins about a step or a block that is behind the
// person: the start of a block whose step is not the accepted one, and the
// question how a block went that needs no asking.
func obsolete(rows []*models.Checkin, events []*models.Event) []*models.Checkin {
	var accepted string
	if task := business.CurrentTask(events); task.Accepted {
		accepted = task.Proposal.GetID()
	}
	var out []*models.Checkin
	for _, c := range rows {
		if (c.Kind == models.CheckinBlockStart && c.SlotKey != accepted) ||
			(c.Kind == models.CheckinBlockFollowup && !worthAsking(events, c.SlotKey)) {
			out = append(out, c)
		}
	}
	return out
}

// worthAsking reports whether the latest agreed block is the one of task, with
// no session logged since it began and the step not completed, skipped or
// turned down. A session that names no step is one of the latest agreed block,
// whatever was accepted without a time since.
func worthAsking(events []*models.Event, task string) bool {
	var latest string
	var start, worked time.Time
	for _, e := range events {
		var about models.TaskAcceptedPayload // the fields read here are the same in all of them
		if len(e.Payload) > 0 && json.Unmarshal(e.Payload, &about) != nil {
			continue
		}
		switch e.Type {
		case models.EventTaskAccepted:
			if about.ScheduledAt != nil {
				latest, start = about.TaskEventID, *about.ScheduledAt
			}
		case models.EventSessionCompleted:
			if about.TaskEventID == task || (about.TaskEventID == "" && latest == task) {
				worked = e.CreatedAt
			}
		case models.EventTaskCompleted, models.EventTaskSkipped, models.EventTaskRejected:
			if about.TaskEventID == task {
				return false
			}
		}
	}
	return latest == task && worked.Before(wholeSecond(start))
}

// cancel cancels those of the check-ins that are live, at the version read.
func (p *Planner) cancel(ctx context.Context, rows ...*models.Checkin) error {
	var errs []error
	for _, c := range rows {
		if live(c) {
			errs = append(errs, p.Checkins.CancelVersion(ctx, c.GetID(), c.Version))
		}
	}
	return errors.Join(errs...)
}

// dropResume cancels the end of a pause that the person ended before its time.
// When the time has come it stays, for it is yet to tell them. The goal is read
// again after resume was: if it is not paused now, the pause that version belongs
// to has ended. One planned meanwhile for a new pause has another version and
// stays.
func (p *Planner) dropResume(ctx context.Context, resume *models.Checkin) error {
	if !live(resume) || !p.Now().Before(resume.AgreedAt.Add(-clockGrace)) {
		return nil
	}
	goal, err := p.Goals.GetByID(ctx, resume.GoalID)
	if err != nil || goal.Status == models.GoalStatusPaused {
		return err
	}
	return p.cancel(ctx, resume)
}

// schedule agrees on a time for c, or for a new check-in when it is nil, and hands
// it on. A hand-over that fails is left to maintenance: the row says it is pending.
func (p *Planner) schedule(
	ctx context.Context,
	goal *models.Goal,
	c *models.Checkin,
	kind, slot string,
	at time.Time,
) error {
	if c == nil {
		c = &models.Checkin{UserID: goal.UserID, GoalID: goal.GetID(), Kind: kind, SlotKey: slot}
		c.CopyPartitionInfo(&goal.BaseModel)
	}
	return p.place(ctx, c, at, at)
}

// place gives c a new version for the time at, with a timer for due, and hands it
// on. While c is live and at is the time it was for, it keeps its message id: that
// message may be out already. Otherwise it will be another message.
func (p *Planner) place(ctx context.Context, c *models.Checkin, at, due time.Time) error {
	stored, err := p.store(ctx, c, at, due)
	if err != nil {
		return err
	}
	if err = p.handOn(ctx, stored); err != nil {
		util.Log(ctx).WithError(err).Warn("could not hand on a check-in; maintenance will",
			"checkin_id", stored.GetID(), "kind", c.Kind)
	}
	return nil
}

// store is place without handing on the timer.
func (p *Planner) store(ctx context.Context, c *models.Checkin, at, due time.Time) (*models.Checkin, error) {
	next := *c
	next.AgreedAt, next.DueAt = wholeSecond(at), wholeSecond(due)
	messageID := ""
	if live(c) && next.AgreedAt.Equal(c.AgreedAt) {
		messageID = c.MessageID
	}
	stored, err := p.Checkins.Schedule(ctx, &next, messageID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.Kind, err)
	}
	countCheckin(ctx, c.Kind, resultScheduled)
	return stored, nil
}

// handOn puts c's current version on the queue to Trustage.
func (p *Planner) handOn(ctx context.Context, c *models.Checkin) error {
	return p.Queue.Publish(ctx, CheckinQueue,
		CheckinTimer{CheckinID: c.GetID(), Version: c.Version, DueAt: c.DueAt})
}

// nextReview returns when to plan the goal's next review for. One that has been
// due for a while, or was due and dropped, waits another day.
func (p *Planner) nextReview(
	ctx context.Context,
	goal *models.Goal,
	last *models.Checkin,
	now time.Time,
) (time.Time, bool, error) {
	due, ok, err := p.reviewDue(ctx, goal, last)
	if err != nil || !ok || due.After(now) {
		return due, ok, err
	}
	dropped := last != nil && last.Status == models.CheckinCancelled
	if dropped || now.Sub(due) > justWorked {
		return now.Add(overdueReviewWait), true, nil
	}
	return now, true, nil
}

// reviewDue returns when the goal is or was next due for a review, counting from
// the last one or the last time one was asked for. It reports false when the
// person's cadence does not call for one yet.
func (p *Planner) reviewDue(
	ctx context.Context,
	goal *models.Goal,
	last *models.Checkin,
) (time.Time, bool, error) {
	prefs, err := p.Preferences.GetByUserID(ctx, goal.UserID)
	if repository.IsNotFound(err) {
		prefs, err = &models.UserPreferences{ReviewFrequency: models.ReviewFrequencyWeekly}, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}

	since := goal.CreatedAt
	if last != nil && last.SentAt != nil {
		since = *last.SentAt
	}
	var afterSeq int64
	review, err := p.Events.LatestByGoalAndType(ctx, goal.GetID(), models.EventReviewCompleted)
	switch {
	case repository.IsNotFound(err):
	case err != nil:
		return time.Time{}, false, err
	case !review.CreatedAt.Before(since):
		since, afterSeq = review.CreatedAt, review.Seq
	}

	switch prefs.ReviewFrequency {
	case models.ReviewFrequencyWeekly:
		return since.Add(reviewInterval), true, nil
	case models.ReviewFrequencyAfterNSessions:
		n := max(prefs.ReviewSessionCount, 1)
		sessions, listErr := p.Events.ListSessions(ctx, goal.GetID(), afterSeq, since, n)
		if listErr != nil || len(sessions) < n {
			return time.Time{}, false, listErr
		}
		return sessions[n-1].CreatedAt, true, nil
	case models.ReviewFrequencyManual:
	}
	return time.Time{}, false, nil
}

// latestBlock returns the step that a time was last agreed for, and that block.
func latestBlock(events []*models.Event) (string, time.Time, time.Time) {
	for _, e := range slices.Backward(events) {
		var accepted models.TaskAcceptedPayload
		if e.Type == models.EventTaskAccepted && json.Unmarshal(e.Payload, &accepted) == nil &&
			accepted.ScheduledAt != nil {
			start := *accepted.ScheduledAt
			return accepted.TaskEventID, start, start.Add(time.Duration(accepted.DurationMinutes) * time.Minute)
		}
	}
	return "", time.Time{}, time.Time{}
}

// otherBlocks returns the blocks agreed for the person's other goals.
func (p *Planner) otherBlocks(ctx context.Context, userID, goalID string) ([]calendar.TimeSlot, error) {
	goals, err := p.Checkins.GoalsWithBlocks(ctx, userID, p.Now().Add(-business.MaxTaskMinutes*time.Minute))
	if err != nil {
		return nil, err
	}
	var blocks []calendar.TimeSlot
	for _, other := range goals {
		if other == goalID {
			continue
		}
		events, listErr := p.Events.ListFromTasks(ctx, other)
		if listErr != nil {
			return blocks, listErr
		}
		if task, start, end := agreedBlock(events); task != "" {
			blocks = append(blocks, calendar.TimeSlot{Start: start, End: end})
		}
	}
	return blocks, nil
}

// agreedBlock returns the goal's accepted step and the block agreed for it.
// Without one the end is the zero time.
func agreedBlock(events []*models.Event) (string, time.Time, time.Time) {
	current := business.CurrentTask(events)
	task, start, end := latestBlock(events)
	if !current.Accepted || current.Proposal.GetID() != task {
		return "", time.Time{}, time.Time{}
	}
	return task, start, end
}

func find(rows []*models.Checkin, kind, slot string) *models.Checkin {
	for _, c := range rows {
		if c.Kind == kind && c.SlotKey == slot {
			return c
		}
	}
	return nil
}

// live reports whether c exists and is still to come.
func live(c *models.Checkin) bool { return c != nil && c.Status == models.CheckinScheduled }

// wholeSecond is the precision timers are kept at.
func wholeSecond(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

// jitter is the person's own share of maxJitterSeconds.
func jitter(userID string) time.Duration { return share(userID, maxJitterSeconds) }

// share is a whole number of seconds below limit that is the person's own.
func share(userID string, limit uint32) time.Duration {
	h := fnv.New32a()
	_, _ = h.Write([]byte(userID))
	return time.Duration(h.Sum32()%limit) * time.Second
}
