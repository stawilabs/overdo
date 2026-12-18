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
	Queue       Publisher
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

const (
	stalledAfter   = 3 * 24 * time.Hour
	reviewInterval = 7 * 24 * time.Hour
	// maxJitterSeconds spreads the check-ins that have no agreed time.
	maxJitterSeconds = 240

	// Slots of the kinds a goal has one check-in of.
	slotStalled = "stalled"
	slotReview  = "review"
	slotResume  = "resume"

	planTries = 5
)

// Planner keeps each goal's check-ins in step with what happens to the goal. It
// works from the stored state rather than from the event that set it off, so it
// can be told of an event late, twice, or not at all and then asked to PlanGoal.
type Planner struct{ PlannerDeps }

var _ repository.ActivityObserver = (*Planner)(nil)

// NewPlanner creates a planner.
func NewPlanner(deps PlannerDeps) *Planner {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &Planner{deps}
}

// OnAppended implements repository.ActivityObserver.
func (p *Planner) OnAppended(ctx context.Context, event *models.Event) {
	var err error
	switch event.Type {
	case models.EventGoalCompleted, models.EventGoalAbandoned:
		err = p.Checkins.Cancel(ctx, event.UserID, event.GoalID)
	case models.EventSessionCompleted:
		err = errors.Join(
			p.Checkins.Cancel(ctx, event.UserID, event.GoalID, models.CheckinBlockFollowup),
			p.PlanGoal(ctx, event.GoalID))
	case models.EventGoalCreated, models.EventGoalResumed, models.EventTaskAccepted, models.EventReviewCompleted:
		err = p.PlanGoal(ctx, event.GoalID)
	}
	if err != nil {
		util.Log(ctx).WithError(err).Error("could not plan check-ins; maintenance will",
			"goal_id", event.GoalID, "event_type", event.Type)
	}
}

// PlanGoal schedules the check-ins an active goal should have and does not. It
// moves a live one only for an agreed time that is earlier.
func (p *Planner) PlanGoal(ctx context.Context, goalID string) error {
	return untilSettled(func() error { return p.planGoal(ctx, goalID) })
}

// PlanResume schedules the end of a goal's pause at the time the person gave,
// moving an earlier plan either way. A zero time means the pause has no end. It
// does nothing for a goal that is not paused any more.
func (p *Planner) PlanResume(ctx context.Context, userID, goalID string, at time.Time) error {
	return untilSettled(func() error {
		goal, rows, err := p.load(ctx, goalID)
		if err != nil || goal == nil || goal.UserID != userID || goal.Status != models.GoalStatusPaused {
			return err
		}
		if at.IsZero() {
			return p.Checkins.Cancel(ctx, userID, goalID, models.CheckinResumeGoal)
		}
		planned := find(rows, models.CheckinResumeGoal, slotResume)
		if live(planned) && planned.DueAt.Equal(wholeSecond(at)) {
			return nil
		}
		return p.schedule(ctx, goal, planned, models.CheckinResumeGoal, slotResume, at)
	})
}

