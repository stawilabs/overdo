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

const (
	columnAgreedAt     = "agreed_at"
	columnIngestStatus = "ingest_status"
)

// CheckinRepository stores the check-ins planned for each goal.
type CheckinRepository interface {
	// Schedule gives c, with its AgreedAt and DueAt, a new version that is
	// scheduled, will be sent as messageID ("" for an id yet to be claimed) and has
	// yet to reach Trustage. A c without an id is new; otherwise it must be as it
	// was read. When someone else scheduled, sent or cancelled it or claimed its
	// message id meanwhile, nothing is written and the error is ErrConflict.
	Schedule(ctx context.Context, c *models.Checkin, messageID string) (*models.Checkin, error)
	// CancelVersion cancels a check-in that is still scheduled at version.
	CancelVersion(ctx context.Context, id string, version uint) error
	// Get returns the check-in or a not-found error.
	Get(ctx context.Context, id string) (*models.Checkin, error)
	// ListByGoal returns all of the goal's check-ins, whatever their status.
	ListByGoal(ctx context.Context, userID, goalID string) ([]*models.Checkin, error)
	// GoalsWithBlocks returns the ids of the user's goals with a block that starts
	// after from and is still to come or was announced.
	GoalsWithBlocks(ctx context.Context, userID string, from time.Time) ([]string, error)
	// MarkIngested records that Trustage has the timer of version. It is a
	// no-op when the check-in has moved on.
	MarkIngested(ctx context.Context, id string, version uint) error
	// ClaimMessageID stores messageID as the id that version is sent under
	// unless one is stored, and returns the stored one. The error is ErrConflict
	// when the check-in is not scheduled at that version.
	ClaimMessageID(ctx context.Context, id string, version uint, messageID string) (string, error)
	// MarkSent records that version was sent as messageID. It reports false
	// when the check-in is not scheduled at that version.
	MarkSent(ctx context.Context, id string, version uint, messageID string) (bool, error)
	// MarkMissed records that version came too late to be said. It is a no-op when
	// the check-in is not scheduled at that version.
	MarkMissed(ctx context.Context, id string, version uint) error
	// StuckIngests returns scheduled check-ins of any user that have been
	// waiting to reach Trustage since before olderThan, oldest first.
	StuckIngests(ctx context.Context, olderThan time.Time, limit int) ([]*models.Checkin, error)
	// CountStuck returns how many StuckIngests has in all, counting up to limit.
	CountStuck(ctx context.Context, olderThan time.Time, limit int) (int64, error)
	// TouchIngest restarts the wait of a version that was handed on again.
	TouchIngest(ctx context.Context, id string, version uint) error
	// Overdue returns check-ins of any user that Trustage has had the timer of
	// and that are still scheduled though due before dueBefore, oldest first.
	Overdue(ctx context.Context, dueBefore time.Time, limit int) ([]*models.Checkin, error)
	// CountOverdue returns how many Overdue has in all, counting up to limit.
	CountOverdue(ctx context.Context, dueBefore time.Time, limit int) (int64, error)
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

func (r *checkinRepository) Schedule(
	ctx context.Context,
	c *models.Checkin,
	messageID string,
) (*models.Checkin, error) {
	next := *c
	next.MessageID = messageID
	next.Status, next.IngestStatus = models.CheckinScheduled, models.IngestPending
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
		Where("message_id = ?", c.MessageID).
		Updates(map[string]any{
			columnAgreedAt:     next.AgreedAt,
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

func (r *checkinRepository) CancelVersion(ctx context.Context, id string, version uint) error {
	return r.end(ctx, id, version, models.CheckinCancelled)
}

func (r *checkinRepository) MarkMissed(ctx context.Context, id string, version uint) error {
	return r.end(ctx, id, version, models.CheckinMissed)
}

func (r *checkinRepository) end(ctx context.Context, id string, version uint, status string) error {
	err := r.scheduled(ctx).Where("id = ? AND version = ?", id, version).
		Updates(map[string]any{columnStatus: status, columnModifiedAt: time.Now()}).Error
	if err != nil {
		return fmt.Errorf("end check-in as %s: %w", status, err)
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

func (r *checkinRepository) GoalsWithBlocks(ctx context.Context, userID string, from time.Time) ([]string, error) {
	var goals []string
	err := r.Pool().DB(ctx, false).Table(models.Checkin{}.TableName()).
		Where("user_id = ? AND kind = ? AND agreed_at > ? AND deleted_at IS NULL", userID, models.CheckinBlockStart, from).
		Where("status IN ?", []string{models.CheckinScheduled, models.CheckinSent}).
		Distinct().Pluck("goal_id", &goals).Error
	if err != nil {
		return nil, fmt.Errorf("find agreed blocks: %w", err)
	}
	return goals, nil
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

func (r *checkinRepository) ClaimMessageID(
	ctx context.Context,
	id string,
	version uint,
	messageID string,
) (string, error) {
	res := r.scheduled(ctx).Where("id = ? AND version = ? AND message_id = ''", id, version).
		Updates(map[string]any{columnMessageID: messageID, columnModifiedAt: time.Now()})
	if res.Error != nil {
		return "", fmt.Errorf("claim check-in message id: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		return messageID, nil
	}
	c, err := r.Get(ctx, id)
	if err != nil {
		return "", err
	}
	if c.Version != version || c.Status != models.CheckinScheduled || c.MessageID == "" {
		return "", fmt.Errorf("claim check-in message id: %w", ErrConflict)
	}
	return c.MessageID, nil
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

func (r *checkinRepository) StuckIngests(
	ctx context.Context,
	olderThan time.Time,
	limit int,
) ([]*models.Checkin, error) {
	var rows []*models.Checkin
	err := r.stuck(ctx, olderThan).Order("modified_at").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("find stuck check-ins: %w", err)
	}
	return rows, nil
}

func (r *checkinRepository) stuck(ctx context.Context, olderThan time.Time) *gorm.DB {
	return r.scheduled(ctx).Where("ingest_status = ? AND modified_at < ?", models.IngestPending, olderThan)
}

func (r *checkinRepository) CountStuck(ctx context.Context, olderThan time.Time, limit int) (int64, error) {
	n, err := countUpTo(r.Pool().DB(ctx, false), r.stuck(ctx, olderThan), limit)
	if err != nil {
		return 0, fmt.Errorf("count stuck check-ins: %w", err)
	}
	return n, nil
}

func (r *checkinRepository) TouchIngest(ctx context.Context, id string, version uint) error {
	err := r.scheduled(ctx).Where("id = ? AND version = ?", id, version).
		Updates(map[string]any{columnModifiedAt: time.Now()}).Error
	if err != nil {
		return fmt.Errorf("touch check-in: %w", err)
	}
	return nil
}

func (r *checkinRepository) Overdue(
	ctx context.Context,
	dueBefore time.Time,
	limit int,
) ([]*models.Checkin, error) {
	var rows []*models.Checkin
	err := r.overdue(ctx, dueBefore).Order("due_at").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("find overdue check-ins: %w", err)
	}
	return rows, nil
}

func (r *checkinRepository) overdue(ctx context.Context, dueBefore time.Time) *gorm.DB {
	return r.scheduled(ctx).Where("due_at < ? AND ingest_status = ?", dueBefore, models.IngestDone)
}

func (r *checkinRepository) CountOverdue(ctx context.Context, dueBefore time.Time, limit int) (int64, error) {
	n, err := countUpTo(r.Pool().DB(ctx, false), r.overdue(ctx, dueBefore), limit)
	if err != nil {
		return 0, fmt.Errorf("count overdue check-ins: %w", err)
	}
	return n, nil
}
