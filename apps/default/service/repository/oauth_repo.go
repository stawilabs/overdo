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
	columnAccessToken   = "access_token"
	columnRefreshToken  = "refresh_token"
	columnNextAllowedAt = "next_allowed_at"
)

// OAuthTokenRepository keeps people's calendar connections: one row for each person
// and provider, which stays when the connection ends, as the provider's limits do.
type OAuthTokenRepository interface {
	// GetByUserAndProvider returns an active connection, or a not-found error.
	GetByUserAndProvider(
		ctx context.Context,
		userID string,
		provider models.CalendarProvider,
	) (*models.OAuthToken, error)
	// Prepare makes sure there is a row, so that calls can be reserved before there
	// are tokens.
	Prepare(ctx context.Context, userID string, provider models.CalendarProvider) error
	// SaveTokens stores token's sealed tokens and makes the connection active. With a
	// replaces it does so only while that is the stored refresh token, and reports
	// whether it did: another refresh, or a new connection, may have come first.
	SaveTokens(ctx context.Context, token *models.OAuthToken, replaces string) (bool, error)
	// End gives the connection a status that is not active and deletes its tokens.
	// refreshToken has the meaning of replaces in SaveTokens.
	End(ctx context.Context, userID string, provider models.CalendarProvider, status, refreshToken string) (bool, error)

	// ReserveCall takes the right to call provider for userID at now, and reports
	// whether it could. Nobody else gets it, on any replica, for minInterval or
	// until ReleaseCall.
	ReserveCall(ctx context.Context, userID, provider string, now time.Time, minInterval time.Duration) (bool, error)
	// ReleaseCall ends a call that was reserved until reservedUntil: the next may
	// be made at next. A next that is later than what is stored always counts.
	ReleaseCall(ctx context.Context, userID, provider string, reservedUntil, next time.Time) error
	// NextAllowedAt returns when the next call may be made, or a not-found error.
	NextAllowedAt(ctx context.Context, userID, provider string) (time.Time, error)
}

type oauthTokenRepository struct{ pool pool.Pool }

// NewOAuthTokenRepository creates a repository of calendar connections. It reads
// from the primary: a replica may still have tokens that were replaced.
func NewOAuthTokenRepository(dbPool pool.Pool) OAuthTokenRepository {
	return &oauthTokenRepository{pool: dbPool}
}

// connection selects the row of userID and provider. It names the table, as updates
// through the model would also ask for a version.
func (r *oauthTokenRepository) connection(ctx context.Context, userID, provider string) *gorm.DB {
	return r.pool.DB(ctx, false).Table(models.OAuthToken{}.TableName()).
		Where("user_id = ? AND provider = ? AND deleted_at IS NULL", userID, provider)
}

func (r *oauthTokenRepository) GetByUserAndProvider(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
) (*models.OAuthToken, error) {
	token := &models.OAuthToken{}
	err := r.connection(ctx, userID, string(provider)).Where("status = ?", models.ConnectionActive).First(token).Error
	if err != nil {
		return nil, fmt.Errorf("get calendar connection: %w", err)
	}
	return token, nil
}

func (r *oauthTokenRepository) Prepare(ctx context.Context, userID string, provider models.CalendarProvider) error {
	err := r.pool.DB(ctx, false).Clauses(clause.OnConflict{DoNothing: true}).Create(&models.OAuthToken{
		UserID: userID, Provider: provider, Status: models.ConnectionConnecting,
		ExpiresAt: time.Unix(0, 0), NextAllowedAt: time.Unix(0, 0),
	}).Error
	if err != nil {
		return fmt.Errorf("prepare calendar connection: %w", err)
	}
	return nil
}

func (r *oauthTokenRepository) SaveTokens(
	ctx context.Context,
	token *models.OAuthToken,
	replaces string,
) (bool, error) {
	return r.change(ctx, token.UserID, token.Provider, replaces, map[string]any{
		columnStatus:       models.ConnectionActive,
		columnAccessToken:  token.AccessToken,
		columnRefreshToken: token.RefreshToken,
		"token_type":       token.TokenType,
		"expires_at":       token.ExpiresAt,
	})
}

func (r *oauthTokenRepository) End(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
	status, refreshToken string,
) (bool, error) {
	return r.change(ctx, userID, provider, refreshToken, map[string]any{
		columnStatus: status, columnAccessToken: "", columnRefreshToken: "",
	})
}

func (r *oauthTokenRepository) change(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
	refreshToken string,
	values map[string]any,
) (bool, error) {
	rows := r.connection(ctx, userID, string(provider))
	if refreshToken != "" {
		rows = rows.Where("refresh_token = ?", refreshToken)
	}
	values[columnModifiedAt] = time.Now()
	res := rows.Updates(values)
	if res.Error != nil {
		return false, fmt.Errorf("change calendar connection: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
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

func (r *oauthTokenRepository) NextAllowedAt(ctx context.Context, userID, provider string) (time.Time, error) {
	token := &models.OAuthToken{}
	if err := r.connection(ctx, userID, provider).Select(columnNextAllowedAt).First(token).Error; err != nil {
		return time.Time{}, fmt.Errorf("get next calendar call: %w", err)
	}
	return token.NextAllowedAt, nil
}
