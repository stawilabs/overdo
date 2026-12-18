package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/workerpool"
	"gorm.io/gorm"

	"stawi.org/overdo/apps/default/service/models"
)

const columnNextAllowedAt = "next_allowed_at"

// OAuthTokenRepository handles OAuth token persistence.
type OAuthTokenRepository interface {
	Create(ctx context.Context, token *models.OAuthToken) error
	GetByUserAndProvider(
		ctx context.Context,
		userID string,
		provider models.CalendarProvider,
	) (*models.OAuthToken, error)
	Update(ctx context.Context, token *models.OAuthToken, fields ...string) (int64, error)
	Delete(ctx context.Context, id string) error
	// ReserveCall takes the right to call provider for userID at now, and reports
	// whether it could. Nobody else gets it, on any replica, for minInterval or
	// until ReleaseCall.
	ReserveCall(ctx context.Context, userID, provider string, now time.Time, minInterval time.Duration) (bool, error)
	// ReleaseCall ends a call that was reserved until reservedUntil: the next may
	// be made at next. A next that is later than what is stored always counts.
	ReleaseCall(ctx context.Context, userID, provider string, reservedUntil, next time.Time) error
}

type oauthTokenRepository struct {
	datastore.BaseRepository[*models.OAuthToken]
}

// NewOAuthTokenRepository creates an OAuth token repository.
func NewOAuthTokenRepository(ctx context.Context, dbPool pool.Pool, workMan workerpool.Manager) OAuthTokenRepository {
	return &oauthTokenRepository{
		BaseRepository: datastore.NewBaseRepository[*models.OAuthToken](
			ctx, dbPool, workMan, func() *models.OAuthToken { return &models.OAuthToken{} },
		),
	}
}

func (r *oauthTokenRepository) Create(ctx context.Context, token *models.OAuthToken) error {
	return r.BaseRepository.Create(ctx, token)
}

func (r *oauthTokenRepository) GetByUserAndProvider(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
) (*models.OAuthToken, error) {
	token := &models.OAuthToken{}
	// A replica may still have tokens that a refresh has replaced.
	err := r.Pool().DB(ctx, false).Where("user_id = ? AND provider = ?", userID, string(provider)).First(token).Error
	if err != nil {
		return nil, fmt.Errorf("get calendar connection: %w", err)
	}
	return token, nil
}

func (r *oauthTokenRepository) Update(ctx context.Context, token *models.OAuthToken, fields ...string) (int64, error) {
	return r.BaseRepository.Update(ctx, token, fields...)
}

func (r *oauthTokenRepository) Delete(ctx context.Context, id string) error {
	return r.BaseRepository.Delete(ctx, id)
}

func (r *oauthTokenRepository) ReserveCall(
	ctx context.Context,
	userID, provider string,
	now time.Time,
	minInterval time.Duration,
) (bool, error) {
	res := r.connection(ctx, userID, provider).Where("next_allowed_at <= ?", now).
		Updates(map[string]any{columnNextAllowedAt: now.Add(minInterval), columnModifiedAt: now})
	if res.Error != nil {
		return false, fmt.Errorf("reserve calendar call: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
}

func (r *oauthTokenRepository) ReleaseCall(
	ctx context.Context,
	userID, provider string,
	reservedUntil, next time.Time,
) error {
	err := r.connection(ctx, userID, provider).
		Where("next_allowed_at = ? OR next_allowed_at < ?", reservedUntil, next).
		Updates(map[string]any{columnNextAllowedAt: next, columnModifiedAt: time.Now()}).Error
	if err != nil {
		return fmt.Errorf("release calendar call: %w", err)
	}
	return nil
}

func (r *oauthTokenRepository) connection(ctx context.Context, userID, provider string) *gorm.DB {
	return r.Pool().DB(ctx, false).Table(models.OAuthToken{}.TableName()).
		Where("user_id = ? AND provider = ? AND deleted_at IS NULL", userID, provider)
}
