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
	// timerLate is how long after its time, or without having reached Trustage, a
	// timer counts as one that will come.
	timerLate = 2 * time.Minute
	// workedOnFor is how long work belongs to the worker that began it when nobody
	// says that it is over. Nearly all take far less. One that is slower is replaced,
	// and cannot change the row any more. It has to be shorter than the 5 minutes
	// after which the queue delivers the message of a worker that died again: that
	// must not be refused, as nobody else has it.
	workedOnFor = 4 * time.Minute

	workTries = 5
	// wokenAtMost is how much of a person's work Wake returns.
	wokenAtMost = 100
)

// CalendarWorkRepository keeps where the work on people's calendars is: one row for
// each goal, or link, that has some. It is a check-in of its own kind, so that work
// that has to wait for long is brought back the way check-ins are: by a timer, and by
// maintenance when that got lost.
type CalendarWorkRepository interface {
	// Queue notes that a message for work is about to be sent, and returns the row,
	// for Queued. It returns nil when there is no need: a worker is at it, who learns
	// from End that there is more, or one is waiting already, on the queue or for its
	// timer. With noTimers, that of work that waits for one will not come.
	Queue(ctx context.Context, work *models.Checkin, now time.Time, noTimers bool) (*models.Checkin, error)
	// Queued notes that the message was sent. Until then the row keeps nobody else
	// from sending one.
	Queued(ctx context.Context, queued *models.Checkin) error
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
	// Wake makes all work of a person that waits for its timer due now, as if it had
	// not waited yet, and returns it, for messages to be sent.
	Wake(ctx context.Context, userID string, now time.Time) ([]*models.Checkin, error)
	// Drop ends work whatever its state, as what it is about is gone.
	Drop(ctx context.Context, work *models.Checkin, now time.Time) error
	// Left returns up to limit pieces of work of any user that have been queued or
	// worked on since before olderThan, oldest first.
	Left(ctx context.Context, olderThan time.Time, limit int) ([]*models.Checkin, error)
	// CountLeft returns how many Left has in all, counting up to limit.
	CountLeft(ctx context.Context, olderThan time.Time, limit int) (int64, error)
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
	ingest := models.IngestDone
	if status == models.CheckinQueued {
		ingest = models.IngestPending // until Queued
	}
	row := *work
	row.Status, row.AgreedAt, row.DueAt, row.IngestStatus = status, now, now, ingest
	// With a version of its own, the row keeps these times.
	row.Version, row.CreatedAt, row.ModifiedAt = 1, now, now
	res := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil || res.RowsAffected == 1 {
		return res.Error == nil, res.Error
	}
	res = rowOf(db, work).Scopes(may).Updates(map[string]any{
		columnStatus:       status,
		columnIngestStatus: ingest,
		columnModifiedAt:   now,
		columnVersion:      gorm.Expr("version + 1"),
		// Since when there is something to do.
		columnAgreedAt: gorm.Expr("CASE WHEN status = ? THEN ? ELSE agreed_at END", models.CheckinCancelled, now),
	})
	return res.RowsAffected == 1, res.Error
}

