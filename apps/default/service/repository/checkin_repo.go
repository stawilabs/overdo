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

const columnIngestStatus = "ingest_status"

// CheckinRepository stores the check-ins planned for each goal.
type CheckinRepository interface {
	// Schedule gives c, with its DueAt, a new version that is scheduled and has
	// yet to reach Trustage. A c without an id is new; otherwise it must be as
	// it was read. When someone else scheduled, sent or cancelled it meanwhile
	// nothing is written and the error is ErrConflict.
	Schedule(ctx context.Context, c *models.Checkin) (*models.Checkin, error)
	// Cancel cancels the goal's scheduled check-ins of the given kinds, or all.
	Cancel(ctx context.Context, userID, goalID string, kinds ...string) error
	// CancelVersion cancels a check-in that is still scheduled at version.
	CancelVersion(ctx context.Context, id string, version uint) error
	// Get returns the check-in or a not-found error.
	Get(ctx context.Context, id string) (*models.Checkin, error)
	// ListByGoal returns all of the goal's check-ins, whatever their status.
	ListByGoal(ctx context.Context, userID, goalID string) ([]*models.Checkin, error)
	// MarkIngested records that Trustage has the timer of version. It is a
	// no-op when the check-in has moved on.
	MarkIngested(ctx context.Context, id string, version uint) error
	// MarkSent records that version was sent as messageID. It reports false
	// when the check-in is not scheduled at that version.
	MarkSent(ctx context.Context, id string, version uint, messageID string) (bool, error)
	// SentSince counts the user's check-ins sent at or after since.
	SentSince(ctx context.Context, userID string, since time.Time) (int64, error)
	// StuckIngests returns scheduled check-ins of any user that have been
	// waiting to reach Trustage since before olderThan, oldest first.
	StuckIngests(ctx context.Context, olderThan time.Time, limit int) ([]*models.Checkin, error)
}

type checkinRepository struct {
	datastore.BaseRepository[*models.Checkin]
}

// NewCheckinRepository creates a check-in repository.
func NewCheckinRepository(ctx context.Context, dbPool pool.Pool, workMan workerpool.Manager) CheckinRepository {
	return &checkinRepository{
		BaseRepository: datastore.NewBaseRepository[*models.Checkin](
			ctx, dbPool, workMan, func() *models.Checkin { return &models.Checkin{} },
		),
	}
}

func (r *checkinRepository) Schedule(ctx context.Context, c *models.Checkin) (*models.Checkin, error) {
	next := *c
	next.Status, next.IngestStatus, next.MessageID = models.CheckinScheduled, models.IngestPending, ""
	db := r.Pool().DB(ctx, false)
	if c.ID == "" {
		err := db.Create(&next).Error
		if IsUniqueViolation(err) {
			err = ErrConflict
		}
		if err != nil {
			return nil, fmt.Errorf("schedule check-in: %w", err)
		}
		return &next, nil
	}

	next.Version, next.ModifiedAt = c.Version+1, time.Now()
	res := db.Table(models.Checkin{}.TableName()).
		Where("id = ? AND version = ? AND status = ? AND deleted_at IS NULL", c.ID, c.Version, c.Status).
		Updates(map[string]any{
			"due_at":           next.DueAt,
			columnStatus:       next.Status,
			columnIngestStatus: next.IngestStatus,
			columnMessageID:    next.MessageID,
			columnVersion:      next.Version,
			columnModifiedAt:   next.ModifiedAt,
		})
	if res.Error != nil {
		return nil, fmt.Errorf("schedule check-in: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, fmt.Errorf("schedule check-in: %w", ErrConflict)
	}
	return &next, nil
}

// scheduled selects the check-ins that are still to come.
func (r *checkinRepository) scheduled(ctx context.Context) *gorm.DB {
	return r.Pool().DB(ctx, false).Table(models.Checkin{}.TableName()).
		Where("status = ? AND deleted_at IS NULL", models.CheckinScheduled)
}

func (r *checkinRepository) Cancel(ctx context.Context, userID, goalID string, kinds ...string) error {
	db := r.scheduled(ctx).Where("user_id = ? AND goal_id = ?", userID, goalID)
	if len(kinds) > 0 {
		db = db.Where("kind IN ?", kinds)
	}
	return cancel(db)
}

func (r *checkinRepository) CancelVersion(ctx context.Context, id string, version uint) error {
	return cancel(r.scheduled(ctx).Where("id = ? AND version = ?", id, version))
}

func cancel(db *gorm.DB) error {
	err := db.Updates(map[string]any{columnStatus: models.CheckinCancelled, columnModifiedAt: time.Now()}).Error
	if err != nil {
		return fmt.Errorf("cancel check-ins: %w", err)
	}
	return nil
}

func (r *checkinRepository) Get(ctx context.Context, id string) (*models.Checkin, error) {
	c := &models.Checkin{}
	if err := r.Pool().DB(ctx, false).Where("id = ? AND deleted_at IS NULL", id).First(c).Error; err != nil {
		return nil, fmt.Errorf("get check-in: %w", err)
	}
	return c, nil
}

func (r *checkinRepository) ListByGoal(ctx context.Context, userID, goalID string) ([]*models.Checkin, error) {
	var rows []*models.Checkin
	err := r.Pool().DB(ctx, false).
		Where("user_id = ? AND goal_id = ? AND deleted_at IS NULL", userID, goalID).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("list check-ins: %w", err)
	}
	return rows, nil
}

func (r *checkinRepository) MarkIngested(ctx context.Context, id string, version uint) error {
	err := r.Pool().DB(ctx, false).Table(models.Checkin{}.TableName()).
		Where("id = ? AND version = ? AND deleted_at IS NULL", id, version).
		Updates(map[string]any{columnIngestStatus: models.IngestDone, columnModifiedAt: time.Now()}).Error
	if err != nil {
		return fmt.Errorf("mark check-in ingested: %w", err)
	}
	return nil
}

func (r *checkinRepository) MarkSent(
	ctx context.Context,
	id string,
	version uint,
	messageID string,
) (bool, error) {
	now := time.Now()
	res := r.scheduled(ctx).Where("id = ? AND version = ?", id, version).
		Updates(map[string]any{
			columnStatus: models.CheckinSent, columnMessageID: messageID, "sent_at": now, columnModifiedAt: now,
		})
	if res.Error != nil {
		return false, fmt.Errorf("mark check-in sent: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
}

func (r *checkinRepository) SentSince(ctx context.Context, userID string, since time.Time) (int64, error) {
	var n int64
	err := r.Pool().DB(ctx, false).Table(models.Checkin{}.TableName()).
		Where("user_id = ? AND sent_at >= ? AND deleted_at IS NULL", userID, since).Count(&n).Error
	if err != nil {
		return 0, fmt.Errorf("count sent check-ins: %w", err)
	}
	return n, nil
}

func (r *checkinRepository) StuckIngests(
	ctx context.Context,
	olderThan time.Time,
	limit int,
) ([]*models.Checkin, error) {
	var rows []*models.Checkin
	err := r.Pool().DB(ctx, false).
		Where("ingest_status = ? AND modified_at < ?", models.IngestPending, olderThan).
		Where("status = ? AND deleted_at IS NULL", models.CheckinScheduled).
		Order("modified_at").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("find stuck check-ins: %w", err)
	}
	return rows, nil
}
