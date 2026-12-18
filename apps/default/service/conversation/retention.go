package conversation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3/telemetry"
	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/repository"
)

const (
	// keepFor is how long messages, finished check-ins and usage counts are kept.
	keepFor = 30 * 24 * time.Hour
	// stuckAfter is how long a check-in may take to reach Trustage.
	stuckAfter = 10 * time.Minute
	// overdueAfter is how late a timer may be before it counts as lost.
	overdueAfter = time.Hour
	// replanWindow covers the events since the last hourly pass, twice.
	replanWindow = 2 * time.Hour

	maintenanceBatch = 5000
	// maintenanceStepBudget bounds each of the four steps, so that none keeps
	// the others waiting and all fit in the 30 seconds Trustage waits.
	maintenanceStepBudget = 5 * time.Second
)

// MaintainerDeps is what maintenance works with, beside the planner's own.
type MaintainerDeps struct {
	Planner   *Planner
	Retention repository.RetentionRepository
	// Batch is how many rows are taken at a time; 0 means 5,000.
	Batch int
	// StepBudget is how long each step may take; 0 means 5 seconds.
	StepBudget time.Duration
}

// Maintainer makes up for what got lost on the way and deletes what is old.
type Maintainer struct {
	MaintainerDeps

	backlog telemetry.Gauge
}

// Report says what a maintenance pass did.
type Report struct {
	// Deleted counts rows past their retention that went.
	Deleted int64 `json:"deleted"`
	// Republished counts check-ins handed to Trustage again.
	Republished int `json:"republished"`
	// Replanned counts goals whose check-ins were gone over.
	Replanned int `json:"replanned"`
	// Remaining counts rows past their retention that are left.
	Remaining int64 `json:"-"`
}

// NewMaintainer creates a maintainer.
func NewMaintainer(deps MaintainerDeps) *Maintainer {
	if deps.Batch == 0 {
		deps.Batch = maintenanceBatch
	}
	if deps.StepBudget == 0 {
		deps.StepBudget = maintenanceStepBudget
	}
	return &Maintainer{MaintainerDeps: deps, backlog: telemetry.NewBusinessMetrics("overdo").
		Gauge("overdo_retention_backlog", "Rows past their retention that the last maintenance pass left")}
}

// Run makes one pass. Each step works until it is done or out of time, whatever
// became of the others; the next pass goes on from there.
func (m *Maintainer) Run(ctx context.Context) (Report, error) {
	var report Report
	now := m.Planner.Now()
	err := errors.Join(
		m.republish(ctx, now, &report),
		m.rearm(ctx, now, &report),
		m.replan(ctx, now, &report),
		m.retain(ctx, now, &report),
	)
	util.Log(ctx).Info("maintenance ran", "deleted", report.Deleted, "republished", report.Republished,
		"replanned", report.Replanned, "remaining", report.Remaining)
	return report, err
}

// step calls batch until it reports that nothing is left, or time is up.
func (m *Maintainer) step(ctx context.Context, name string, batch func(outOfTime func() bool) (bool, error)) error {
	end := time.Now().Add(m.StepBudget)
	outOfTime := func() bool { return ctx.Err() != nil || time.Now().After(end) }
	for {
		more, err := batch(outOfTime)
		if err != nil {
			return fmt.Errorf("maintenance: %s: %w", name, err)
		}
		if !more {
			return nil
		}
		if outOfTime() {
			util.Log(ctx).Warn("maintenance ran out of time", "step", name)
			return ctx.Err()
		}
	}
}

// republish hands on the check-ins that did not reach Trustage. Their wait
// starts again, so an outage does not add a message for each of them every hour.
func (m *Maintainer) republish(ctx context.Context, now time.Time, report *Report) error {
	return m.step(ctx, "republish", func(outOfTime func() bool) (bool, error) {
		rows, err := m.Planner.Checkins.StuckIngests(ctx, now.Add(-stuckAfter), m.Batch)
		if err != nil {
			return false, err
		}
		for _, c := range rows {
			if outOfTime() {
				return true, nil
			}
			if err = m.Planner.handOn(ctx, c); err != nil {
				return false, err
			}
			if err = m.Planner.Checkins.TouchIngest(ctx, c.GetID(), c.Version); err != nil {
				return false, err
			}
			report.Republished++
		}
		return len(rows) == m.Batch, nil
	})
}

// rearm gives a new timer to check-ins whose timer never fired or whose fire
// never succeeded.
func (m *Maintainer) rearm(ctx context.Context, now time.Time, report *Report) error {
	return m.step(ctx, "rearm", func(outOfTime func() bool) (bool, error) {
		rows, err := m.Planner.Checkins.Overdue(ctx, now.Add(-overdueAfter), m.Batch)
		if err != nil {
			return false, err
		}
		for _, c := range rows {
			if outOfTime() {
				return true, nil
			}
			err = m.Planner.place(ctx, c, c.AgreedAt, now)
			if errors.Is(err, repository.ErrConflict) {
				continue // someone dealt with it meanwhile
			}
			if err != nil {
				return false, err
			}
			report.Republished++
		}
		return len(rows) == m.Batch, nil
	})
}

// replan goes over the goals something happened to lately, in case planning
// failed then: it adds the check-ins they lack and cancels those they should
// not have. One goal that fails does not stop the others.
func (m *Maintainer) replan(ctx context.Context, now time.Time, report *Report) error {
	after := ""
	var failed []error
	err := m.step(ctx, "replan", func(outOfTime func() bool) (bool, error) {
		ids, err := m.Planner.Events.ListActiveGoals(ctx, now.Add(-replanWindow), after, m.Batch)
		if err != nil {
			return false, err
		}
		for _, id := range ids {
			if outOfTime() {
				return true, nil
			}
			after = id
			if err = m.Planner.PlanGoal(ctx, id); err != nil {
				failed = append(failed, fmt.Errorf("replan goal %s: %w", id, err))
				continue
			}
			report.Replanned++
		}
		return len(ids) == m.Batch, nil
	})
	return errors.Join(append(failed, err)...)
}

// retain deletes what is past its retention and records how much is left.
func (m *Maintainer) retain(ctx context.Context, now time.Time, report *Report) error {
	before := now.Add(-keepFor)
	err := m.step(ctx, "retain", func(func() bool) (bool, error) {
		deleted, more, err := m.Retention.DeleteExpired(ctx, before, m.Batch)
		report.Deleted += deleted
		return more, err
	})
	if err != nil {
		return err
	}
	if report.Remaining, err = m.Retention.CountExpired(ctx, before); err != nil {
		return err
	}
	m.backlog.Record(ctx, report.Remaining)
	return nil
}