// take is enter that returns the row, or nil.
func take(
	db *gorm.DB,
	work *models.Checkin,
	status string,
	now time.Time,
	may func(*gorm.DB) *gorm.DB,
) (*models.Checkin, error) {
	var row *models.Checkin
	err := db.Transaction(func(tx *gorm.DB) error {
		ok, err := enter(tx, work, status, now, may)
		if err != nil || !ok {
			return err
		}
		row = &models.Checkin{}
		return rowOf(tx, work).First(row).Error
	})
	if err != nil {
		return nil, err
	}
	return row, nil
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

func (r *calendarWorkRepository) Queue(
	ctx context.Context,
	work *models.Checkin,
	now time.Time,
	noTimers bool,
) (*models.Checkin, error) {
	db := r.pool.DB(ctx, false)
	told, err := tellWorker(db, work, now)
	if err != nil || told {
		return nil, wrapWork("note more calendar work", err)
	}
	// A worker who begins from here on sees what this is about.
	row, err := take(db, work, models.CheckinQueued, now, func(rows *gorm.DB) *gorm.DB {
		rows = free(rows, now).Where("NOT (status = ? AND ingest_status = ? AND modified_at >= ?)",
			models.CheckinQueued, models.IngestDone, now.Add(-queuedFor))
		if noTimers {
			return rows
		}
		late := now.Add(-timerLate)
		return rows.
			Where(
				"NOT (status = ? AND ((ingest_status = ? AND due_at > ?) OR (ingest_status = ? AND modified_at > ?)))",
				models.CheckinScheduled,
				models.IngestDone,
				late,
				models.IngestPending,
				late,
			)
	})
	return row, wrapWork("note queued calendar work", err)
}

func (r *calendarWorkRepository) Queued(ctx context.Context, queued *models.Checkin) error {
	return wrapWork("note queued calendar work", r.owned(ctx, queued, models.CheckinQueued).
		Updates(map[string]any{columnIngestStatus: models.IngestDone}).Error)
}

func (r *calendarWorkRepository) Begin(
	ctx context.Context,
	work *models.Checkin,
	now time.Time,
) (*models.Checkin, error) {
	db := r.pool.DB(ctx, false)
	for range workTries {
		row, err := take(db, work, models.CheckinWorking, now, func(rows *gorm.DB) *gorm.DB {
			return free(rows, now)
		})
		if err != nil || row != nil {
			return row, wrapWork("begin calendar work", err)
		}
		if told, tellErr := tellWorker(db, work, now); tellErr != nil || told {
			return nil, wrapWork("begin calendar work", tellErr)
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
	err := r.owned(ctx, begun, models.CheckinWorking).Where("ingest_status <> ?", models.IngestMore).
		Updates(map[string]any{columnStatus: models.CheckinCancelled, columnModifiedAt: now}).Error
	if err != nil {
		return false, wrapWork("end calendar work", err)
	}
	// Begun's own message is behind the row until the new one is sent.
	res := r.owned(ctx, begun, models.CheckinWorking).Updates(map[string]any{
		columnStatus: models.CheckinQueued, columnIngestStatus: models.IngestDone,
		columnAgreedAt: now, columnModifiedAt: now,
	})
	return res.RowsAffected == 1, wrapWork("end calendar work", res.Error)
}

func (r *calendarWorkRepository) Return(ctx context.Context, begun *models.Checkin, now time.Time) error {
	return wrapWork("return calendar work", r.owned(ctx, begun, models.CheckinWorking).Updates(map[string]any{
		columnStatus: models.CheckinQueued, columnIngestStatus: models.IngestDone, columnModifiedAt: now,
	}).Error)
}

func (r *calendarWorkRepository) Wake(
	ctx context.Context,
	userID string,
	now time.Time,
) ([]*models.Checkin, error) {
	waiting := func() *gorm.DB {
		return r.pool.DB(ctx, false).Table(models.Checkin{}.TableName()).
			Where("user_id = ? AND kind = ? AND status = ? AND deleted_at IS NULL",
				userID, models.CheckinCalendar, models.CheckinScheduled)
	}
	// The version stays, so its timer stays good if the message gets lost.
	if err := waiting().Updates(map[string]any{columnAgreedAt: now, "due_at": now}).Error; err != nil {
		return nil, wrapWork("wake calendar work", err)
	}
	var rows []*models.Checkin
	err := waiting().Limit(wokenAtMost).Find(&rows).Error
	return rows, wrapWork("wake calendar work", err)
}

func (r *calendarWorkRepository) Drop(ctx context.Context, work *models.Checkin, now time.Time) error {
	return wrapWork("drop calendar work", rowOf(r.pool.DB(ctx, false), work).
		Updates(map[string]any{columnStatus: models.CheckinCancelled, columnModifiedAt: now}).Error)
}

func (r *calendarWorkRepository) left(ctx context.Context, olderThan time.Time) *gorm.DB {
	return r.pool.DB(ctx, false).Table(models.Checkin{}.TableName()).
		Where("status IN ? AND modified_at < ?",
			[]string{models.CheckinQueued, models.CheckinWorking}, olderThan).
		Where("kind = ? AND deleted_at IS NULL", models.CheckinCalendar)
}

func (r *calendarWorkRepository) Left(
	ctx context.Context,
	olderThan time.Time,
	limit int,
) ([]*models.Checkin, error) {
	var rows []*models.Checkin
	err := r.left(ctx, olderThan).Order("modified_at").Limit(limit).Find(&rows).Error
	return rows, wrapWork("find calendar work left behind", err)
}

func (r *calendarWorkRepository) CountLeft(ctx context.Context, olderThan time.Time, limit int) (int64, error) {
	n, err := countUpTo(r.pool.DB(ctx, false), r.left(ctx, olderThan), limit)
	return n, wrapWork("count calendar work left behind", err)
}

// owned selects the row of work as it was returned, while nobody has taken it since.
func (r *calendarWorkRepository) owned(ctx context.Context, work *models.Checkin, status string) *gorm.DB {
	return rowOf(r.pool.DB(ctx, false), work).Where("status = ? AND version = ?", status, work.Version)
}

func wrapWork(what string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}
