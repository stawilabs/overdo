package repository

import (
	"context"

	"github.com/pitabwire/frame/v3/datastore"
	"github.com/pitabwire/frame/v3/datastore/pool"
	"github.com/pitabwire/frame/v3/workerpool"

	"stawi.org/overdo/apps/default/service/models"
)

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
	return r.BaseRepository.GetLastestBy(ctx, map[string]any{
		columnUserID: userID,
		"provider":   string(provider),
	})
}

func (r *oauthTokenRepository) Update(ctx context.Context, token *models.OAuthToken, fields ...string) (int64, error) {
	return r.BaseRepository.Update(ctx, token, fields...)
}

func (r *oauthTokenRepository) Delete(ctx context.Context, id string) error {
	return r.BaseRepository.Delete(ctx, id)
}
