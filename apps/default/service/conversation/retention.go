package conversation

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pitabwire/frame/v3/workerpool"
	"github.com/pitabwire/util"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// The steps of maintenance, by the name they are reported under.
const (
	StepRepublish = "republish"
	StepRearm     = "rearm"
	StepReplan    = "replan"
	StepRequeue   = "requeue"
	StepCalendar  = "calendar"
	StepDelete    = "delete"
)

const (
	// keepFor is how long messages, finished check-ins and usage counts are kept.
	keepFor = 30 * 24 * time.Hour
	// stuckAfter is how long a check-in may take to reach Trustage, and a goal to
	// have its check-ins planned.
	stuckAfter = 10 * time.Minute
	// missedWithin is how far back events are looked at for the calendar.
	missedWithin = 2 * time.Hour
	// overdueAfter is how late a timer may be before it counts as lost.
	overdueAfter = time.Hour

	maintenanceBatch = 5000
	// maintenancePassBudget bounds a whole pass, reading, deleting and counting
	// included. With the time to queue the next one it is over before the queue
	// would deliver it again, after a minute.
	maintenancePassBudget = 45 * time.Second
	// maintenanceStepBudget is how long a step goes on starting on rows.
	maintenanceStepBudget = 5 * time.Second
	// countBatches is how many batches of what is left are counted at most.
	countBatches = 20
	// maintenanceWorkers is how many rows are worked on at a time.
	maintenanceWorkers = 8
)

// MaintainerDeps is what maintenance works with, beside the planner's own.
type MaintainerDeps struct {
	Planner   *Planner
	Retention repository.RetentionRepository
	Workers   workerpool.Manager
	// Calendar is nil when no calendar can be connected.
	Calendar *business.CalendarService
	// Batch is how many rows each step takes; 0 means 5,000.
	Batch int
	// StepBudget is how long a step may take; 0 means 5 seconds.
	StepBudget time.Duration
	// PassBudget is how long a pass may take in all; 0 means 45 seconds.
	PassBudget time.Duration
}

// Maintainer makes up for what got lost on the way and deletes what is old. What
// it costs depends on how much there is of that, not on how many goals there are.
type Maintainer struct{ MaintainerDeps }

// Report says what a maintenance pass did, by step.
type Report struct {
	// Done counts the rows a step dealt with.
	Done map[string]int64
	// Left counts those it did not get to: at least that many when it is 20
	// batches. A step is missing when there was no time to count.
	Left map[string]int64
	// More says that another pass should follow at once.
	More bool
}

// NewMaintainer creates a maintainer.
func NewMaintainer(deps MaintainerDeps) *Maintainer {
	if deps.Batch == 0 {
		deps.Batch = maintenanceBatch
	}
	if deps.StepBudget == 0 {
		deps.StepBudget = maintenanceStepBudget
	}
	if deps.PassBudget == 0 {
		deps.PassBudget = maintenancePassBudget
	}
	return &Maintainer{deps}
}

// maintenanceStep takes one batch. run returns how many rows it dealt with and
// whether there may be more; left counts those.
type maintenanceStep struct {
	name string
	run  func(ctx context.Context) (int64, bool, error)
	left func(ctx context.Context) (int64, error)
}

// Run makes one pass: one batch of each step, whatever became of the others, as
// far as its time goes. Two passes at once do some of the work twice, to the same
// effect.
func (m *Maintainer) Run(ctx context.Context) (Report, error) {
	pass, cancel := context.WithTimeout(ctx, m.PassBudget)
	defer cancel()
	report := Report{Done: map[string]int64{}, Left: map[string]int64{}}
	var errs []error
	var all int64
	var last string
	for _, s := range m.steps(m.Planner.Now()) {
		if pass.Err() != nil {
			break
		}
		last = s.name
		done, more, err := m.step(pass, s, &report)
		all += done
		report.More = report.More || (err == nil && more && done > 0)
		if err != nil && (pass.Err() == nil || ctx.Err() != nil) {
			errs = append(errs, fmt.Errorf("maintenance: %s: %w", s.name, err))
		}
	}
	result := runSucceeded
	if len(errs) > 0 {
		result = runFailed
	}
	if pass.Err() != nil && ctx.Err() == nil {
		if len(errs) == 0 && all > 0 {
			result = runCutShort
		} else {
			result = runFailed
		}
		// What was cut short is for the next pass, unless this one got nowhere.
		report.More = all > 0
		util.Log(ctx).Warn("maintenance ran out of time", "step", last)
	}
	if ctx.Err() == nil {
		countRun(ctx, result)
	}
	util.Log(ctx).Info("maintenance ran", "done", report.Done, "left", report.Left)
	return report, errors.Join(errs...)
}

// step takes one batch of s and reports how many rows it dealt with and whether
// there are more.
func (m *Maintainer) step(ctx context.Context, s maintenanceStep, report *Report) (int64, bool, error) {
	done, more, err := s.run(ctx)
	report.Done[s.name] = done
	var left int64
	if err != nil || more {
		var countErr error
		if left, countErr = s.left(ctx); countErr != nil {
			return done, more, errors.Join(err, countErr)
		}
	}
	report.Left[s.name] = left
	metrics().retentionBacklog.Record(ctx, left, metric.WithAttributes(attribute.String("step", s.name)))
	return done, more, err
}

