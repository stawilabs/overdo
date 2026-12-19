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
	// queuedFor is how long a message counts as waiting. After that it may have got
	// lost, so another may be sent.
	queuedFor = 10 * time.Minute
	// workedOnFor is how long a message counts as being worked on when nobody says
	// that it is over. The queue delivers it again then.
	workedOnFor = 5 * time.Minute
)

// CalendarWorkRepository keeps where the work on people's calendars is: one row for
// each goal, or link, that has some. It is a check-in of its own kind, so that work
// that has to wait for long is brought back the way check-ins are: by a timer, and by
// maintenance when that got lost.
type CalendarWorkRepository interface {
	// Queue notes that a message for work is about to be sent. It reports false when
	// one is waiting already, on the queue or for its timer.
	Queue(ctx context.Context, work *models.Checkin, now time.Time) (bool, error)
	// Unqueue takes that back.
	Unqueue(ctx context.Context, work *models.Checkin) error
	// Begin notes that the message for work is being worked on, and returns the row.
	Begin(ctx context.Context, work *models.Checkin, now time.Time) (*models.Checkin, error)
	// CountOthers returns how much other work of the same person is being worked on.
	CountOthers(ctx context.Context, work *models.Checkin, now time.Time) (int64, error)
	// End notes that begun work is done, unless there is more for it by now.
	End(ctx context.Context, begun *models.Checkin) error
}

type calendarWorkRepository struct{ pool pool.Pool }

// NewCalendarWorkRepository creates a calendar work repository.
func NewCalendarWorkRepository(dbPool pool.Pool) CalendarWorkRepository {
	return &calendarWorkRepository{pool: dbPool}
}

// rowOf selects the row of work.
func rowOf(db *gorm.DB, work *models.Checkin) *gorm.DB {
	return db.Table(work.TableName()).Where(
		"user_id = ? AND goal_id = ? AND kind = ? AND slot_key = ? AND deleted_at IS NULL",
		work.UserID, work.GoalID, work.Kind, work.SlotKey)
}

// enter stores work with a status, in a new row or over one that may be taken. It
// reports whether it did.
func enter(
	db *gorm.DB,
	work *models.Checkin,
	status string,
	now time.Time,
	may func(*gorm.DB) *gorm.DB,
) (bool, error) {
	row := *work
	row.Status, row.AgreedAt, row.DueAt, row.IngestStatus = status, now, now, models.IngestDone
	// With a version of its own, the row keeps these times.
	row.Version, row.CreatedAt, row.ModifiedAt = 1, now, now
	res := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil || res.RowsAffected == 1 {
		return res.Error == nil, res.Error
	}
	res = rowOf(db, work).Scopes(may).Updates(map[string]any{
		columnStatus: status, columnModifiedAt: now, columnVersion: gorm.Expr("version + 1"),
		// Since when there is something to do.
		"agreed_at": gorm.Expr("CASE WHEN status = ? THEN ? ELSE agreed_at END", models.CheckinCancelled, now),
	})
	return res.RowsAffected == 1, res.Error
}

func (r *calendarWorkRepository) Queue(ctx context.Context, work *models.Checkin, now time.Time) (bool, error) {
	ok, err := enter(r.pool.DB(ctx, false), work, models.CheckinQueued, now, func(rows *gorm.DB) *gorm.DB {
		return rows.Where("status <> ? AND (status <> ? OR modified_at < ?)",
			models.CheckinScheduled, models.CheckinQueued, now.Add(-queuedFor))
	})
	if err != nil {
		return false, fmt.Errorf("note queued calendar work: %w", err)
	}
	return ok, nil
}

func (r *calendarWorkRepository) Unqueue(ctx context.Context, work *models.Checkin) error {
	return r.end(rowOf(r.pool.DB(ctx, false), work).Where("status = ?", models.CheckinQueued))
}

func (r *calendarWorkRepository) Begin(
	ctx context.Context,
	work *models.Checkin,
	now time.Time,
) (*models.Checkin, error) {
	row := &models.Checkin{}
	err := r.pool.DB(ctx, false).Transaction(func(tx *gorm.DB) error {
		_, err := enter(tx, work, models.CheckinWorking, now, func(rows *gorm.DB) *gorm.DB { return rows })
		if err != nil {
			return err
		}
		return rowOf(tx, work).First(row).Error
	})
	if err != nil {
		return nil, fmt.Errorf("begin calendar work: %w", err)
	}
	return row, nil
}

func (r *calendarWorkRepository) CountOthers(
	ctx context.Context,
	work *models.Checkin,
	now time.Time,
) (int64, error) {
	var n int64
	err := r.pool.DB(ctx, false).Table(work.TableName()).
		Where("user_id = ? AND kind = ? AND status = ?", work.UserID, models.CheckinCalendar, models.CheckinWorking).
		Where("modified_at > ? AND id <> ? AND deleted_at IS NULL", now.Add(-workedOnFor), work.GetID()).
		Count(&n).Error
	if err != nil {
		return 0, fmt.Errorf("count calendar work: %w", err)
	}
	return n, nil
}

func (r *calendarWorkRepository) End(ctx context.Context, begun *models.Checkin) error {
	return r.end(rowOf(r.pool.DB(ctx, false), begun).
		Where("status = ? AND version = ?", models.CheckinWorking, begun.Version))
}

func (r *calendarWorkRepository) end(rows *gorm.DB) error {
	err := rows.Updates(map[string]any{
		columnStatus: models.CheckinCancelled, columnModifiedAt: time.Now(),
	}).Error
	if err != nil {
		return fmt.Errorf("end calendar work: %w", err)
	}
	return nil
}
