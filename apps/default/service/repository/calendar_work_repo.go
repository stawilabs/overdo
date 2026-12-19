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
	// workedOnFor is how long work belongs to the worker that began it when nobody
	// says that it is over. It is longer than a worker takes, and shorter than the 5
	// minutes after which the queue delivers the message of one that died again: that
	// must not be refused, as nobody else has it.
	workedOnFor = 4 * time.Minute

	workTries = 5
)

// CalendarWorkRepository keeps where the work on people's calendars is: one row for
// each goal, or link, that has some. It is a check-in of its own kind, so that work
// that has to wait for long is brought back the way check-ins are: by a timer, and by
// maintenance when that got lost.
type CalendarWorkRepository interface {
	// Queue notes that a message for work is about to be sent. It reports false when
	// there is no need: one is waiting already, on the queue or for its timer, or a
	// worker is at it, who learns from End that there is more.
	Queue(ctx context.Context, work *models.Checkin, now time.Time) (bool, error)
	// Unqueue takes that back.
	Unqueue(ctx context.Context, work *models.Checkin) error
	// Begin gives work to one worker, and returns the row. It returns nil when another
	// one is at it, who learns from End that there is more.
	Begin(ctx context.Context, work *models.Checkin, now time.Time) (*models.Checkin, error)
	// CountOthers returns how much other work of the same person is being worked on.
	CountOthers(ctx context.Context, work *models.Checkin, now time.Time) (int64, error)
	// End notes that begun work is done. It reports true when there is more to do by
	// now, for which a message is to be sent. It does nothing for a worker that was
	// replaced.
	End(ctx context.Context, begun *models.Checkin, now time.Time) (bool, error)
	// Return notes that the message for begun work goes back to the queue.
	Return(ctx context.Context, begun *models.Checkin, now time.Time) error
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
		columnStatus:       status,
		columnIngestStatus: models.IngestDone,
		columnModifiedAt:   now,
		columnVersion:      gorm.Expr("version + 1"),
		// Since when there is something to do.
		columnAgreedAt: gorm.Expr("CASE WHEN status = ? THEN ? ELSE agreed_at END", models.CheckinCancelled, now),
	})
	return res.RowsAffected == 1, res.Error
}

// free selects work that no worker is at.
func free(rows *gorm.DB, now time.Time) *gorm.DB {
	return rows.Where("(status <> ? OR modified_at <= ?)", models.CheckinWorking, now.Add(-workedOnFor))
}

// tellWorker has the worker that is at work learn that there is more to do. It
// reports whether there is one.
func tellWorker(db *gorm.DB, work *models.Checkin, now time.Time) (bool, error) {
	// Neither the time nor the version changes: the row is still that worker's.
	res := rowOf(db, work).Where("status = ? AND modified_at > ?", models.CheckinWorking, now.Add(-workedOnFor)).
		Updates(map[string]any{columnIngestStatus: models.IngestMore})
	return res.RowsAffected == 1, res.Error
}

func (r *calendarWorkRepository) Queue(ctx context.Context, work *models.Checkin, now time.Time) (bool, error) {
	db := r.pool.DB(ctx, false)
	told, err := tellWorker(db, work, now)
	if err != nil || told {
		return false, wrapWork("note more calendar work", err)
	}
	// A worker who begins from here on sees what this is about.
	ok, err := enter(db, work, models.CheckinQueued, now, func(rows *gorm.DB) *gorm.DB {
		return free(rows, now).Where("status <> ? AND (status <> ? OR modified_at < ?)",
			models.CheckinScheduled, models.CheckinQueued, now.Add(-queuedFor))
	})
	return ok, wrapWork("note queued calendar work", err)
}

func (r *calendarWorkRepository) Unqueue(ctx context.Context, work *models.Checkin) error {
	return r.end(rowOf(r.pool.DB(ctx, false), work).Where("status = ?", models.CheckinQueued))
}

func (r *calendarWorkRepository) Begin(
	ctx context.Context,
	work *models.Checkin,
	now time.Time,
) (*models.Checkin, error) {
	for range workTries {
		row := &models.Checkin{}
		begun := false
		err := r.pool.DB(ctx, false).Transaction(func(tx *gorm.DB) error {
			var err error
			begun, err = enter(tx, work, models.CheckinWorking, now, func(rows *gorm.DB) *gorm.DB {
				return free(rows, now)
			})
			if err != nil || !begun {
				return err
			}
			return rowOf(tx, work).First(row).Error
		})
		if begun && err == nil {
			return row, nil
		}
		told := false
		if err == nil {
			told, err = tellWorker(r.pool.DB(ctx, false), work, now)
		}
		if err != nil || told {
			return nil, wrapWork("begin calendar work", err)
		}
		// The other worker ended just now.
	}
	return nil, wrapWork("begin calendar work", ErrConflict)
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
		return 0, wrapWork("count calendar work", err)
	}
	return n, nil
}

func (r *calendarWorkRepository) End(ctx context.Context, begun *models.Checkin, now time.Time) (bool, error) {
	if err := r.end(r.begun(ctx, begun).Where("ingest_status <> ?", models.IngestMore)); err != nil {
		return false, err
	}
	res := r.begun(ctx, begun).Updates(map[string]any{
		columnStatus: models.CheckinQueued, columnAgreedAt: now, columnModifiedAt: now,
	})
	return res.RowsAffected == 1, wrapWork("end calendar work", res.Error)
}

func (r *calendarWorkRepository) Return(ctx context.Context, begun *models.Checkin, now time.Time) error {
	return wrapWork("return calendar work", r.begun(ctx, begun).Updates(map[string]any{
		columnStatus: models.CheckinQueued, columnModifiedAt: now,
	}).Error)
}

// begun selects the row of work that a worker began, while it is still that worker's.
func (r *calendarWorkRepository) begun(ctx context.Context, work *models.Checkin) *gorm.DB {
	return rowOf(r.pool.DB(ctx, false), work).
		Where("status = ? AND version = ?", models.CheckinWorking, work.Version)
}

func (r *calendarWorkRepository) end(rows *gorm.DB) error {
	return wrapWork("end calendar work", rows.Updates(map[string]any{
		columnStatus: models.CheckinCancelled, columnModifiedAt: time.Now(),
	}).Error)
}

func wrapWork(what string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}
