package repository

import (
	"context"

	"github.com/pitabwire/frame/v2/datastore"
	"github.com/pitabwire/frame/v2/datastore/pool"
	"github.com/pitabwire/frame/v2/workerpool"

	"stawi.org/overdo/apps/default/service/models"
)

// ProgressProjectionRepository handles progress projection operations.
type ProgressProjectionRepository interface {
	Create(ctx context.Context, proj *models.ProgressProjection) error
	GetByGoalID(ctx context.Context, goalID string) (*models.ProgressProjection, error)
	Update(ctx context.Context, proj *models.ProgressProjection, fields ...string) (int64, error)
}

type progressProjectionRepository struct {
	datastore.BaseRepository[*models.ProgressProjection]
}

// NewProgressProjectionRepository creates a progress projection repository.
func NewProgressProjectionRepository(
	ctx context.Context,
	dbPool pool.Pool,
	workMan workerpool.Manager,
) ProgressProjectionRepository {
	return &progressProjectionRepository{
		BaseRepository: datastore.NewBaseRepository[*models.ProgressProjection](
			ctx, dbPool, workMan, func() *models.ProgressProjection { return &models.ProgressProjection{} },
		),
	}
}

func (r *progressProjectionRepository) Create(ctx context.Context, proj *models.ProgressProjection) error {
	return r.BaseRepository.Create(ctx, proj)
}

func (r *progressProjectionRepository) GetByGoalID(
	ctx context.Context,
	goalID string,
) (*models.ProgressProjection, error) {
	return r.BaseRepository.GetLastestBy(ctx, map[string]any{"goal_id": goalID})
}

func (r *progressProjectionRepository) Update(
	ctx context.Context,
	proj *models.ProgressProjection,
	fields ...string,
) (int64, error) {
	return r.BaseRepository.Update(ctx, proj, fields...)
}

// EffortProjectionRepository handles effort projection operations.
type EffortProjectionRepository interface {
	Create(ctx context.Context, proj *models.EffortProjection) error
	GetByGoalID(ctx context.Context, goalID string) (*models.EffortProjection, error)
	Update(ctx context.Context, proj *models.EffortProjection, fields ...string) (int64, error)
}

type effortProjectionRepository struct {
	datastore.BaseRepository[*models.EffortProjection]
}

// NewEffortProjectionRepository creates an effort projection repository.
func NewEffortProjectionRepository(
	ctx context.Context,
	dbPool pool.Pool,
	workMan workerpool.Manager,
) EffortProjectionRepository {
	return &effortProjectionRepository{
		BaseRepository: datastore.NewBaseRepository[*models.EffortProjection](
			ctx, dbPool, workMan, func() *models.EffortProjection { return &models.EffortProjection{} },
		),
	}
}

func (r *effortProjectionRepository) Create(ctx context.Context, proj *models.EffortProjection) error {
	return r.BaseRepository.Create(ctx, proj)
}

func (r *effortProjectionRepository) GetByGoalID(ctx context.Context, goalID string) (*models.EffortProjection, error) {
	return r.BaseRepository.GetLastestBy(ctx, map[string]any{"goal_id": goalID})
}

func (r *effortProjectionRepository) Update(
	ctx context.Context,
	proj *models.EffortProjection,
	fields ...string,
) (int64, error) {
	return r.BaseRepository.Update(ctx, proj, fields...)
}
