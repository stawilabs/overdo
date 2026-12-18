package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3/datastore/pool"
	"gorm.io/gorm"

	"stawi.org/overdo/apps/default/service/models"
)

// CalendarStartTokenRepository keeps the links that connect a calendar.
type CalendarStartTokenRepository interface {
	Create(ctx context.Context, token *models.CalendarStartToken) error
	// GetUsable returns the token with that hash if it can be used at now, or a
	// not-found error.
	GetUsable(ctx context.Context, hash string, now time.Time) (*models.CalendarStartToken, error)
	// Claim uses the token up, and reports whether it was still usable at now.
	Claim(ctx context.Context, hash string, now time.Time) (bool, error)
	// EndAll ends every unused link of the person.
	EndAll(ctx context.Context, userID string, now time.Time) error
	// GetByID returns a link, used or not, or a not-found error.
	GetByID(ctx context.Context, id string) (*models.CalendarStartToken, error)
}

type calendarStartTokenRepository struct{ pool pool.Pool }

// NewCalendarStartTokenRepository creates a repository of calendar links.
func NewCalendarStartTokenRepository(dbPool pool.Pool) CalendarStartTokenRepository {
	return &calendarStartTokenRepository{pool: dbPool}
}

func (r *calendarStartTokenRepository) Create(ctx context.Context, token *models.CalendarStartToken) error {
	if err := r.pool.DB(ctx, false).Create(token).Error; err != nil {
		return fmt.Errorf("store calendar link: %w", err)
	}
	return nil
}

func (r *calendarStartTokenRepository) usable(ctx context.Context, hash string, now time.Time) *gorm.DB {
	return r.pool.DB(ctx, false).Table(models.CalendarStartToken{}.TableName()).
		Where("token_hash = ? AND used_at IS NULL AND expires_at > ? AND deleted_at IS NULL", hash, now)
}

func (r *calendarStartTokenRepository) GetUsable(
	ctx context.Context,
	hash string,
	now time.Time,
) (*models.CalendarStartToken, error) {
	token := &models.CalendarStartToken{}
	if err := r.usable(ctx, hash, now).First(token).Error; err != nil {
		return nil, fmt.Errorf("get calendar link: %w", err)
	}
	return token, nil
}

func (r *calendarStartTokenRepository) Claim(ctx context.Context, hash string, now time.Time) (bool, error) {
	res := r.usable(ctx, hash, now).Updates(map[string]any{"used_at": now, columnModifiedAt: time.Now()})
	if res.Error != nil {
		return false, fmt.Errorf("claim calendar link: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
}

func (r *calendarStartTokenRepository) EndAll(ctx context.Context, userID string, now time.Time) error {
	err := r.pool.DB(ctx, false).Table(models.CalendarStartToken{}.TableName()).
		Where("user_id = ? AND used_at IS NULL AND deleted_at IS NULL", userID).
		Updates(map[string]any{"used_at": now, columnModifiedAt: time.Now()}).Error
	if err != nil {
		return fmt.Errorf("end calendar links: %w", err)
	}
	return nil
}

func (r *calendarStartTokenRepository) GetByID(ctx context.Context, id string) (*models.CalendarStartToken, error) {
	token := &models.CalendarStartToken{}
	if err := r.pool.DB(ctx, false).Where("id = ?", id).First(token).Error; err != nil {
		return nil, fmt.Errorf("get calendar link: %w", err)
	}
	return token, nil
}
