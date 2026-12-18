package repository

import (
	"context"
	"fmt"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/workerpool"

	"stawi.org/overdo/apps/default/service/models"
)

// UserPreferencesRepository handles user preferences operations.
type UserPreferencesRepository interface {
	Create(ctx context.Context, prefs *models.UserPreferences) error
	GetByUserID(ctx context.Context, userID string) (*models.UserPreferences, error)
	Update(ctx context.Context, prefs *models.UserPreferences, fields ...string) (int64, error)
}

type userPreferencesRepository struct {
	datastore.BaseRepository[*models.UserPreferences]
}

// NewUserPreferencesRepository creates a user preferences repository.
func NewUserPreferencesRepository(
	ctx context.Context,
	dbPool pool.Pool,
	workMan workerpool.Manager,
) UserPreferencesRepository {
	return &userPreferencesRepository{
		BaseRepository: datastore.NewBaseRepository[*models.UserPreferences](
			ctx, dbPool, workMan, func() *models.UserPreferences { return &models.UserPreferences{} },
		),
	}
}

func (r *userPreferencesRepository) Create(ctx context.Context, prefs *models.UserPreferences) error {
	return r.BaseRepository.Create(ctx, prefs)
}

func (r *userPreferencesRepository) GetByUserID(ctx context.Context, userID string) (*models.UserPreferences, error) {
	prefs := &models.UserPreferences{}
	// Primary: an update starts from what this returns.
	err := r.Pool().DB(ctx, false).Where("user_id = ? AND deleted_at IS NULL", userID).
		Order("created_at DESC").First(prefs).Error
	if err != nil {
		return nil, fmt.Errorf("get preferences: %w", err)
	}
	return prefs, nil
}

func (r *userPreferencesRepository) Update(
	ctx context.Context,
	prefs *models.UserPreferences,
	fields ...string,
) (int64, error) {
	return r.BaseRepository.Update(ctx, prefs, fields...)
}
