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

	columnPendingConnectID = "pending_connect_id"
)

// OAuthTokenRepository keeps people's calendar connections: one row for each person
// and provider, which stays when the connection ends, as the provider's limits do.
type OAuthTokenRepository interface {
	// Get returns the connection whatever its status, or a not-found error.
	Get(ctx context.Context, userID string, provider models.CalendarProvider) (*models.OAuthToken, error)
	// GetByUserAndProvider returns an active connection, or a not-found error.
	GetByUserAndProvider(
		ctx context.Context,
		userID string,
		provider models.CalendarProvider,
	) (*models.OAuthToken, error)
	// Prepare begins the attempt connectID to connect, in place of any other. It makes
	// sure there is a row, so that calls can be reserved before there are tokens.
	Prepare(ctx context.Context, userID string, provider models.CalendarProvider, connectID string) error
	// Connect stores the sealed tokens of token, makes the connection
	// active and the one that the person uses, all or nothing. It does so only while
	// token's ConnectID is the pending attempt, and reports whether it was.
	Connect(ctx context.Context, token *models.OAuthToken) (bool, error)
	// Abandon makes sure that the attempt connectID, or with "" any attempt of the
	// person, stores nothing any more. It reports whether there was one to stop.
	Abandon(ctx context.Context, userID, connectID string) (bool, error)
	// SaveTokens stores token's sealed tokens and makes the connection active, while
	// replaces is the stored refresh token. It reports whether it was: another refresh,
	// or a new connection, may have come first.
	SaveTokens(ctx context.Context, token *models.OAuthToken, replaces string) (bool, error)
	// End gives the connection a status that is not active and deletes its tokens.
	// With a refreshToken it does so only while that is the stored one.
	End(ctx context.Context, userID string, provider models.CalendarProvider, status, refreshToken string) (bool, error)

	// ReserveCall takes the right to call provider for userID at now, and reports
	// whether it could. Nobody else gets it, on any replica, for minInterval or
	// until ReleaseCall.
	ReserveCall(ctx context.Context, userID, provider string, now time.Time, minInterval time.Duration) (bool, error)
	// ReleaseCall ends a call that was reserved until reservedUntil: the next may
	// be made at next. A next that is later than what is stored always counts.
	ReleaseCall(ctx context.Context, userID, provider string, reservedUntil, next time.Time) error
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

func (r *oauthTokenRepository) Get(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
) (*models.OAuthToken, error) {
	token := &models.OAuthToken{}
	if err := r.connection(ctx, userID, string(provider)).First(token).Error; err != nil {
		return nil, fmt.Errorf("get calendar connection: %w", err)
	}
	return token, nil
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

func (r *oauthTokenRepository) Prepare(
	ctx context.Context,
	userID string,
	provider models.CalendarProvider,
	connectID string,
) error {
	return prepareConnection(r.pool.DB(ctx, false), &models.OAuthToken{
		UserID: userID, Provider: provider, PendingConnectID: connectID,
	})
}

// prepareConnection makes attempt's PendingConnectID the pending one of its person
// and provider, in a new row if they have none.
func prepareConnection(db *gorm.DB, attempt *models.OAuthToken) error {
	attempt.Status = models.ConnectionConnecting
	never := time.Unix(0, 0)
	attempt.ExpiresAt, attempt.NextAllowedAt, attempt.ConnectedAt = never, never, never
	res := db.Clauses(clause.OnConflict{DoNothing: true}).Create(attempt)
	if res.Error == nil && res.RowsAffected == 0 {
		res = db.Table(models.OAuthToken{}.TableName()).
			Where("user_id = ? AND provider = ? AND deleted_at IS NULL", attempt.UserID, attempt.Provider).
			Updates(map[string]any{columnPendingConnectID: attempt.PendingConnectID, columnModifiedAt: time.Now()})
	}
	if res.Error != nil {
		return fmt.Errorf("prepare calendar connection: %w", res.Error)
	}
	return nil
}

func (r *oauthTokenRepository) Connect(ctx context.Context, token *models.OAuthToken) (bool, error) {
	now, connected := time.Now(), false
	err := r.pool.DB(ctx, false).Transaction(func(tx *gorm.DB) error {
		res := tx.Table(models.OAuthToken{}.TableName()).
			Where("user_id = ? AND provider = ? AND pending_connect_id = ? AND deleted_at IS NULL",
				token.UserID, token.Provider, token.ConnectID).
			Updates(map[string]any{
				columnStatus: models.ConnectionActive, columnAccessToken: token.AccessToken,
				columnRefreshToken: token.RefreshToken, "token_type": token.TokenType, "expires_at": token.ExpiresAt,
				columnPendingConnectID: "", "connect_id": token.ConnectID, "connected_at": token.ConnectedAt,
				columnModifiedAt: now,
			})
		if connected = res.RowsAffected == 1; res.Error != nil || !connected {
			return res.Error
		}
		// The main calendar: one that was chosen before may be another account's.
		return tx.Table(models.UserPreferences{}.TableName()).
			Where("user_id = ? AND deleted_at IS NULL", token.UserID).
			Updates(map[string]any{
				"calendar_provider": token.Provider, "calendar_id": "", columnModifiedAt: now,
				"version": gorm.Expr("version + 1"),
			}).Error
	})
	if err != nil {
		return false, fmt.Errorf("store calendar connection: %w", err)
	}
	return connected, nil
}

func (r *oauthTokenRepository) Abandon(ctx context.Context, userID, connectID string) (bool, error) {
	rows := r.pool.DB(ctx, false).Table(models.OAuthToken{}.TableName()).
		Where("user_id = ? AND pending_connect_id <> '' AND deleted_at IS NULL", userID)
	if connectID != "" {
		rows = rows.Where("pending_connect_id = ?", connectID)
	}
	res := rows.Updates(map[string]any{columnPendingConnectID: "", columnModifiedAt: time.Now()})
	if res.Error != nil {
		return false, fmt.Errorf("abandon connecting a calendar: %w", res.Error)
	}
	return res.RowsAffected > 0, nil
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
