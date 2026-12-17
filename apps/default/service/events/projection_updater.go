package events

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// ProjectionUpdater handles events that update progress and effort projections.
type ProjectionUpdater struct {
	progressRepo repository.ProgressProjectionRepository
	effortRepo   repository.EffortProjectionRepository
}

// NewProjectionUpdater creates a projection updater.
func NewProjectionUpdater(
	progressRepo repository.ProgressProjectionRepository,
	effortRepo repository.EffortProjectionRepository,
) *ProjectionUpdater {
	return &ProjectionUpdater{
		progressRepo: progressRepo,
		effortRepo:   effortRepo,
	}
}

// HandleEvent processes a domain event and updates projections.
func (u *ProjectionUpdater) HandleEvent(ctx context.Context, emit *business.EventEmitPayload) error {
	log := util.Log(ctx)

	switch emit.Type {
	case models.EventGoalCreated:
		return u.initProjections(ctx, emit)

	case models.EventTaskProposed:
		return u.onTaskProposed(ctx, emit)

	case models.EventTaskCompleted:
		return u.onTaskCompleted(ctx, emit)

	case models.EventTaskRejected:
		return u.onTaskRejected(ctx, emit)

	case models.EventTaskSkipped:
		return u.onTaskSkipped(ctx, emit)

	case models.EventSessionCompleted:
		return u.onSessionCompleted(ctx, emit)

	case models.EventBlockedReported:
		return u.onBlockedReported(ctx, emit)

	case models.EventGoalCompleted:
		return u.onGoalCompleted(ctx, emit)

	default:
		log.Debug("projection updater ignoring event", "type", emit.Type)
		return nil
	}
}

func (u *ProjectionUpdater) initProjections(ctx context.Context, emit *business.EventEmitPayload) error {
	progress := &models.ProgressProjection{
		GoalID:      emit.GoalID,
		LastEventID: emit.EventID,
	}
	if err := u.progressRepo.Create(ctx, progress); err != nil {
		return fmt.Errorf("create progress projection: %w", err)
	}

	effort := &models.EffortProjection{
		GoalID:      emit.GoalID,
		LastEventID: emit.EventID,
	}
	if err := u.effortRepo.Create(ctx, effort); err != nil {
		return fmt.Errorf("create effort projection: %w", err)
	}

	return nil
}

func (u *ProjectionUpdater) onTaskProposed(ctx context.Context, emit *business.EventEmitPayload) error {
	proj, err := u.progressRepo.GetByGoalID(ctx, emit.GoalID)
	if err != nil {
		return fmt.Errorf("get progress projection: %w", err)
	}

	proj.OpenTasks++
	proj.TotalTasks++
	proj.LastEventID = emit.EventID
	now := time.Now()
	proj.LastActivityAt = &now

	_, err = u.progressRepo.Update(ctx, proj, "open_tasks", "total_tasks", "last_event_id", "last_activity_at")
	return err
}

func (u *ProjectionUpdater) onTaskCompleted(ctx context.Context, emit *business.EventEmitPayload) error {
	proj, err := u.progressRepo.GetByGoalID(ctx, emit.GoalID)
	if err != nil {
		return fmt.Errorf("get progress projection: %w", err)
	}

	proj.CompletedTasks++
	if proj.OpenTasks > 0 {
		proj.OpenTasks--
	}
	proj.LastEventID = emit.EventID
	now := time.Now()
	proj.LastActivityAt = &now

	_, err = u.progressRepo.Update(ctx, proj, "completed_tasks", "open_tasks", "last_event_id", "last_activity_at")
	return err
}