func (m *Maintainer) steps(now time.Time) []maintenanceStep {
	checkins, pending := m.Planner.Checkins, m.Planner.Pending
	stuck, overdue, expired := now.Add(-stuckAfter), now.Add(-overdueAfter), now.Add(-keepFor)
	limit := countBatches * m.Batch
	steps := []maintenanceStep{{
		// Check-ins that did not reach Trustage.
		name: StepRepublish,
		run: func(ctx context.Context) (int64, bool, error) {
			rows, err := checkins.StuckIngests(ctx, stuck, m.Batch)
			return each(ctx, m, rows, err, m.republish)
		},
		left: func(ctx context.Context) (int64, error) { return checkins.CountStuck(ctx, stuck, limit) },
	}, {
		// Check-ins whose timer never fired.
		name: StepRearm,
		run: func(ctx context.Context) (int64, bool, error) {
			rows, err := checkins.Overdue(ctx, overdue, m.Batch)
			return each(ctx, m, rows, err, func(ctx context.Context, c *models.Checkin) error {
				return m.rearm(ctx, c, now)
			})
		},
		left: func(ctx context.Context) (int64, error) { return checkins.CountOverdue(ctx, overdue, limit) },
	}, {
		// Goals whose check-ins could not be planned when something happened.
		name: StepReplan,
		run: func(ctx context.Context) (int64, bool, error) {
			rows, err := pending.Oldest(ctx, stuck, m.Batch)
			return each(ctx, m, rows, err, m.replan)
		},
		left: func(ctx context.Context) (int64, error) { return pending.Count(ctx, stuck, limit) },
	}, {
		// What is past its retention.
		name: StepDelete,
		run: func(ctx context.Context) (int64, bool, error) {
			return m.Retention.DeleteExpired(ctx, expired, m.Batch)
		},
		left: func(ctx context.Context) (int64, error) { return m.Retention.CountExpired(ctx, expired, limit) },
	}}
	if m.Calendar == nil {
		return steps
	}
	return append(steps, maintenanceStep{
		// Calendar work whose message got lost, or that a worker left behind.
		name: StepRequeue,
		run: func(ctx context.Context) (int64, bool, error) {
			rows, err := m.Calendar.Work.Left(ctx, stuck, m.Batch)
			return each(ctx, m, rows, err, m.Calendar.QueueAgain)
		},
		left: func(ctx context.Context) (int64, error) { return m.Calendar.Work.CountLeft(ctx, stuck, limit) },
	}, maintenanceStep{
		// Goals whose calendar was not told of what happened. They are only queued here,
		// so another batch would find the same ones; the next run sees what is left.
		name: StepCalendar,
		run: func(ctx context.Context) (int64, bool, error) {
			queued, err := m.Calendar.SyncMissed(ctx, now.Add(-missedWithin), stuck, m.Batch)
			return queued, false, err
		},
		left: func(context.Context) (int64, error) { return 0, nil },
	})
}

// each has do deal with rows, several at a time, until one fails or the step is
// out of time, and reports whether there may be more. At least one is dealt with,
// so that passes get somewhere however short their time is. It passes on the error
// of reading the rows.
func each[T any](
	ctx context.Context,
	m *Maintainer,
	rows []T,
	err error,
	do func(context.Context, T) error,
) (int64, bool, error) {
	if err != nil || len(rows) == 0 {
		return 0, false, err
	}
	end := time.Now().Add(m.StepBudget)
	var next, done atomic.Int64
	var failed atomic.Bool
	failures := make(chan error, maintenanceWorkers)
	work := func() {
		for !failed.Load() && ctx.Err() == nil {
			i := int(next.Add(1)) - 1
			if i >= len(rows) || (i > 0 && time.Now().After(end)) {
				return
			}
			if doErr := do(ctx, rows[i]); doErr != nil {
				failed.Store(true)
				failures <- doErr
				return
			}
			done.Add(1)
		}
	}

	var helpers sync.WaitGroup
	if pool, poolErr := m.Workers.GetPool(); poolErr == nil {
		for range maintenanceWorkers - 1 {
			helpers.Add(1)
			if pool.Submit(ctx, func() { defer helpers.Done(); work() }) != nil {
				helpers.Done()
				break // the pool is busy; go on with who is here
			}
		}
	}
	work()
	helpers.Wait()
	close(failures)
	errs := []error{ctx.Err()}
	for failure := range failures {
		errs = append(errs, failure)
	}
	n := done.Load()
	return n, n < int64(len(rows)) || len(rows) == m.Batch, errors.Join(errs...)
}

// republish hands on a check-in again. Its wait starts anew, so an outage does not
// add a message for it every hour.
func (m *Maintainer) republish(ctx context.Context, c *models.Checkin) error {
	if err := m.Planner.handOn(ctx, c); err != nil {
		return err
	}
	return m.Planner.Checkins.TouchIngest(ctx, c.GetID(), c.Version)
}

// rearm gives a check-in a new timer for now. It stays the message it was.
func (m *Maintainer) rearm(ctx context.Context, c *models.Checkin, now time.Time) error {
	err := m.Planner.place(ctx, c, c.AgreedAt, now)
	if errors.Is(err, repository.ErrConflict) {
		return nil // someone dealt with it meanwhile
	}
	return err
}

// replan goes over a goal's check-ins. One that fails waits behind the others, so
// that it does not stop them.
func (m *Maintainer) replan(ctx context.Context, mark *models.PendingPlan) error {
	err := m.Planner.PlanGoal(ctx, mark.GoalID)
	if err == nil {
		return nil
	}
	util.Log(ctx).WithError(err).Error("could not plan check-ins; the next maintenance will",
		"goal_id", mark.GoalID)
	return m.Planner.Pending.Postpone(ctx, mark.GoalID, mark.EventID)
}