// untilSettled repeats plan while others change the same check-ins.
func untilSettled(plan func() error) error {
	var err error
	for range planTries {
		if err = plan(); !errors.Is(err, repository.ErrConflict) {
			return err
		}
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
	return goal, rows, err
}

func (p *Planner) planGoal(ctx context.Context, goalID string) error {
	goal, rows, err := p.load(ctx, goalID)
	if err != nil || goal == nil || goal.Status != models.GoalStatusActive {
		return err
	}
	events, err := p.Events.ListAllByGoal(ctx, goalID)
	if err != nil {
		return err
	}
	now := p.Now()
	var errs []error

	if resume := find(rows, models.CheckinResumeGoal, slotResume); live(resume) {
		errs = append(errs, p.dropResume(ctx, resume))
	}

	if stalled := find(rows, models.CheckinStalled, slotStalled); !live(stalled) {
		errs = append(errs, p.schedule(ctx, goal, stalled, models.CheckinStalled, slotStalled,
			now.Add(stalledAfter+jitter(goal.UserID))))
	}

	if review := find(rows, models.CheckinReviewDue, slotReview); !live(review) {
		due, ok, dueErr := p.nextReview(ctx, goal, events, review, now)
		errs = append(errs, dueErr)
		if ok {
			errs = append(errs, p.schedule(ctx, goal, review, models.CheckinReviewDue, slotReview,
				due.Add(jitter(goal.UserID))))
		}
	}

	if task, start, end := agreedBlock(events); now.Before(end) {
		block := find(rows, models.CheckinBlockStart, task)
		if block == nil || (live(block) && wholeSecond(start).Before(block.DueAt)) {
			errs = append(errs, p.schedule(ctx, goal, block, models.CheckinBlockStart, task, start))
		}
	}
	return errors.Join(errs...)
}

// dropResume cancels the end of a pause that is over. The goal is read again
// after resume was: if it is active now, the pause that version belongs to has
// ended. One planned meanwhile for a new pause has another version and stays.
func (p *Planner) dropResume(ctx context.Context, resume *models.Checkin) error {
	goal, err := p.Goals.GetByID(ctx, resume.GoalID)
	if err != nil || goal.Status != models.GoalStatusActive {
		return err
	}
	return p.Checkins.CancelVersion(ctx, resume.GetID(), resume.Version)
}

// schedule gives c, or a new check-in when it is nil, the due time and hands it
// on. A hand-over that fails is left to maintenance: the row says it is pending.
func (p *Planner) schedule(
	ctx context.Context,
	goal *models.Goal,
	c *models.Checkin,
	kind, slot string,
	due time.Time,
) error {
	if c == nil {
		c = &models.Checkin{UserID: goal.UserID, GoalID: goal.GetID(), Kind: kind, SlotKey: slot}
		c.CopyPartitionInfo(&goal.BaseModel)
	}
	c.DueAt = wholeSecond(due)
	stored, err := p.Checkins.Schedule(ctx, c)
	if err != nil {
		return fmt.Errorf("%s: %w", kind, err)
	}
	err = p.Queue.Publish(ctx, CheckinQueue,
		CheckinTimer{CheckinID: stored.GetID(), Version: stored.Version, DueAt: stored.DueAt})
	if err != nil {
		util.Log(ctx).WithError(err).Warn("could not hand on a check-in; maintenance will",
			"checkin_id", stored.GetID(), "kind", kind)
	}
	return nil
}

// nextReview returns when the goal is next due for a review, counting from the
// last one or the last time one was asked for. It reports false when the
// person's cadence does not call for one yet.
func (p *Planner) nextReview(
	ctx context.Context,
	goal *models.Goal,
	events []*models.Event,
	last *models.Checkin,
	now time.Time,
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
	sessions := 0
	for _, e := range events {
		switch {
		case e.CreatedAt.Before(since):
		case e.Type == models.EventReviewCompleted:
			since, sessions = e.CreatedAt, 0
		case e.Type == models.EventSessionCompleted:
			sessions++
		}
	}

	switch prefs.ReviewFrequency {
	case models.ReviewFrequencyWeekly:
		due := since.Add(reviewInterval)
		if due.Before(now) {
			due = now
		}
		return due, true, nil
	case models.ReviewFrequencyAfterNSessions:
		return now, sessions >= prefs.ReviewSessionCount, nil
	case models.ReviewFrequencyManual:
	}
	return time.Time{}, false, nil
}

// agreedBlock returns the goal's accepted step and the block agreed for it.
// Without one the end is the zero time.
func agreedBlock(events []*models.Event) (string, time.Time, time.Time) {
	task := business.CurrentTask(events)
	if !task.Accepted {
		return "", time.Time{}, time.Time{}
	}
	for _, e := range slices.Backward(events) {
		var accepted models.TaskAcceptedPayload
		if e.Type != models.EventTaskAccepted || json.Unmarshal(e.Payload, &accepted) != nil {
			continue
		}
		if accepted.TaskEventID != task.Proposal.GetID() || accepted.ScheduledAt == nil {
			break
		}
		start := *accepted.ScheduledAt
		return accepted.TaskEventID, start, start.Add(time.Duration(accepted.DurationMinutes) * time.Minute)
	}
	return "", time.Time{}, time.Time{}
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
func jitter(userID string) time.Duration {
	h := fnv.New32a()
	_, _ = h.Write([]byte(userID))
	return time.Duration(h.Sum32()%maxJitterSeconds) * time.Second
}
