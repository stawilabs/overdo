package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3/datastore/pool"
	"gorm.io/gorm"

	"stawi.org/overdo/apps/default/service/models"
)

// RetentionRepository removes what is kept for a limited time: the messages
// people wrote, finished check-ins, daily usage counts and old calendar links.
type RetentionRepository interface {
	// DeleteExpired deletes, for good, up to limit rows from each table that are
	// older than before. It returns how many went and whether any table may
	// have more.
	DeleteExpired(ctx context.Context, before time.Time, limit int) (int64, bool, error)
	// CountExpired returns how many rows are older than before, counting up to limit.
	CountExpired(ctx context.Context, before time.Time, limit int) (int64, error)
}

type retentionRepository struct{ pool pool.Pool }

// NewRetentionRepository creates a retention repository.
func NewRetentionRepository(dbPool pool.Pool) RetentionRepository {
	return &retentionRepository{pool: dbPool}
}

// expired selects the rows older than before, by model.
func (r *retentionRepository) expired(ctx context.Context, before time.Time) map[any]*gorm.DB {
	rows := func(model any) *gorm.DB { return r.pool.DB(ctx, false).Unscoped().Model(model) }
	turn, checkin, usage := &models.Turn{}, &models.Checkin{}, &models.LLMUsage{}
	link := &models.CalendarStartToken{}
	return map[any]*gorm.DB{
		turn: rows(turn).Where("created_at < ?", before),
		checkin: rows(checkin).Where("status IN ? AND modified_at < ?",
			[]string{
				models.CheckinSent, models.CheckinCancelled, models.CheckinMissed,
				models.CheckinQueued, models.CheckinWorking, // left behind by a crash
			}, before),
		usage: rows(usage).Where("day < ?", dateOf(before.UTC())),
		link:  rows(link).Where("expires_at < ?", before),
	}
}

func (r *retentionRepository) DeleteExpired(
	ctx context.Context,
	before time.Time,
	limit int,
) (int64, bool, error) {
	var deleted int64
	more := false
	for model, rows := range r.expired(ctx, before) {
		res := r.pool.DB(ctx, false).Unscoped().
			Where("id IN (?)", rows.Select("id").Limit(limit)).Delete(model)
		if res.Error != nil {
			return deleted, true, fmt.Errorf("delete expired rows: %w", res.Error)
		}
		deleted += res.RowsAffected
		more = more || res.RowsAffected >= int64(limit)
	}
	return deleted, more, nil
}

func (r *retentionRepository) CountExpired(ctx context.Context, before time.Time, limit int) (int64, error) {
	var total int64
	for _, rows := range r.expired(ctx, before) {
		n, err := countUpTo(r.pool.DB(ctx, false), rows, limit)
		if err != nil {
			return 0, fmt.Errorf("count expired rows: %w", err)
		}
		total += n
	}
	return min(total, int64(limit)), nil
}

// countUpTo counts rows without reading on past limit, so that it stays quick
// however many there are.
func countUpTo(db, rows *gorm.DB, limit int) (int64, error) {
	var n int64
	err := db.Table("(?) AS counted", rows.Select("1").Limit(limit)).Count(&n).Error
	return n, err
}