func (u *ProjectionUpdater) onTaskRejected(ctx context.Context, emit *business.EventEmitPayload) error {
	proj, err := u.progressRepo.GetByGoalID(ctx, emit.GoalID)
	if err != nil {
		return fmt.Errorf("get progress projection: %w", err)
	}

	if proj.OpenTasks > 0 {
		proj.OpenTasks--
	}
	if proj.TotalTasks > 0 {
		proj.TotalTasks--
	}
	proj.LastEventID = emit.EventID

	_, err = u.progressRepo.Update(ctx, proj, "open_tasks", "total_tasks", "last_event_id")
	return err
}

func (u *ProjectionUpdater) onTaskSkipped(ctx context.Context, emit *business.EventEmitPayload) error {
	proj, err := u.progressRepo.GetByGoalID(ctx, emit.GoalID)
	if err != nil {
		return fmt.Errorf("get progress projection: %w", err)
	}

	if proj.OpenTasks > 0 {
		proj.OpenTasks--
	}
	proj.LastEventID = emit.EventID

	_, err = u.progressRepo.Update(ctx, proj, "open_tasks", "last_event_id")
	return err
}

func (u *ProjectionUpdater) onSessionCompleted(ctx context.Context, emit *business.EventEmitPayload) error {
	proj, err := u.effortRepo.GetByGoalID(ctx, emit.GoalID)
	if err != nil {
		return fmt.Errorf("get effort projection: %w", err)
	}

	var payload models.SessionCompletedPayload
	if unmarshalErr := json.Unmarshal(emit.Payload, &payload); unmarshalErr != nil {
		return fmt.Errorf("unmarshal session payload: %w", unmarshalErr)
	}

	proj.WorkSessions++
	proj.TotalTimeSpent += payload.DurationMinutes
	now := time.Now()
	proj.LastSessionAt = &now
	proj.LastEventID = emit.EventID

	recordActiveDay(proj, now.Format("2006-01-02"))

	_, err = u.effortRepo.Update(ctx, proj,
		"work_sessions", "total_time_spent", "last_session_at",
		"last_event_id", "active_days", "active_days_bitmap")
	return err
}

// recordActiveDay adds today to the active-days bitmap if not already present.
func recordActiveDay(proj *models.EffortProjection, today string) {
	days := extractActiveDays(proj.ActiveDaysBitmap)

	found := false
	for _, d := range days {
		if d == today {
			found = true
			break
		}
	}
	if !found {
		days = append(days, today)
		proj.ActiveDays = len(days)
	}

	daysAny := make([]any, len(days))
	for i, d := range days {
		daysAny[i] = d
	}
	proj.ActiveDaysBitmap = map[string]any{"days": daysAny}
}

func extractActiveDays(bitmap map[string]any) []string {
	if bitmap == nil {
		return nil
	}
	raw, hasDays := bitmap["days"]
	if !hasDays {
		return nil
	}
	daysRaw, isSlice := raw.([]any)
	if !isSlice {
		return nil
	}

	var days []string
	for _, d := range daysRaw {
		if ds, isString := d.(string); isString {
			days = append(days, ds)
		}
	}
	return days
}

func (u *ProjectionUpdater) onBlockedReported(ctx context.Context, emit *business.EventEmitPayload) error {
	proj, err := u.effortRepo.GetByGoalID(ctx, emit.GoalID)
	if err != nil {
		return fmt.Errorf("get effort projection: %w", err)
	}

	proj.RetryCount++
	proj.LastEventID = emit.EventID

	_, err = u.effortRepo.Update(ctx, proj, "retry_count", "last_event_id")
	return err
}

func (u *ProjectionUpdater) onGoalCompleted(ctx context.Context, emit *business.EventEmitPayload) error {
	proj, err := u.progressRepo.GetByGoalID(ctx, emit.GoalID)
	if err != nil {
		return fmt.Errorf("get progress projection: %w", err)
	}

	proj.MilestonesDone++
	proj.LastEventID = emit.EventID
	now := time.Now()
	proj.LastActivityAt = &now

	_, err = u.progressRepo.Update(ctx, proj, "milestones_done", "last_event_id", "last_activity_at")
	return err
}
