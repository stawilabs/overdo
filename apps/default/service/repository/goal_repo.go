package repository

import (
	"context"
	"fmt"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/workerpool"

	"stawi.org/overdo/apps/default/service/models"
)

// GoalRepository handles goal CRUD operations. What it reads is acted on, so
// reads go to the primary and never observe replica lag.
type GoalRepository interface {
	Create(ctx context.Context, goal *models.Goal) error
	GetByID(ctx context.Context, id string) (*models.Goal, error)
	// Update writes fields and advances the version. It returns 0 when the goal
	// was changed since it was read.
	Update(ctx context.Context, goal *models.Goal, fields ...string) (int64, error)
	ListByUser(ctx context.Context, userID string, status string) ([]*models.Goal, error)
	Delete(ctx context.Context, id string) error
}

type goalRepository struct {
	datastore.BaseRepository[*models.Goal]
}

// NewGoalRepository creates a goal repository.
func NewGoalRepository(ctx context.Context, dbPool pool.Pool, workMan workerpool.Manager) GoalRepository {
	return &goalRepository{
		BaseRepository: datastore.NewBaseRepository[*models.Goal](
			ctx, dbPool, workMan, func() *models.Goal { return &models.Goal{} },
		),
	}
}

func (r *goalRepository) Create(ctx context.Context, goal *models.Goal) error {
	return r.BaseRepository.Create(ctx, goal)
}

func (r *goalRepository) GetByID(ctx context.Context, id string) (*models.Goal, error) {
	goal := &models.Goal{}
	if err := r.Pool().DB(ctx, false).Where("id = ? AND deleted_at IS NULL", id).First(goal).Error; err != nil {
		return nil, fmt.Errorf("get goal: %w", err)
	}
	return goal, nil
}

func (r *goalRepository) Update(ctx context.Context, goal *models.Goal, fields ...string) (int64, error) {
	if len(fields) > 0 {
		// A partial update writes only what it names, the version included.
		fields = append([]string{columnVersion, columnModifiedAt, "modified_by"}, fields...)
	}
	return r.BaseRepository.Update(ctx, goal, fields...)
}

func (r *goalRepository) ListByUser(ctx context.Context, userID string, status string) ([]*models.Goal, error) {
	db := r.Pool().DB(ctx, false)

	var goals []*models.Goal
	query := db.Where("user_id = ? AND deleted_at IS NULL", userID)
	if status != "" {
		query = query.Where("status = ?", status)
	}
	result := query.Order("created_at DESC").Find(&goals)
	if result.Error != nil {
		return nil, fmt.Errorf("list goals: %w", result.Error)
	}

	return goals, nil
}

func (r *goalRepository) Delete(ctx context.Context, id string) error {
	return r.BaseRepository.Delete(ctx, id)
}
