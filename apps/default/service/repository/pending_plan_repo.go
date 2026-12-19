package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3/datastore/pool"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"stawi.org/overdo/apps/default/service/models"
)

const (
	columnEventID   = "event_id"
	columnPendingAt = "pending_at"

	markBatch = 500
)

// PendingPlanRepository keeps which goals have yet to have their check-ins
// planned. EventRepository.AppendPending sets the marks.
type PendingPlanRepository interface {
	// Mark notes that goals have yet to be planned though nothing happened to them.
	// A goal that is marked already keeps its mark.
	Mark(ctx context.Context, goals []*models.Goal) error
	// Latest returns the event the goal's check-ins have yet to be planned for, or
	// "" when there is none.
	Latest(ctx context.Context, goalID string) (string, error)
	// Clear removes the goal's mark, unless an event after eventID has set it.
	Clear(ctx context.Context, goalID, eventID string) error
	// Postpone puts a mark that is still that of eventID behind all others.
	Postpone(ctx context.Context, goalID, eventID string) error
	// Oldest returns up to limit marks of any user from before the given time,
	// oldest first.
	Oldest(ctx context.Context, before time.Time, limit int) ([]*models.PendingPlan, error)
	// Count returns how many marks there are from before the given time, counting
	// up to limit.
	Count(ctx context.Context, before time.Time, limit int) (int64, error)
}

type pendingPlanRepository struct{ pool pool.Pool }

// NewPendingPlanRepository creates a repository of pending plans.
func NewPendingPlanRepository(dbPool pool.Pool) PendingPlanRepository {
	return &pendingPlanRepository{pool: dbPool}
}

// markPending notes in tx that event has yet to be planned for.
func markPending(tx *gorm.DB, event *models.Event) error {
	now := time.Now()
	mark := &models.PendingPlan{GoalID: event.GoalID, EventID: event.GetID(), PendingAt: now}
	mark.CopyPartitionInfo(&event.BaseModel)
	err := tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "goal_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			columnEventID: mark.EventID, columnPendingAt: now, columnModifiedAt: now,
		}),
	}).Create(mark).Error
	if err != nil {
		return fmt.Errorf("mark goal for planning: %w", err)
	}
	return nil
}

func (r *pendingPlanRepository) Mark(ctx context.Context, goals []*models.Goal) error {
	now := time.Now()
	marks := make([]*models.PendingPlan, 0, len(goals))
	for _, g := range goals {
		// No event is named like a goal, so the next one replaces this mark.
		mark := &models.PendingPlan{GoalID: g.GetID(), EventID: g.GetID(), PendingAt: now}
		mark.CopyPartitionInfo(&g.BaseModel)
		marks = append(marks, mark)
	}
	err := r.pool.DB(ctx, false).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "goal_id"}}, DoNothing: true,
	}).CreateInBatches(marks, markBatch).Error
	if err != nil {
		return fmt.Errorf("mark goals for planning: %w", err)
	}
	return nil
}

func (r *pendingPlanRepository) Latest(ctx context.Context, goalID string) (string, error) {
	var ids []string
	err := r.pool.DB(ctx, false).Model(&models.PendingPlan{}).Where("goal_id = ?", goalID).
		Pluck(columnEventID, &ids).Error
	if err != nil {
		return "", fmt.Errorf("get pending plan: %w", err)
	}
	if len(ids) == 0 {
		return "", nil
	}
	return ids[0], nil
}

func (r *pendingPlanRepository) Clear(ctx context.Context, goalID, eventID string) error {
	err := r.pool.DB(ctx, false).Unscoped().Where("goal_id = ? AND event_id = ?", goalID, eventID).
		Delete(&models.PendingPlan{}).Error
	if err != nil {
		return fmt.Errorf("clear pending plan: %w", err)
	}
	return nil
}

func (r *pendingPlanRepository) Postpone(ctx context.Context, goalID, eventID string) error {
	now := time.Now()
	err := r.pool.DB(ctx, false).Table(models.PendingPlan{}.TableName()).
		Where("goal_id = ? AND event_id = ?", goalID, eventID).
		Updates(map[string]any{columnPendingAt: now, columnModifiedAt: now}).Error
	if err != nil {
		return fmt.Errorf("postpone pending plan: %w", err)
	}
	return nil
}

func (r *pendingPlanRepository) Oldest(
	ctx context.Context,
	before time.Time,
	limit int,
) ([]*models.PendingPlan, error) {
	var marks []*models.PendingPlan
	err := r.pool.DB(ctx, false).Where("pending_at < ?", before).
		Order(columnPendingAt).Limit(limit).Find(&marks).Error
	if err != nil {
		return nil, fmt.Errorf("list pending plans: %w", err)
	}
	return marks, nil
}

func (r *pendingPlanRepository) Count(ctx context.Context, before time.Time, limit int) (int64, error) {
	db := r.pool.DB(ctx, false)
	n, err := countUpTo(db, db.Model(&models.PendingPlan{}).Where("pending_at < ?", before), limit)
	if err != nil {
		return 0, fmt.Errorf("count pending plans: %w", err)
	}
	return n, nil
}
